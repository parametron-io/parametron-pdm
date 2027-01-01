package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

// CreateForkRepositoryParams carries the inputs for one independent hard fork.
type CreateForkRepositoryParams struct {
	ProjectSlug              string
	Slug                     string
	DefaultBranch            string
	Visibility               model.Visibility
	VisibilityFollowsProject bool
	MaxFileBytes             *int64
	DeleteMergedBranch       bool
	SourceRepoID             int64
	SourceLabel              string
	SourceSHA                string
	ProvenanceTag            string
	ActorID                  int64
	Origin                   audit.Origin
	IPAddress                string
	Now                      time.Time
}

type repoCopyStats struct {
	LFSObjects     int
	Jobs           int
	Artifacts      int
	RecordPackages int
	Records        int
	RawEvidence    int
	ArtifactFiles  int
}

func commitFilterClause(column string, commits []string, copyAll bool, args *[]any) string {
	if copyAll {
		return ""
	}
	if len(commits) == 0 {
		return " AND 1 = 0"
	}
	placeholders := make([]string, len(commits))
	for i, commit := range commits {
		placeholders[i] = "?"
		*args = append(*args, commit)
	}
	return " AND " + column + " IN (" + strings.Join(placeholders, ",") + ")"
}

// CreateForkRepository inserts an independent fork repository, checks target
// project quota atomically, invokes beforeCommit (bare Git clone/tag), copies
// durable source repo data for independence, and records repo.forked audit.
func (s *Store) CreateForkRepository(ctx context.Context, params CreateForkRepositoryParams, beforeCommit func(repoID int64) error) (model.Repository, error) {
	if err := model.ValidateSlug(params.ProjectSlug); err != nil {
		return model.Repository{}, err
	}
	if params.SourceRepoID <= 0 || params.ActorID <= 0 {
		return model.Repository{}, model.NewError("invalid_request", "source repository and actor are required")
	}
	if err := model.ValidateSlug(params.Slug); err != nil {
		return model.Repository{}, err
	}
	if err := model.ValidateVisibility(params.Visibility); err != nil {
		return model.Repository{}, err
	}
	if strings.TrimSpace(params.DefaultBranch) == "" {
		return model.Repository{}, model.NewError("invalid_request", "default branch is required")
	}
	if strings.TrimSpace(params.SourceSHA) == "" {
		return model.Repository{}, model.NewError("invalid_request", "source commit sha is required")
	}
	if params.MaxFileBytes != nil && *params.MaxFileBytes < 1 {
		return model.Repository{}, model.NewError("invalid_request", "max_file_bytes must be 1 or more, or null for no limit")
	}
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Repository{}, fmt.Errorf("begin fork transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var projectID int64
	var projectVisibility string
	var storageQuota sql.NullInt64
	var maxRepositories sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT id, visibility, storage_quota_bytes, max_repositories FROM projects WHERE slug = ? AND deleted_at IS NULL`, params.ProjectSlug).
		Scan(&projectID, &projectVisibility, &storageQuota, &maxRepositories); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Repository{}, model.ErrNotFound
		}
		return model.Repository{}, fmt.Errorf("load target project for fork: %w", err)
	}
	if err := model.ValidateVisibilityCeiling(model.Visibility(projectVisibility), params.Visibility); err != nil {
		return model.Repository{}, err
	}
	if maxRepositories.Valid {
		var count int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM repositories
			 WHERE project_id = ? AND is_config_repo = 0 AND deleted_at IS NULL`, projectID,
		).Scan(&count); err != nil {
			return model.Repository{}, fmt.Errorf("count fork project repositories: %w", err)
		}
		if count >= maxRepositories.Int64 {
			return model.Repository{}, model.NewErrorWithDetails(
				"repository_limit_reached", "project repository creation limit reached",
				map[string]any{"limit": maxRepositories.Int64},
			)
		}
	}
	exists, err := repositorySlugExists(ctx, tx, projectID, params.Slug)
	if err != nil {
		return model.Repository{}, fmt.Errorf("check fork repository slug: %w", err)
	}
	if exists {
		return model.Repository{}, model.ErrRepositoryExists
	}

	// Compute quota objects copied from source before mutation.
	quotaObjects, err := listRepoCopyQuotaObjectsQuery(ctx, tx, params.SourceRepoID, nil, true)
	if err != nil {
		return model.Repository{}, err
	}
	createdAt := formatTimestamp(now)
	followsProject := 0
	if params.VisibilityFollowsProject {
		followsProject = 1
	}
	deleteMerged := 0
	if params.DeleteMergedBranch {
		deleteMerged = 1
	}
	var maxFileArg any
	if params.MaxFileBytes != nil {
		maxFileArg = *params.MaxFileBytes
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO repositories (project_id, slug, name, description, default_branch, visibility, visibility_follows_project, max_file_bytes, delete_merged_branch, forked_from_repo_id, forked_from_label, forked_from_sha, is_config_repo, size_measure_mark, created_at, last_change_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 1, ?, ?)`,
		projectID, params.Slug, params.Slug, "", params.DefaultBranch, string(params.Visibility),
		followsProject, maxFileArg, deleteMerged,
		params.SourceRepoID, params.SourceLabel, params.SourceSHA, createdAt, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.Repository{}, model.ErrRepositoryExists
		}
		return model.Repository{}, fmt.Errorf("insert fork repository: %w", err)
	}
	repoID, err := result.LastInsertId()
	if err != nil {
		return model.Repository{}, fmt.Errorf("resolve fork repository id: %w", err)
	}
	// Enforce quota atomically against the target project including copied data.
	if _, err := tx.ExecContext(ctx, `DELETE FROM storage_quota_reservations WHERE project_id = ? AND expires_at <= ?`, projectID, createdAt); err != nil {
		return model.Repository{}, err
	}
	quotaState, err := quotaStateWithQuerier(ctx, tx, projectID, now)
	if err != nil {
		return model.Repository{}, err
	}
	if quotaInfo, exceeded := quotaCheckInfo(quotaState, quotaObjects, projectID, repoID, "fork"); exceeded {
		quotaInfo.Objects = quotaObjects
		_ = tx.Rollback()
		s.recordQuotaRejection(ctx, quotaInfo, params.ActorID, "", params.Origin, params.IPAddress, now)
		return model.Repository{}, quotaInfo.err()
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET last_change_at = ? WHERE id = ?`, createdAt, projectID); err != nil {
		return model.Repository{}, fmt.Errorf("update project last change: %w", err)
	}
	if beforeCommit != nil {
		if err := beforeCommit(repoID); err != nil {
			return model.Repository{}, err
		}
	}
	stats, err := copyRepoDurableDataTx(ctx, tx, params.SourceRepoID, repoID, projectID, nil, true, now)
	if err != nil {
		return model.Repository{}, err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "repo.forked",
		ActorID:   audit.Ptr(params.ActorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(repoID),
		Origin:    params.Origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"slug":                 params.Slug,
			"projectId":            projectID,
			"projectSlug":          params.ProjectSlug,
			"visibility":           string(params.Visibility),
			"defaultBranch":        params.DefaultBranch,
			"forkedFromRepoId":     params.SourceRepoID,
			"forkedFromLabel":      params.SourceLabel,
			"forkedFromSha":        params.SourceSHA,
			"provenanceTag":        params.ProvenanceTag,
			"copiedLfsObjects":     stats.LFSObjects,
			"copiedJobs":           stats.Jobs,
			"copiedArtifacts":      stats.Artifacts,
			"copiedRecordPackages": stats.RecordPackages,
			"copiedRecords":        stats.Records,
			"copiedRawEvidence":    stats.RawEvidence,
			"copiedArtifactFiles":  stats.ArtifactFiles,
		},
		CreatedAt: now,
	}); err != nil {
		return model.Repository{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Repository{}, fmt.Errorf("commit fork repository: %w", err)
	}
	sourceID := params.SourceRepoID
	return model.Repository{
		ID:                       repoID,
		ProjectID:                projectID,
		Slug:                     params.Slug,
		Name:                     params.Slug,
		DefaultBranch:            params.DefaultBranch,
		Visibility:               params.Visibility,
		VisibilityFollowsProject: params.VisibilityFollowsProject,
		MaxFileBytes:             cloneInt64PtrValue(params.MaxFileBytes),
		DeleteMergedBranch:       params.DeleteMergedBranch,
		IsConfigRepo:             false,
		ForkedFromRepoID:         &sourceID,
		ForkedFromLabel:          params.SourceLabel,
		ForkedFromSHA:            params.SourceSHA,
		CreatedAt:                createdAt,
		LastChangeAt:             createdAt,
	}, nil
}

// ListRepoCopyQuotaObjects returns durable objects that would be copied from a
// source repository for the given commit filter (nil/all when copyAll).
func (s *Store) ListRepoCopyQuotaObjects(ctx context.Context, sourceRepoID int64, commits []string, copyAll bool) ([]QuotaObject, error) {
	return listRepoCopyQuotaObjectsQuery(ctx, s.db, sourceRepoID, commits, copyAll)
}

func listRepoCopyQuotaObjectsQuery(ctx context.Context, q quotaQueryer, sourceRepoID int64, commits []string, copyAll bool) ([]QuotaObject, error) {
	objects := make([]QuotaObject, 0)
	// All source lfs objects are copied to keep the fork independent.
	rows, err := q.QueryContext(ctx, `SELECT sha256, size_bytes FROM lfs_objects WHERE repo_id = ? ORDER BY sha256 ASC`, sourceRepoID)
	if err != nil {
		return nil, fmt.Errorf("list source lfs objects for fork: %w", err)
	}
	for rows.Next() {
		var object QuotaObject
		if err := rows.Scan(&object.SHA256, &object.SizeBytes); err != nil {
			rows.Close()
			return nil, err
		}
		objects = append(objects, object)
	}
	rows.Close()

	args := []any{sourceRepoID}
	jobFilter := commitFilterClause("j.commit_sha", commits, copyAll, &args)
	jobRows, err := q.QueryContext(ctx,
		`SELECT a.sha256, a.size_bytes FROM artifacts a JOIN jobs j ON j.id = a.job_id
		 WHERE j.repo_id = ?`+jobFilter+` ORDER BY a.id ASC`, args...)
	if err != nil {
		return nil, fmt.Errorf("list source artifacts for fork quota: %w", err)
	}
	for jobRows.Next() {
		var object QuotaObject
		if err := jobRows.Scan(&object.SHA256, &object.SizeBytes); err != nil {
			jobRows.Close()
			return nil, err
		}
		objects = append(objects, object)
	}
	jobRows.Close()

	pkgArgs := []any{sourceRepoID}
	pkgFilter := commitFilterClause("p.commit_sha", commits, copyAll, &pkgArgs)
	pkgRows, err := q.QueryContext(ctx,
		`SELECT p.manifest_sha256, length(CAST(p.manifest_json AS BLOB)) FROM record_packages p
		 WHERE p.repo_id = ?`+pkgFilter+` ORDER BY p.id ASC`, pkgArgs...)
	if err != nil {
		return nil, fmt.Errorf("list source packages for fork quota: %w", err)
	}
	for pkgRows.Next() {
		var object QuotaObject
		if err := pkgRows.Scan(&object.SHA256, &object.SizeBytes); err != nil {
			pkgRows.Close()
			return nil, err
		}
		objects = append(objects, object)
	}
	pkgRows.Close()
	recordArgs := []any{sourceRepoID}
	recordFilter := commitFilterClause("p.commit_sha", commits, copyAll, &recordArgs)
	recordRows, err := q.QueryContext(ctx,
		`SELECT n.payload_sha256, length(CAST(n.payload_json AS BLOB)) FROM normalized_records n
		 JOIN record_packages p ON p.id = n.package_id
		 WHERE p.repo_id = ?`+recordFilter+` ORDER BY n.id ASC`, recordArgs...)
	if err != nil {
		return nil, fmt.Errorf("list source records for fork quota: %w", err)
	}
	for recordRows.Next() {
		var object QuotaObject
		if err := recordRows.Scan(&object.SHA256, &object.SizeBytes); err != nil {
			recordRows.Close()
			return nil, err
		}
		objects = append(objects, object)
	}
	recordRows.Close()
	rawArgs := []any{sourceRepoID}
	rawFilter := commitFilterClause("e.commit_sha", commits, copyAll, &rawArgs)
	rawRows, err := q.QueryContext(ctx,
		`SELECT e.sha256, e.size_bytes FROM record_package_raw_evidence e WHERE e.repo_id = ?`+rawFilter+` ORDER BY e.id ASC`, rawArgs...)
	if err != nil {
		return nil, fmt.Errorf("list source raw evidence for fork quota: %w", err)
	}
	for rawRows.Next() {
		var object QuotaObject
		if err := rawRows.Scan(&object.SHA256, &object.SizeBytes); err != nil {
			rawRows.Close()
			return nil, err
		}
		objects = append(objects, object)
	}
	rawRows.Close()
	fileArgs := []any{sourceRepoID}
	fileFilter := commitFilterClause("p.commit_sha", commits, copyAll, &fileArgs)
	fileRows, err := q.QueryContext(ctx,
		`SELECT f.sha256, f.size_bytes FROM record_package_artifact_files f
		 JOIN record_packages p ON p.id = f.package_id WHERE p.repo_id = ?`+fileFilter+` ORDER BY f.id ASC`, fileArgs...)
	if err != nil {
		return nil, fmt.Errorf("list source package artifact files for fork quota: %w", err)
	}
	for fileRows.Next() {
		var object QuotaObject
		if err := fileRows.Scan(&object.SHA256, &object.SizeBytes); err != nil {
			fileRows.Close()
			return nil, err
		}
		objects = append(objects, object)
	}
	fileRows.Close()
	normalized, err := normalizeQuotaObjects(objects)
	if err != nil {
		return nil, err
	}
	return normalized, nil
}

func copyRepoDurableDataTx(ctx context.Context, tx *sql.Tx, sourceRepoID, targetRepoID, targetProjectID int64, commits []string, copyAll bool, now time.Time) (repoCopyStats, error) {
	stats := repoCopyStats{}
	// Copy lfs_objects rows (independent repository references).
	lfsRows, err := tx.QueryContext(ctx, `SELECT sha256, size_bytes, storage_key, created_at FROM lfs_objects WHERE repo_id = ? ORDER BY sha256 ASC`, sourceRepoID)
	if err != nil {
		return stats, fmt.Errorf("copy lfs objects query: %w", err)
	}
	type lfsRow struct {
		sha, storageKey, createdAt string
		size                       int64
	}
	lfsItems := make([]lfsRow, 0)
	for lfsRows.Next() {
		var row lfsRow
		if err := lfsRows.Scan(&row.sha, &row.size, &row.storageKey, &row.createdAt); err != nil {
			lfsRows.Close()
			return stats, err
		}
		lfsItems = append(lfsItems, row)
	}
	lfsRows.Close()
	for _, item := range lfsItems {
		res, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO lfs_objects (repo_id, sha256, size_bytes, storage_key, created_at) VALUES (?, ?, ?, ?, ?)`,
			targetRepoID, item.sha, item.size, item.storageKey, item.createdAt,
		)
		if err != nil {
			return stats, fmt.Errorf("copy lfs object: %w", err)
		}
		if affected, _ := res.RowsAffected(); affected > 0 {
			stats.LFSObjects++
		}
	}

	// Copy jobs for selected commits.
	args := []any{sourceRepoID}
	filter := commitFilterClause("commit_sha", commits, copyAll, &args)
	jobRows, err := tx.QueryContext(ctx,
		`SELECT id, commit_sha, trigger_event, workflow_name, required_engine_version, required_adapters_json, status,
		        runner_id, normalized_record_json, failure_json, exit_code, created_at, started_at, finished_at
		 FROM jobs WHERE repo_id = ?`+filter+` ORDER BY id ASC`, args...)
	if err != nil {
		return stats, fmt.Errorf("copy jobs query: %w", err)
	}
	type jobRow struct {
		id                                   int64
		commit, trigger, workflow, reqEngine string
		reqAdapters, createdAt               string
		status                               string
		runnerID, exitCode                   sql.NullInt64
		normalized, failure                  sql.NullString
		started, finished                    sql.NullString
	}
	jobRowsList := make([]jobRow, 0)
	for jobRows.Next() {
		var row jobRow
		if err := jobRows.Scan(&row.id, &row.commit, &row.trigger, &row.workflow, &row.reqEngine, &row.reqAdapters,
			&row.status, &row.runnerID, &row.normalized, &row.failure, &row.exitCode, &row.createdAt, &row.started, &row.finished); err != nil {
			jobRows.Close()
			return stats, err
		}
		jobRowsList = append(jobRowsList, row)
	}
	jobRows.Close()
	jobMap := map[int64]int64{}
	artifactMap := map[int64]int64{}
	for _, row := range jobRowsList {
		var runnerArg, exitArg any
		if row.runnerID.Valid {
			runnerArg = row.runnerID.Int64
		}
		if row.exitCode.Valid {
			exitArg = row.exitCode.Int64
		}
		normalizedArg := nullableString(row.normalized)
		failureArg := nullableString(row.failure)
		startedArg := nullableString(row.started)
		finishedArg := nullableString(row.finished)
		res, err := tx.ExecContext(ctx,
			`INSERT INTO jobs (repo_id, commit_sha, work_item_id, trigger_event, workflow_name, required_engine_version,
			 required_adapters_json, status, runner_id, normalized_record_json, failure_json, exit_code, created_at, started_at, finished_at)
			 VALUES (?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			targetRepoID, row.commit, row.trigger, row.workflow, row.reqEngine, row.reqAdapters, row.status,
			runnerArg, normalizedArg, failureArg, exitArg, row.createdAt, startedArg, finishedArg,
		)
		if err != nil {
			return stats, fmt.Errorf("copy job: %w", err)
		}
		newJobID, _ := res.LastInsertId()
		jobMap[row.id] = newJobID
		stats.Jobs++
		artifactRows, err := tx.QueryContext(ctx,
			`SELECT id, commit_sha, name, content_type, size_bytes, storage_key, sha256, created_at
			 FROM artifacts WHERE job_id = ? ORDER BY name ASC`, row.id)
		if err != nil {
			return stats, fmt.Errorf("copy artifacts query: %w", err)
		}
		type artifactRow struct {
			id, size                                       int64
			commit, name, contentType, key, sha, createdAt string
		}
		artifacts := make([]artifactRow, 0)
		for artifactRows.Next() {
			var a artifactRow
			if err := artifactRows.Scan(&a.id, &a.commit, &a.name, &a.contentType, &a.size, &a.key, &a.sha, &a.createdAt); err != nil {
				artifactRows.Close()
				return stats, err
			}
			artifacts = append(artifacts, a)
		}
		artifactRows.Close()
		for _, a := range artifacts {
			res, err := tx.ExecContext(ctx,
				`INSERT INTO artifacts (job_id, repo_id, commit_sha, name, content_type, size_bytes, storage_key, sha256, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				newJobID, targetRepoID, a.commit, a.name, a.contentType, a.size, a.key, a.sha, a.createdAt,
			)
			if err != nil {
				return stats, fmt.Errorf("copy artifact: %w", err)
			}
			newArtifactID, _ := res.LastInsertId()
			artifactMap[a.id] = newArtifactID
			stats.Artifacts++
		}
	}

	// Copy record packages and nested records/raw/artifact files.
	pkgArgs := []any{sourceRepoID}
	pkgFilter := commitFilterClause("commit_sha", commits, copyAll, &pkgArgs)
	pkgRows, err := tx.QueryContext(ctx,
		`SELECT id, commit_sha, job_id, runner_id, schema_version, layout_version, package_key,
		        manifest_sha256, manifest_json, ownership_json, record_count, raw_evidence_count, artifact_file_count, created_at
		 FROM record_packages WHERE repo_id = ?`+pkgFilter+` ORDER BY id ASC`, pkgArgs...)
	if err != nil {
		return stats, fmt.Errorf("copy record packages query: %w", err)
	}
	type packageRow struct {
		id, jobID                                                                    int64
		runnerID                                                                     sql.NullInt64
		commit, schema, layout, key, manifestSHA, manifestJSON, ownership, createdAt string
		recordCount, rawCount, artifactCount                                         int
	}
	packages := make([]packageRow, 0)
	for pkgRows.Next() {
		var p packageRow
		if err := pkgRows.Scan(&p.id, &p.commit, &p.jobID, &p.runnerID, &p.schema, &p.layout, &p.key,
			&p.manifestSHA, &p.manifestJSON, &p.ownership, &p.recordCount, &p.rawCount, &p.artifactCount, &p.createdAt); err != nil {
			pkgRows.Close()
			return stats, err
		}
		packages = append(packages, p)
	}
	pkgRows.Close()
	for _, p := range packages {
		mappedJob, ok := jobMap[p.jobID]
		if !ok {
			continue
		}
		var runnerArg any
		if p.runnerID.Valid {
			runnerArg = p.runnerID.Int64
		}
		res, err := tx.ExecContext(ctx,
			`INSERT INTO record_packages (project_id, repo_id, commit_sha, job_id, runner_id, schema_version, layout_version,
			 package_key, manifest_sha256, manifest_json, ownership_json, record_count, raw_evidence_count, artifact_file_count, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			targetProjectID, targetRepoID, p.commit, mappedJob, runnerArg, p.schema, p.layout, p.key, p.manifestSHA,
			p.manifestJSON, p.ownership, p.recordCount, p.rawCount, p.artifactCount, p.createdAt,
		)
		if err != nil {
			return stats, fmt.Errorf("copy record package: %w", err)
		}
		newPackageID, _ := res.LastInsertId()
		stats.RecordPackages++
		recordRows, err := tx.QueryContext(ctx,
			`SELECT id, sequence, family, outcome_key, record_key, identity_id, identity_algorithm, contract_path,
			        payload_json, payload_sha256, provenance_json, source_revision_id, plan_id, plan_hash,
			        input_kinds_json, input_identities_json, verification_outcome, failure_class,
			        artifact_path, artifact_filename, artifact_checksum_sha256
			 FROM normalized_records WHERE package_id = ? ORDER BY sequence ASC`, p.id)
		if err != nil {
			return stats, fmt.Errorf("copy records query: %w", err)
		}
		type recordRow struct {
			id, sequence int64
			fields       []string
		}
		records := make([]recordRow, 0)
		for recordRows.Next() {
			var r recordRow
			var fields [19]string
			if err := recordRows.Scan(&r.id, &r.sequence, &fields[0], &fields[1], &fields[2], &fields[3], &fields[4], &fields[5],
				&fields[6], &fields[7], &fields[8], &fields[9], &fields[10], &fields[11], &fields[12], &fields[13],
				&fields[14], &fields[15], &fields[16], &fields[17], &fields[18]); err != nil {
				recordRows.Close()
				return stats, err
			}
			r.fields = fields[:]
			records = append(records, r)
		}
		recordRows.Close()
		recordMap := map[int64]int64{}
		for _, r := range records {
			res, err := tx.ExecContext(ctx,
				`INSERT INTO normalized_records (package_id, project_id, repo_id, commit_sha, job_id, sequence, family,
				 outcome_key, record_key, identity_id, identity_algorithm, contract_path, payload_json, payload_sha256,
				 provenance_json, source_revision_id, plan_id, plan_hash, input_kinds_json, input_identities_json,
				 verification_outcome, failure_class, artifact_path, artifact_filename, artifact_checksum_sha256, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				newPackageID, targetProjectID, targetRepoID, p.commit, mappedJob, r.sequence,
				r.fields[0], r.fields[1], r.fields[2], r.fields[3], r.fields[4], r.fields[5], r.fields[6], r.fields[7],
				r.fields[8], r.fields[9], r.fields[10], r.fields[11], r.fields[12], r.fields[13], r.fields[14], r.fields[15],
				r.fields[16], r.fields[17], r.fields[18], p.createdAt,
			)
			if err != nil {
				return stats, fmt.Errorf("copy normalized record: %w", err)
			}
			newRecordID, _ := res.LastInsertId()
			recordMap[r.id] = newRecordID
			stats.Records++
			inputRows, err := tx.QueryContext(ctx,
				`SELECT sequence, kind, identity, digest_sha256 FROM normalized_record_inputs WHERE record_id = ? ORDER BY sequence ASC`, r.id)
			if err != nil {
				return stats, err
			}
			type inputRow struct {
				sequence               int
				kind, identity, digest string
			}
			inputs := make([]inputRow, 0)
			for inputRows.Next() {
				var input inputRow
				if err := inputRows.Scan(&input.sequence, &input.kind, &input.identity, &input.digest); err != nil {
					inputRows.Close()
					return stats, err
				}
				inputs = append(inputs, input)
			}
			inputRows.Close()
			for _, input := range inputs {
				if _, err := tx.ExecContext(ctx,
					`INSERT INTO normalized_record_inputs (record_id, sequence, kind, identity, digest_sha256) VALUES (?, ?, ?, ?, ?)`,
					newRecordID, input.sequence, input.kind, input.identity, input.digest); err != nil {
					return stats, fmt.Errorf("copy normalized record input: %w", err)
				}
			}
		}
		// Copy raw evidence and packaged artifact files.
		rawRows, err := tx.QueryContext(ctx,
			`SELECT contract_path, outcome_key, sha256, size_bytes, created_at FROM record_package_raw_evidence WHERE package_id = ? ORDER BY contract_path ASC`, p.id)
		if err != nil {
			return stats, err
		}
		type rawRow struct {
			path, outcome, sha, createdAt string
			size                          int64
		}
		raws := make([]rawRow, 0)
		for rawRows.Next() {
			var r rawRow
			if err := rawRows.Scan(&r.path, &r.outcome, &r.sha, &r.size, &r.createdAt); err != nil {
				rawRows.Close()
				return stats, err
			}
			raws = append(raws, r)
		}
		rawRows.Close()
		for _, r := range raws {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO record_package_raw_evidence (package_id, project_id, repo_id, commit_sha, job_id, contract_path, outcome_key, sha256, size_bytes, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				newPackageID, targetProjectID, targetRepoID, p.commit, mappedJob, r.path, r.outcome, r.sha, r.size, r.createdAt); err != nil {
				return stats, fmt.Errorf("copy raw evidence: %w", err)
			}
			stats.RawEvidence++
		}
		fileRows, err := tx.QueryContext(ctx,
			`SELECT contract_path, sha256, size_bytes, created_at FROM record_package_artifact_files WHERE package_id = ? ORDER BY contract_path ASC`, p.id)
		if err != nil {
			return stats, err
		}
		type artifactFileRow struct {
			path, sha, createdAt string
			size                 int64
		}
		files := make([]artifactFileRow, 0)
		for fileRows.Next() {
			var f artifactFileRow
			if err := fileRows.Scan(&f.path, &f.sha, &f.size, &f.createdAt); err != nil {
				fileRows.Close()
				return stats, err
			}
			files = append(files, f)
		}
		fileRows.Close()
		for _, f := range files {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO record_package_artifact_files (package_id, contract_path, sha256, size_bytes, created_at) VALUES (?, ?, ?, ?, ?)`,
				newPackageID, f.path, f.sha, f.size, f.createdAt); err != nil {
				return stats, fmt.Errorf("copy artifact file: %w", err)
			}
			stats.ArtifactFiles++
		}
		// Copy artifact links with remapped record/artifact ids.
		linkRows, err := tx.QueryContext(ctx,
			`SELECT l.record_id, l.artifact_id, l.created_at FROM normalized_record_artifact_links l
			 JOIN normalized_records r ON r.id = l.record_id WHERE r.package_id = ? ORDER BY l.id ASC`, p.id)
		if err != nil {
			return stats, err
		}
		type linkRow struct {
			recordID, artifactID int64
			createdAt            string
		}
		links := make([]linkRow, 0)
		for linkRows.Next() {
			var l linkRow
			if err := linkRows.Scan(&l.recordID, &l.artifactID, &l.createdAt); err != nil {
				linkRows.Close()
				return stats, err
			}
			links = append(links, l)
		}
		linkRows.Close()
		for _, l := range links {
			newRecord, ok := recordMap[l.recordID]
			if !ok {
				continue
			}
			newArtifact, ok := artifactMap[l.artifactID]
			if !ok {
				continue
			}
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO normalized_record_artifact_links (record_id, artifact_id, created_at) VALUES (?, ?, ?)`,
				newRecord, newArtifact, l.createdAt); err != nil {
				return stats, fmt.Errorf("copy artifact link: %w", err)
			}
		}
	}
	return stats, nil
}

func nullableString(value sql.NullString) any {
	if !value.Valid {
		return nil
	}
	return value.String
}

// CreateRepoSyncPlanParams carries preview plan inputs.
type CreateRepoSyncPlanParams struct {
	RepoID         int64
	SourceRepoID   int64
	SourceBranch   string
	TargetBranch   string
	BaseSHA        string
	SourceSHA      string
	TargetSHA      string
	PlanHash       string
	Commits        []string
	ChangedFiles   []model.SyncFileChange
	Conflicts      []model.MergeConflict
	RecordPackages []model.SyncRecordPackageRef
	CreatedBy      int64
	Now            time.Time
}

func marshalJSON(value any) string {
	data, _ := json.Marshal(value)
	return string(data)
}

// CreateRepoSyncPlan stores a previewed sync plan deterministically.
func (s *Store) CreateRepoSyncPlan(ctx context.Context, params CreateRepoSyncPlanParams) (model.RepoSyncPlan, error) {
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	createdAt := formatTimestamp(now)
	commitsJSON := marshalJSON(nonNilStrings(params.Commits))
	filesJSON := marshalJSON(nonNilSyncFiles(params.ChangedFiles))
	conflictsJSON := marshalJSON(nonNilConflicts(params.Conflicts))
	packagesJSON := marshalJSON(nonNilPackageRefs(params.RecordPackages))
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO repo_sync_plans (repo_id, source_repo_id, source_branch, target_branch, base_sha, source_sha, target_sha,
		 plan_hash, status, commits_json, changed_files_json, conflicts_json, record_packages_json, created_by, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'previewed', ?, ?, ?, ?, ?, ?)`,
		params.RepoID, params.SourceRepoID, params.SourceBranch, params.TargetBranch, params.BaseSHA,
		params.SourceSHA, params.TargetSHA, params.PlanHash, commitsJSON, filesJSON, conflictsJSON, packagesJSON,
		params.CreatedBy, createdAt,
	)
	if err != nil {
		return model.RepoSyncPlan{}, fmt.Errorf("insert sync plan: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return model.RepoSyncPlan{}, fmt.Errorf("resolve sync plan id: %w", err)
	}
	return s.GetRepoSyncPlan(ctx, params.RepoID, id)
}

func nonNilSyncFiles(values []model.SyncFileChange) []model.SyncFileChange {
	if values == nil {
		return []model.SyncFileChange{}
	}
	return values
}
func nonNilConflicts(values []model.MergeConflict) []model.MergeConflict {
	if values == nil {
		return []model.MergeConflict{}
	}
	return values
}
func nonNilPackageRefs(values []model.SyncRecordPackageRef) []model.SyncRecordPackageRef {
	if values == nil {
		return []model.SyncRecordPackageRef{}
	}
	return values
}

// GetRepoSyncPlan loads one sync plan by repository and id.
func (s *Store) GetRepoSyncPlan(ctx context.Context, repoID, planID int64) (model.RepoSyncPlan, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, repo_id, source_repo_id, source_branch, target_branch, base_sha, source_sha, target_sha, plan_hash,
		        status, commits_json, changed_files_json, conflicts_json, record_packages_json, created_by, created_at,
		        applied_at, result_branch, result_commit_sha, snapshot_ref, result_pr_number, resolution
		 FROM repo_sync_plans WHERE id = ? AND repo_id = ?`, planID, repoID)
	return scanRepoSyncPlan(row)
}

func scanRepoSyncPlan(row scanner) (model.RepoSyncPlan, error) {
	var plan model.RepoSyncPlan
	var commitsJSON, filesJSON, conflictsJSON, packagesJSON string
	var appliedAt sql.NullString
	var prNumber sql.NullInt64
	if err := row.Scan(
		&plan.ID, &plan.RepoID, &plan.SourceRepoID, &plan.SourceBranch, &plan.TargetBranch,
		&plan.BaseSHA, &plan.SourceSHA, &plan.TargetSHA, &plan.PlanHash, &plan.Status,
		&commitsJSON, &filesJSON, &conflictsJSON, &packagesJSON, &plan.CreatedBy, &plan.CreatedAt,
		&appliedAt, &plan.ResultBranch, &plan.ResultCommitSHA, &plan.SnapshotRef, &prNumber, &plan.Resolution,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.RepoSyncPlan{}, model.ErrSyncPlanNotFound
		}
		return model.RepoSyncPlan{}, err
	}
	_ = json.Unmarshal([]byte(commitsJSON), &plan.Commits)
	_ = json.Unmarshal([]byte(filesJSON), &plan.ChangedFiles)
	_ = json.Unmarshal([]byte(conflictsJSON), &plan.Conflicts)
	_ = json.Unmarshal([]byte(packagesJSON), &plan.RecordPackages)
	if plan.Commits == nil {
		plan.Commits = []string{}
	}
	if plan.ChangedFiles == nil {
		plan.ChangedFiles = []model.SyncFileChange{}
	}
	if plan.Conflicts == nil {
		plan.Conflicts = []model.MergeConflict{}
	}
	if plan.RecordPackages == nil {
		plan.RecordPackages = []model.SyncRecordPackageRef{}
	}
	if appliedAt.Valid {
		value := appliedAt.String
		plan.AppliedAt = &value
	}
	if prNumber.Valid {
		value := int(prNumber.Int64)
		plan.ResultPRNumber = &value
	}
	return plan, nil
}

// GetLatestAppliedSyncSourceSHA returns the last applied source SHA for a
// fork/source-branch/target-branch, or forked_from_sha when none exists.
func (s *Store) GetLatestAppliedSyncSourceSHA(ctx context.Context, repoID int64, sourceBranch, targetBranch string) (string, bool, error) {
	var sha string
	err := s.db.QueryRowContext(ctx,
		`SELECT source_sha FROM repo_sync_plans
		 WHERE repo_id = ? AND source_branch = ? AND target_branch = ? AND status = 'applied'
		 ORDER BY id DESC LIMIT 1`, repoID, sourceBranch, targetBranch).Scan(&sha)
	if err == nil {
		return sha, true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return "", false, fmt.Errorf("load latest applied sync sha: %w", err)
}

// MarkRepoSyncPlanStale transitions a previewed plan to stale.
func (s *Store) MarkRepoSyncPlanStale(ctx context.Context, repoID, planID int64) error {
	if _, err := s.db.ExecContext(ctx,
		`UPDATE repo_sync_plans SET status = 'stale' WHERE id = ? AND repo_id = ? AND status = 'previewed'`,
		planID, repoID); err != nil {
		return fmt.Errorf("mark sync plan stale: %w", err)
	}
	return nil
}

// ApplyRepoSyncPlanParams carries inputs for stage-2 sync application.
type ApplyRepoSyncPlanParams struct {
	PlanID          int64
	RepoID          int64
	SourceRepoID    int64
	SourceBranch    string
	TargetBranch    string
	BaseSHA         string
	SourceSHA       string
	TargetSHA       string
	Commits         []string
	ResultBranch    string
	ResultCommitSHA string
	SnapshotRef     string
	ResultPRNumber  int
	Resolution      string
	ActorID         int64
	Origin          audit.Origin
	IPAddress       string
	Now             time.Time
}

// ApplyRepoSyncPlan applies a previewed plan atomically: marks it applied,
// copies source durable data for synced commits, and records repo.synced audit.
func (s *Store) ApplyRepoSyncPlan(ctx context.Context, params ApplyRepoSyncPlanParams) (model.RepoSyncPlan, error) {
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.RepoSyncPlan{}, fmt.Errorf("begin sync apply transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var status string
	var planRepoID int64
	if err := tx.QueryRowContext(ctx, `SELECT status, repo_id FROM repo_sync_plans WHERE id = ? AND repo_id = ?`, params.PlanID, params.RepoID).Scan(&status, &planRepoID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.RepoSyncPlan{}, model.ErrSyncPlanNotFound
		}
		return model.RepoSyncPlan{}, fmt.Errorf("load sync plan for apply: %w", err)
	}
	if status != "previewed" {
		return model.RepoSyncPlan{}, model.ErrSyncPlanNotPending
	}
	var projectID int64
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM repositories WHERE id = ?`, params.RepoID).Scan(&projectID); err != nil {
		return model.RepoSyncPlan{}, fmt.Errorf("load fork project for sync: %w", err)
	}
	appliedAt := formatTimestamp(now)
	res, err := tx.ExecContext(ctx,
		`UPDATE repo_sync_plans SET status = 'applied', applied_at = ?, result_branch = ?, result_commit_sha = ?,
		 snapshot_ref = ?, result_pr_number = ?, resolution = ?
		 WHERE id = ? AND repo_id = ? AND status = 'previewed'`,
		appliedAt, params.ResultBranch, params.ResultCommitSHA, params.SnapshotRef, params.ResultPRNumber,
		params.Resolution, params.PlanID, params.RepoID,
	)
	if err != nil {
		return model.RepoSyncPlan{}, fmt.Errorf("update sync plan applied: %w", err)
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		return model.RepoSyncPlan{}, model.ErrSyncPlanNotPending
	}
	stats, err := copyRepoDurableDataTx(ctx, tx, params.SourceRepoID, params.RepoID, projectID, params.Commits, false, now)
	if err != nil {
		return model.RepoSyncPlan{}, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE repositories SET size_measure_mark = size_measure_mark + 1 WHERE id = ?`, params.RepoID); err != nil {
		return model.RepoSyncPlan{}, fmt.Errorf("mark fork for size measurement after sync: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "repo.synced",
		ActorID:   audit.Ptr(params.ActorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(params.RepoID),
		Origin:    params.Origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"planId":               params.PlanID,
			"sourceRepoId":         params.SourceRepoID,
			"sourceBranch":         params.SourceBranch,
			"targetBranch":         params.TargetBranch,
			"baseSha":              params.BaseSHA,
			"sourceSha":            params.SourceSHA,
			"targetSha":            params.TargetSHA,
			"syncBranch":           params.ResultBranch,
			"syncCommitSha":        params.ResultCommitSHA,
			"snapshotRef":          params.SnapshotRef,
			"pullRequestNumber":    params.ResultPRNumber,
			"resolution":           params.Resolution,
			"commitsCount":         len(params.Commits),
			"copiedLfsObjects":     stats.LFSObjects,
			"copiedJobs":           stats.Jobs,
			"copiedArtifacts":      stats.Artifacts,
			"copiedRecordPackages": stats.RecordPackages,
			"copiedRecords":        stats.Records,
			"copiedRawEvidence":    stats.RawEvidence,
			"copiedArtifactFiles":  stats.ArtifactFiles,
		},
		CreatedAt: now,
	}); err != nil {
		return model.RepoSyncPlan{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.RepoSyncPlan{}, fmt.Errorf("commit sync apply: %w", err)
	}
	return s.GetRepoSyncPlan(ctx, params.RepoID, params.PlanID)
}

// RecordRepoSyncRejection records repo.sync_conflict/stale audit evidence.
func (s *Store) RecordRepoSyncRejection(ctx context.Context, action string, repoID, planID int64, actorID int64, origin audit.Origin, ipAddress string, metadata map[string]any, now time.Time) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if metadata == nil {
		metadata = map[string]any{}
	}
	metadata["planId"] = planID
	_ = s.RecordAuditEvent(ctx, audit.Event{
		Action: action, ActorID: optionalActorID(actorID), ScopeType: audit.ScopeRepo, ScopeID: audit.Ptr(repoID),
		Origin: origin, IPAddress: ipAddress, Metadata: metadata, CreatedAt: now,
	})
}
