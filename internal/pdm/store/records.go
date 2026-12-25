package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/recordpkg"
)

func insertRecordPackageTx(
	ctx context.Context,
	tx *sql.Tx,
	job model.Job,
	runnerID int64,
	pkg recordpkg.Package,
	now time.Time,
	origin audit.Origin,
	ipAddress string,
) (int64, error) {
	createdAt := formatTimestamp(now)
	var projectID int64
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM repositories WHERE id = ?`, job.RepoID).Scan(&projectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, model.ErrNotFound
		}
		return 0, fmt.Errorf("load package repository: %w", err)
	}
	var runnerArg any
	if runnerID > 0 {
		runnerArg = runnerID
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO record_packages (project_id, repo_id, commit_sha, job_id, runner_id, schema_version, layout_version,
		 package_key, manifest_sha256, manifest_json, ownership_json, record_count, raw_evidence_count, artifact_file_count, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		projectID, job.RepoID, job.CommitSHA, job.ID, runnerArg,
		pkg.SchemaVersion, pkg.LayoutVersion, pkg.PackageKey, pkg.ManifestSHA256,
		string(pkg.ManifestJSON), pkg.OwnershipJSON, pkg.RecordCount, pkg.RawEvidenceCount, pkg.ArtifactFileCount, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return 0, model.ErrRecordPackageConflict
		}
		return 0, fmt.Errorf("insert record package: %w", err)
	}
	packageID, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("resolve record package id: %w", err)
	}
	recordIDsBySequence := make(map[int]int64, len(pkg.Records))
	for _, record := range pkg.Records {
		kindsJSON, err := json.Marshal(nonNilStrings(record.InputKinds))
		if err != nil {
			return 0, err
		}
		identitiesJSON, err := json.Marshal(nonNilStrings(record.InputIdentities))
		if err != nil {
			return 0, err
		}
		result, err := tx.ExecContext(ctx,
			`INSERT INTO normalized_records (package_id, project_id, repo_id, commit_sha, job_id, sequence, family,
			 outcome_key, record_key, identity_id, identity_algorithm, contract_path, payload_json, payload_sha256,
			 provenance_json, source_revision_id, plan_id, plan_hash, input_kinds_json, input_identities_json,
			 verification_outcome, failure_class, artifact_path, artifact_filename, artifact_checksum_sha256, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			packageID, projectID, job.RepoID, job.CommitSHA, job.ID, record.Sequence, record.Family,
			record.OutcomeKey, record.RecordKey, record.IdentityID, record.IdentityAlgorithm, record.ContractPath,
			record.PayloadJSON, record.PayloadSHA256, record.ProvenanceJSON, record.SourceRevisionID,
			record.PlanID, record.PlanHash, string(kindsJSON), string(identitiesJSON),
			record.VerificationOutcome, record.FailureClass, record.ArtifactPath, record.ArtifactFilename,
			record.ArtifactChecksum, createdAt,
		)
		if err != nil {
			if isUniqueConstraint(err) {
				return 0, model.NewError("record_package_invalid", "duplicate normalized record identity or contract path")
			}
			return 0, fmt.Errorf("insert normalized record: %w", err)
		}
		recordID, err := result.LastInsertId()
		if err != nil {
			return 0, fmt.Errorf("resolve normalized record id: %w", err)
		}
		recordIDsBySequence[record.Sequence] = recordID
		for inputIndex, input := range record.Inputs {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO normalized_record_inputs (record_id, sequence, kind, identity, digest_sha256) VALUES (?, ?, ?, ?, ?)`,
				recordID, inputIndex, input.Kind, input.Identity, input.DigestSHA256,
			); err != nil {
				return 0, fmt.Errorf("insert normalized record input: %w", err)
			}
		}
	}
	for _, raw := range pkg.RawEvidence {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO record_package_raw_evidence (package_id, project_id, repo_id, commit_sha, job_id, contract_path,
			 outcome_key, sha256, size_bytes, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			packageID, projectID, job.RepoID, job.CommitSHA, job.ID, raw.ContractPath, raw.OutcomeKey, raw.SHA256, raw.SizeBytes, createdAt,
		); err != nil {
			return 0, fmt.Errorf("insert record package raw evidence: %w", err)
		}
	}
	for _, artifactFile := range pkg.ArtifactFiles {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO record_package_artifact_files (package_id, contract_path, sha256, size_bytes, created_at)
			 VALUES (?, ?, ?, ?, ?)`,
			packageID, artifactFile.ContractPath, artifactFile.SHA256, artifactFile.SizeBytes, createdAt,
		); err != nil {
			return 0, fmt.Errorf("insert record package artifact file: %w", err)
		}
	}
	// Link artifact records to PDM artifact rows for the job, deterministic by name.
	for _, record := range pkg.Records {
		if record.Family != "artifact" || record.ArtifactChecksum == "" {
			continue
		}
		recordID := recordIDsBySequence[record.Sequence]
		rows, err := tx.QueryContext(ctx,
			`SELECT id, name, sha256 FROM artifacts WHERE job_id = ? ORDER BY name ASC`, job.ID,
		)
		if err != nil {
			return 0, fmt.Errorf("load artifacts for record links: %w", err)
		}
		type artifactCandidate struct {
			id, name, sha256 string
			artifactID       int64
		}
		candidates := make([]artifactCandidate, 0)
		for rows.Next() {
			var artifactID int64
			var name, sha string
			if err := rows.Scan(&artifactID, &name, &sha); err != nil {
				rows.Close()
				return 0, err
			}
			if sha != record.ArtifactChecksum {
				continue
			}
			if record.ArtifactPath != "" && name == record.ArtifactPath {
				candidates = []artifactCandidate{{artifactID: artifactID, name: name, sha256: sha}}
				break
			}
			candidates = append(candidates, artifactCandidate{artifactID: artifactID, name: name, sha256: sha})
		}
		rows.Close()
		if len(candidates) == 0 && record.ArtifactFilename != "" {
			rows, err := tx.QueryContext(ctx,
				`SELECT id, name, sha256 FROM artifacts WHERE job_id = ? ORDER BY name ASC`, job.ID,
			)
			if err == nil {
				for rows.Next() {
					var artifactID int64
					var name, sha string
					if scanErr := rows.Scan(&artifactID, &name, &sha); scanErr == nil && strings.HasSuffix(name, record.ArtifactFilename) {
						candidates = append(candidates, artifactCandidate{artifactID: artifactID, name: name, sha256: sha})
						break
					}
				}
				rows.Close()
			}
		}
		for _, candidate := range candidates {
			if _, err := tx.ExecContext(ctx,
				`INSERT OR IGNORE INTO normalized_record_artifact_links (record_id, artifact_id, created_at) VALUES (?, ?, ?)`,
				recordID, candidate.artifactID, createdAt,
			); err != nil {
				return 0, fmt.Errorf("insert record artifact link: %w", err)
			}
		}
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:          "record_package.ingested",
		ActorCredential: fmt.Sprintf("runner:%d", runnerID),
		ScopeType:       audit.ScopeRepo,
		ScopeID:         audit.Ptr(job.RepoID),
		Origin:          origin,
		IPAddress:       ipAddress,
		Metadata: map[string]any{
			"packageId":         packageID,
			"jobId":             job.ID,
			"packageKey":        pkg.PackageKey,
			"schemaVersion":     pkg.SchemaVersion,
			"layoutVersion":     pkg.LayoutVersion,
			"recordCount":       pkg.RecordCount,
			"rawEvidenceCount":  pkg.RawEvidenceCount,
			"artifactFileCount": pkg.ArtifactFileCount,
			"commitSha":         job.CommitSHA,
		},
		CreatedAt: now,
	}); err != nil {
		return 0, err
	}
	return packageID, nil
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// RecordPackageListFilter filters record package listing.
type RecordPackageListFilter struct {
	ProjectID  int64
	RepoIDs    []int64
	CommitSHA  string
	JobID      int64
	PackageKey string
	Limit      int
	Offset     int
}

// ListRecordPackages lists packages in deterministic ascending id order.
func (s *Store) ListRecordPackages(ctx context.Context, filter RecordPackageListFilter) ([]model.RecordPackage, int, error) {
	where, args := buildRecordPackageWhere(filter, "p")
	countQuery := `SELECT COUNT(*) FROM record_packages p` + where
	var total int
	if err := s.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count record packages: %w", err)
	}
	limit := normalizeLimit(filter.Limit)
	offset := normalizeOffset(filter.Offset)
	query := `SELECT p.id, p.project_id, p.repo_id, p.commit_sha, p.job_id, p.runner_id, p.schema_version, p.layout_version,
	                 p.package_key, p.manifest_sha256, p.manifest_json, p.ownership_json, p.record_count,
	                 p.raw_evidence_count, p.artifact_file_count, p.created_at
	          FROM record_packages p` + where + ` ORDER BY p.id ASC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list record packages: %w", err)
	}
	defer rows.Close()
	packages := make([]model.RecordPackage, 0)
	for rows.Next() {
		pkg, err := scanRecordPackage(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan record package: %w", err)
		}
		packages = append(packages, pkg)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate record packages: %w", err)
	}
	return packages, total, nil
}

func buildRecordPackageWhere(filter RecordPackageListFilter, alias string) (string, []any) {
	clauses := make([]string, 0)
	args := make([]any, 0)
	if filter.ProjectID > 0 {
		clauses = append(clauses, alias+".project_id = ?")
		args = append(args, filter.ProjectID)
	}
	if len(filter.RepoIDs) > 0 {
		placeholders := make([]string, len(filter.RepoIDs))
		for i, repoID := range filter.RepoIDs {
			placeholders[i] = "?"
			args = append(args, repoID)
		}
		clauses = append(clauses, alias+".repo_id IN ("+strings.Join(placeholders, ",")+")")
	}
	if strings.TrimSpace(filter.CommitSHA) != "" {
		clauses = append(clauses, alias+".commit_sha = ?")
		args = append(args, strings.TrimSpace(filter.CommitSHA))
	}
	if filter.JobID > 0 {
		clauses = append(clauses, alias+".job_id = ?")
		args = append(args, filter.JobID)
	}
	if strings.TrimSpace(filter.PackageKey) != "" {
		clauses = append(clauses, alias+".package_key = ?")
		args = append(args, strings.TrimSpace(filter.PackageKey))
	}
	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// RecordQueryFilter filters normalized record queries.
type RecordQueryFilter struct {
	ProjectID           int64
	RepoIDs             []int64
	CommitSHA           string
	JobID               int64
	PackageID           int64
	Family              string
	OutcomeKey          string
	RecordKey           string
	IdentityID          string
	ContractPath        string
	PlanID              string
	PlanHash            string
	SourceRevisionID    string
	InputKind           string
	InputIdentity       string
	VerificationOutcome string
	FailureClass        string
	Limit               int
	Offset              int
}

// ListRecords lists normalized records deterministically by package id and
// manifest sequence with pagination.
func (s *Store) ListRecords(ctx context.Context, filter RecordQueryFilter) ([]model.NormalizedRecord, int, error) {
	where, args := buildRecordWhere(filter)
	countQuery := `SELECT COUNT(*) FROM normalized_records r JOIN record_packages p ON p.id = r.package_id` + where
	var total int
	if err := s.db.QueryRowContext(ctx, countQuery, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count normalized records: %w", err)
	}
	limit := normalizeLimit(filter.Limit)
	offset := normalizeOffset(filter.Offset)
	query := `SELECT r.id, r.package_id, r.project_id, r.repo_id, r.commit_sha, r.job_id, r.sequence, r.family,
	                 r.outcome_key, r.record_key, r.identity_id, r.identity_algorithm, r.contract_path, r.payload_json,
	                 r.payload_sha256, r.provenance_json, r.source_revision_id, r.plan_id, r.plan_hash, r.input_kinds_json,
	                 r.input_identities_json, r.verification_outcome, r.failure_class, r.created_at
	          FROM normalized_records r JOIN record_packages p ON p.id = r.package_id` + where +
		` ORDER BY p.id ASC, r.sequence ASC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("list normalized records: %w", err)
	}
	defer rows.Close()
	records := make([]model.NormalizedRecord, 0)
	for rows.Next() {
		record, err := scanNormalizedRecord(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan normalized record: %w", err)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate normalized records: %w", err)
	}
	return records, total, nil
}

func buildRecordWhere(filter RecordQueryFilter) (string, []any) {
	clauses := make([]string, 0)
	args := make([]any, 0)
	add := func(clause string, value any) {
		clauses = append(clauses, clause)
		args = append(args, value)
	}
	if filter.ProjectID > 0 {
		add("r.project_id = ?", filter.ProjectID)
	}
	if len(filter.RepoIDs) > 0 {
		placeholders := make([]string, len(filter.RepoIDs))
		for i, repoID := range filter.RepoIDs {
			placeholders[i] = "?"
			args = append(args, repoID)
		}
		clauses = append(clauses, "r.repo_id IN ("+strings.Join(placeholders, ",")+")")
	}
	if strings.TrimSpace(filter.CommitSHA) != "" {
		add("r.commit_sha = ?", strings.TrimSpace(filter.CommitSHA))
	}
	if filter.JobID > 0 {
		add("r.job_id = ?", filter.JobID)
	}
	if filter.PackageID > 0 {
		add("r.package_id = ?", filter.PackageID)
	}
	if strings.TrimSpace(filter.Family) != "" {
		add("r.family = ?", strings.TrimSpace(filter.Family))
	}
	if strings.TrimSpace(filter.OutcomeKey) != "" {
		add("r.outcome_key = ?", strings.TrimSpace(filter.OutcomeKey))
	}
	if strings.TrimSpace(filter.RecordKey) != "" {
		add("r.record_key = ?", strings.TrimSpace(filter.RecordKey))
	}
	if strings.TrimSpace(filter.IdentityID) != "" {
		add("r.identity_id = ?", strings.TrimSpace(filter.IdentityID))
	}
	if strings.TrimSpace(filter.ContractPath) != "" {
		add("r.contract_path = ?", strings.TrimSpace(filter.ContractPath))
	}
	if strings.TrimSpace(filter.PlanID) != "" {
		add("r.plan_id = ?", strings.TrimSpace(filter.PlanID))
	}
	if strings.TrimSpace(filter.PlanHash) != "" {
		add("r.plan_hash = ?", strings.TrimSpace(filter.PlanHash))
	}
	if strings.TrimSpace(filter.SourceRevisionID) != "" {
		add("r.source_revision_id = ?", strings.TrimSpace(filter.SourceRevisionID))
	}
	if strings.TrimSpace(filter.VerificationOutcome) != "" {
		add("r.verification_outcome = ?", strings.TrimSpace(filter.VerificationOutcome))
	}
	if strings.TrimSpace(filter.FailureClass) != "" {
		add("r.failure_class = ?", strings.TrimSpace(filter.FailureClass))
	}
	if strings.TrimSpace(filter.InputKind) != "" || strings.TrimSpace(filter.InputIdentity) != "" {
		clauses = append(clauses, `EXISTS (SELECT 1 FROM normalized_record_inputs ri WHERE ri.record_id = r.id
		 AND (? = '' OR ri.kind = ?) AND (? = '' OR ri.identity = ?))`)
		kind := strings.TrimSpace(filter.InputKind)
		identity := strings.TrimSpace(filter.InputIdentity)
		args = append(args, kind, kind, identity, identity)
	}
	if len(clauses) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(clauses, " AND "), args
}

// GetRecordPackageByJob loads the accepted package for a job.
func (s *Store) GetRecordPackageByJob(ctx context.Context, jobID int64) (model.RecordPackage, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, project_id, repo_id, commit_sha, job_id, runner_id, schema_version, layout_version,
		        package_key, manifest_sha256, manifest_json, ownership_json, record_count,
		        raw_evidence_count, artifact_file_count, created_at
		 FROM record_packages WHERE job_id = ?`, jobID,
	)
	pkg, err := scanRecordPackage(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.RecordPackage{}, model.ErrRecordPackageNotFound
		}
		return model.RecordPackage{}, fmt.Errorf("load record package by job: %w", err)
	}
	return pkg, nil
}

// GetRecordPackageByID loads one accepted package for a repository.
func (s *Store) GetRecordPackageByID(ctx context.Context, repoID, packageID int64) (model.RecordPackage, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, project_id, repo_id, commit_sha, job_id, runner_id, schema_version, layout_version,
		        package_key, manifest_sha256, manifest_json, ownership_json, record_count,
		        raw_evidence_count, artifact_file_count, created_at
		 FROM record_packages WHERE id = ? AND repo_id = ?`, packageID, repoID,
	)
	pkg, err := scanRecordPackage(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.RecordPackage{}, model.ErrRecordPackageNotFound
		}
		return model.RecordPackage{}, fmt.Errorf("load record package: %w", err)
	}
	return pkg, nil
}

// GetNormalizedRecord loads one normalized record by repository and id.
func (s *Store) GetNormalizedRecord(ctx context.Context, repoID, recordID int64) (model.NormalizedRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, package_id, project_id, repo_id, commit_sha, job_id, sequence, family,
		        outcome_key, record_key, identity_id, identity_algorithm, contract_path, payload_json,
		        payload_sha256, provenance_json, source_revision_id, plan_id, plan_hash, input_kinds_json,
		        input_identities_json, verification_outcome, failure_class, created_at
		 FROM normalized_records WHERE id = ? AND repo_id = ?`, recordID, repoID,
	)
	record, err := scanNormalizedRecord(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.NormalizedRecord{}, model.ErrRecordNotFound
		}
		return model.NormalizedRecord{}, fmt.Errorf("load normalized record: %w", err)
	}
	return record, nil
}

// ListRecordPackageRawEvidence lists raw evidence metadata ordered by contract path.
func (s *Store) ListRecordPackageRawEvidence(ctx context.Context, packageID int64) ([]model.RecordPackageRawEvidence, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, package_id, project_id, repo_id, commit_sha, job_id, contract_path, outcome_key, sha256, size_bytes, created_at
		 FROM record_package_raw_evidence WHERE package_id = ? ORDER BY contract_path ASC`, packageID,
	)
	if err != nil {
		return nil, fmt.Errorf("list raw evidence: %w", err)
	}
	defer rows.Close()
	items := make([]model.RecordPackageRawEvidence, 0)
	for rows.Next() {
		var item model.RecordPackageRawEvidence
		if err := rows.Scan(&item.ID, &item.PackageID, &item.ProjectID, &item.RepoID, &item.CommitSHA, &item.JobID,
			&item.ContractPath, &item.OutcomeKey, &item.SHA256, &item.SizeBytes, &item.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan raw evidence: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate raw evidence: %w", err)
	}
	return items, nil
}

// ListRecordPackageArtifactFiles lists packaged artifact payload metadata.
func (s *Store) ListRecordPackageArtifactFiles(ctx context.Context, packageID int64) ([]model.RecordPackageArtifactFile, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, package_id, contract_path, sha256, size_bytes, created_at
		 FROM record_package_artifact_files WHERE package_id = ? ORDER BY contract_path ASC`, packageID,
	)
	if err != nil {
		return nil, fmt.Errorf("list record package artifact files: %w", err)
	}
	defer rows.Close()
	items := make([]model.RecordPackageArtifactFile, 0)
	for rows.Next() {
		var item model.RecordPackageArtifactFile
		if err := rows.Scan(&item.ID, &item.PackageID, &item.ContractPath, &item.SHA256, &item.SizeBytes, &item.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan record package artifact file: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate record package artifact files: %w", err)
	}
	return items, nil
}

// ListRecordArtifactLinks returns artifact links for record ids.
func (s *Store) ListRecordArtifactLinks(ctx context.Context, recordIDs []int64) (map[int64][]model.RecordArtifactLink, error) {
	links := map[int64][]model.RecordArtifactLink{}
	if len(recordIDs) == 0 {
		return links, nil
	}
	unique := map[int64]struct{}{}
	ids := make([]int64, 0, len(recordIDs))
	for _, id := range recordIDs {
		if _, ok := unique[id]; ok {
			continue
		}
		unique[id] = struct{}{}
		ids = append(ids, id)
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT l.record_id, a.id, a.name, a.content_type, a.size_bytes, a.sha256
		 FROM normalized_record_artifact_links l JOIN artifacts a ON a.id = l.artifact_id
		 WHERE l.record_id IN (`+strings.Join(placeholders, ",")+`)
		 ORDER BY l.record_id ASC, a.name ASC, a.id ASC`, args...,
	)
	if err != nil {
		return nil, fmt.Errorf("list record artifact links: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var link model.RecordArtifactLink
		if err := rows.Scan(&link.RecordID, &link.ArtifactID, &link.Name, &link.ContentType, &link.SizeBytes, &link.SHA256); err != nil {
			return nil, fmt.Errorf("scan record artifact link: %w", err)
		}
		links[link.RecordID] = append(links[link.RecordID], link)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate record artifact links: %w", err)
	}
	return links, nil
}

func normalizeLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > 200 {
		return 200
	}
	return limit
}

func normalizeOffset(offset int) int {
	if offset < 0 {
		return 0
	}
	return offset
}

func scanRecordPackage(row scanner) (model.RecordPackage, error) {
	var pkg model.RecordPackage
	var runnerID sql.NullInt64
	var manifestJSON, ownershipJSON string
	if err := row.Scan(
		&pkg.ID, &pkg.ProjectID, &pkg.RepoID, &pkg.CommitSHA, &pkg.JobID, &runnerID,
		&pkg.SchemaVersion, &pkg.LayoutVersion, &pkg.PackageKey, &pkg.ManifestSHA256,
		&manifestJSON, &ownershipJSON, &pkg.RecordCount, &pkg.RawEvidenceCount,
		&pkg.ArtifactFileCount, &pkg.CreatedAt,
	); err != nil {
		return model.RecordPackage{}, err
	}
	if runnerID.Valid {
		value := runnerID.Int64
		pkg.RunnerID = &value
	}
	if strings.TrimSpace(manifestJSON) != "" {
		pkg.Manifest = json.RawMessage(manifestJSON)
	}
	if strings.TrimSpace(ownershipJSON) != "" {
		pkg.Ownership = json.RawMessage(ownershipJSON)
	}
	return pkg, nil
}

func scanNormalizedRecord(row scanner) (model.NormalizedRecord, error) {
	var record model.NormalizedRecord
	var payloadJSON, provenanceJSON, kindsJSON, identitiesJSON string
	if err := row.Scan(
		&record.ID, &record.PackageID, &record.ProjectID, &record.RepoID, &record.CommitSHA,
		&record.JobID, &record.Sequence, &record.Family, &record.OutcomeKey, &record.RecordKey,
		&record.IdentityID, &record.IdentityAlgorithm, &record.ContractPath, &payloadJSON,
		&record.PayloadSHA256, &provenanceJSON, &record.SourceRevisionID, &record.PlanID,
		&record.PlanHash, &kindsJSON, &identitiesJSON, &record.VerificationOutcome,
		&record.FailureClass, &record.CreatedAt,
	); err != nil {
		return model.NormalizedRecord{}, err
	}
	if strings.TrimSpace(payloadJSON) != "" {
		record.Payload = json.RawMessage(payloadJSON)
	}
	if strings.TrimSpace(provenanceJSON) != "" {
		record.Provenance = json.RawMessage(provenanceJSON)
	}
	_ = json.Unmarshal([]byte(kindsJSON), &record.InputKinds)
	_ = json.Unmarshal([]byte(identitiesJSON), &record.InputIdentities)
	sort.Strings(record.InputKinds)
	sort.Strings(record.InputIdentities)
	return record, nil
}

// ListPackageRecords lists all records of one package ordered by manifest sequence.
func (s *Store) ListPackageRecords(ctx context.Context, packageID int64) ([]model.NormalizedRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, package_id, project_id, repo_id, commit_sha, job_id, sequence, family,
		        outcome_key, record_key, identity_id, identity_algorithm, contract_path, payload_json,
		        payload_sha256, provenance_json, source_revision_id, plan_id, plan_hash, input_kinds_json,
		        input_identities_json, verification_outcome, failure_class, created_at
		 FROM normalized_records WHERE package_id = ? ORDER BY sequence ASC`, packageID,
	)
	if err != nil {
		return nil, fmt.Errorf("list package records: %w", err)
	}
	defer rows.Close()
	records := make([]model.NormalizedRecord, 0)
	for rows.Next() {
		record, err := scanNormalizedRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("scan package record: %w", err)
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate package records: %w", err)
	}
	return records, nil
}
