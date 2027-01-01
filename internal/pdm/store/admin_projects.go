package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

func markRepositoryForSizeMeasurementTx(ctx context.Context, tx *sql.Tx, repoID int64, touchChange bool, changeAt string) error {
	var projectID int64
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM repositories WHERE id = ?`, repoID).Scan(&projectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		return fmt.Errorf("load repository for size mark: %w", err)
	}
	if touchChange {
		if _, err := tx.ExecContext(ctx,
			`UPDATE repositories SET size_measure_mark = size_measure_mark + 1, last_change_at = ? WHERE id = ?`,
			changeAt, repoID,
		); err != nil {
			return fmt.Errorf("mark repository size and change time: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET last_change_at = ? WHERE id = ?`, changeAt, projectID); err != nil {
			return fmt.Errorf("update project last change: %w", err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE repositories SET size_measure_mark = size_measure_mark + 1 WHERE id = ?`, repoID,
	); err != nil {
		return fmt.Errorf("mark repository size: %w", err)
	}
	return nil
}

// MarkedRepositorySize identifies a repository and the measurement mark value
// observed before measuring.
type MarkedRepositorySize struct {
	ID   int64
	Mark int64
}

// ListMarkedRepositories returns repositories waiting for a background Git
// disk-usage measurement in deterministic id order.
func (s *Store) ListMarkedRepositories(ctx context.Context) ([]MarkedRepositorySize, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, size_measure_mark FROM repositories
		 WHERE deleted_at IS NULL AND size_measure_mark > 0 ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list marked repositories: %w", err)
	}
	defer rows.Close()
	repos := []MarkedRepositorySize{}
	for rows.Next() {
		var entry MarkedRepositorySize
		if err := rows.Scan(&entry.ID, &entry.Mark); err != nil {
			return nil, fmt.Errorf("scan marked repository: %w", err)
		}
		repos = append(repos, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate marked repositories: %w", err)
	}
	return repos, nil
}

// StoreRepositoryGitSize stores a measured Git disk usage and clears the
// measurement mark only when the mark is still the observed value. A mark
// added while measuring stays pending for a later measurement.
func (s *Store) StoreRepositoryGitSize(ctx context.Context, repoID, gitSize, observedMark int64) (bool, error) {
	if repoID <= 0 || gitSize < 0 || observedMark <= 0 {
		return false, model.NewError("invalid_request", "repository id, git size, and observed mark are required")
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE repositories SET git_size_bytes = ?, size_measure_mark = 0
		 WHERE id = ? AND deleted_at IS NULL AND size_measure_mark = ?`, gitSize, repoID, observedMark)
	if err != nil {
		return false, fmt.Errorf("store repository git size: %w", err)
	}
	affected, _ := result.RowsAffected()
	return affected > 0, nil
}

// RecordBranchDeletedAndMarkSize records the branch deletion audit event and
// marks the repository for background size measurement in one transaction.
func (s *Store) RecordBranchDeletedAndMarkSize(ctx context.Context, event audit.Event, repoID int64) error {
	if repoID <= 0 {
		return model.NewError("invalid_request", "repository id is required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin branch delete record: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := audit.Record(ctx, tx, event); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE repositories SET size_measure_mark = size_measure_mark + 1 WHERE id = ?`, repoID); err != nil {
		return fmt.Errorf("mark repository after branch deletion: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit branch delete record: %w", err)
	}
	return nil
}

func durableProjectUsageMap(ctx context.Context, q quotaQueryer, projectIDs []int64) (map[int64]int64, error) {
	usage := map[int64]int64{}
	if len(projectIDs) == 0 {
		return usage, nil
	}
	placeholders := make([]string, len(projectIDs))
	for i := range projectIDs {
		placeholders[i] = "?"
	}
	args := make([]any, 0, len(projectIDs)*7)
	for clause := 0; clause < 7; clause++ {
		for _, id := range projectIDs {
			args = append(args, id)
		}
	}
	inClause := strings.Join(placeholders, ",")
	query := `SELECT project_id, SUM(size_bytes) FROM (
		SELECT project_id, sha256, MAX(size_bytes) AS size_bytes FROM (
			SELECT r.project_id AS project_id, l.sha256 AS sha256, l.size_bytes AS size_bytes
			FROM lfs_objects l JOIN repositories r ON r.id = l.repo_id
			WHERE r.project_id IN (` + inClause + `) AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, a.sha256 AS sha256, a.size_bytes AS size_bytes
			FROM artifacts a JOIN repositories r ON r.id = a.repo_id
			WHERE r.project_id IN (` + inClause + `) AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, p.manifest_sha256 AS sha256, length(CAST(p.manifest_json AS BLOB)) AS size_bytes
			FROM record_packages p JOIN repositories r ON r.id = p.repo_id
			WHERE r.project_id IN (` + inClause + `) AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, n.payload_sha256 AS sha256, length(CAST(n.payload_json AS BLOB)) AS size_bytes
			FROM normalized_records n JOIN repositories r ON r.id = n.repo_id
			WHERE r.project_id IN (` + inClause + `) AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, e.sha256 AS sha256, e.size_bytes AS size_bytes
			FROM record_package_raw_evidence e JOIN repositories r ON r.id = e.repo_id
			WHERE r.project_id IN (` + inClause + `) AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, f.sha256 AS sha256, f.size_bytes AS size_bytes
			FROM record_package_artifact_files f
			JOIN record_packages p ON p.id = f.package_id
			JOIN repositories r ON r.id = p.repo_id
			WHERE r.project_id IN (` + inClause + `) AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, w.sha256 AS sha256, w.size_bytes AS size_bytes
			FROM work_item_attachments w JOIN repositories r ON r.id = w.repo_id
			WHERE r.project_id IN (` + inClause + `) AND r.is_config_repo = 0 AND r.deleted_at IS NULL
		) GROUP BY project_id, sha256
	) GROUP BY project_id`
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("load project durable storage usage: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var projectID, bytes int64
		if err := rows.Scan(&projectID, &bytes); err != nil {
			return nil, fmt.Errorf("scan project durable storage usage: %w", err)
		}
		usage[projectID] = bytes
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate project durable storage usage: %w", err)
	}
	return usage, nil
}

const adminProjectSummarySelect = `SELECT p.id, p.slug, p.name, p.visibility, p.archived_at,
	p.max_repositories, p.storage_quota_bytes, p.last_change_at,
	u.id, u.username, u.disabled_at,
	(SELECT COUNT(*) FROM repositories r WHERE r.project_id = p.id AND r.is_config_repo = 0 AND r.deleted_at IS NULL),
	(SELECT COUNT(DISTINCT l.repo_id) FROM file_locks l
	 JOIN repositories r ON r.id = l.repo_id
	 JOIN users du ON du.id = l.owner_id
	 WHERE r.project_id = p.id AND r.deleted_at IS NULL AND du.disabled_at IS NOT NULL
	   AND (l.expires_at IS NULL OR l.expires_at = '' OR l.expires_at > ?))
	FROM projects p JOIN users u ON u.id = p.owner_id`

func scanAdminProjectSummary(row scanner) (model.AdminProjectSummary, error) {
	var summary model.AdminProjectSummary
	var visibility string
	var archivedAt, lastChangeAt, disabledAt sql.NullString
	var maxRepos, quota sql.NullInt64
	if err := row.Scan(
		&summary.ID, &summary.Slug, &summary.Name, &visibility, &archivedAt,
		&maxRepos, &quota, &lastChangeAt,
		&summary.Owner.ID, &summary.Owner.Username, &disabledAt,
		&summary.Repositories, &summary.BlockedRepositories,
	); err != nil {
		return model.AdminProjectSummary{}, err
	}
	summary.Visibility = model.Visibility(visibility)
	summary.Archived = archivedAt.Valid
	if maxRepos.Valid {
		value := maxRepos.Int64
		summary.MaxRepositories = &value
	}
	if quota.Valid {
		value := quota.Int64
		summary.StorageLimitBytes = &value
	}
	if lastChangeAt.Valid && strings.TrimSpace(lastChangeAt.String) != "" {
		value := lastChangeAt.String
		summary.LastChangeAt = &value
	}
	summary.Owner.Disabled = disabledAt.Valid
	return summary, nil
}

// ListAdminProjects returns admin project summaries sorted by name.
func (s *Store) ListAdminProjects(ctx context.Context, limit, offset int, now time.Time) ([]model.AdminProjectSummary, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 1000 {
		limit = 1000
	}
	if offset < 0 {
		offset = 0
	}
	if now.IsZero() {
		now = timeNow()
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE deleted_at IS NULL`).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count admin projects: %w", err)
	}
	rows, err := s.db.QueryContext(ctx,
		adminProjectSummarySelect+` WHERE p.deleted_at IS NULL ORDER BY p.name ASC, p.id ASC LIMIT ? OFFSET ?`,
		formatTimestamp(now), limit, offset,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list admin projects: %w", err)
	}
	projects := make([]model.AdminProjectSummary, 0)
	for rows.Next() {
		summary, err := scanAdminProjectSummary(rows)
		if err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("scan admin project: %w", err)
		}
		projects = append(projects, summary)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, fmt.Errorf("iterate admin projects: %w", err)
	}
	rows.Close()
	pageIDs := make([]int64, len(projects))
	for i := range projects {
		pageIDs[i] = projects[i].ID
	}
	usage, err := durableProjectUsageMap(ctx, s.db, pageIDs)
	if err != nil {
		return nil, 0, err
	}
	for i := range projects {
		projects[i].StorageUsedBytes = usage[projects[i].ID]
	}
	return projects, total, nil
}

// GetAdminProjectDetail returns the admin project summary plus approval counts
// and repository details.
func (s *Store) GetAdminProjectDetail(ctx context.Context, projectSlug string, now time.Time) (model.AdminProjectDetail, error) {
	if strings.TrimSpace(projectSlug) == "" {
		return model.AdminProjectDetail{}, model.ErrNotFound
	}
	if now.IsZero() {
		now = timeNow()
	}
	summary, err := scanAdminProjectSummary(s.db.QueryRowContext(ctx,
		adminProjectSummarySelect+` WHERE p.slug = ? AND p.deleted_at IS NULL`, formatTimestamp(now), projectSlug))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.AdminProjectDetail{}, model.ErrNotFound
		}
		return model.AdminProjectDetail{}, fmt.Errorf("load admin project detail: %w", err)
	}
	fileUsage, err := repositoryFileUsageForProjectMap(ctx, s.db, summary.ID)
	if err != nil {
		return model.AdminProjectDetail{}, err
	}
	projectUsage, err := durableProjectUsageMap(ctx, s.db, []int64{summary.ID})
	if err != nil {
		return model.AdminProjectDetail{}, err
	}
	summary.StorageUsedBytes = projectUsage[summary.ID]

	repoRows, err := s.db.QueryContext(ctx,
		`SELECT r.id, r.slug, r.name, r.git_size_bytes, r.visibility, r.visibility_follows_project,
		        r.max_file_bytes, r.delete_merged_branch, r.archived_at, r.last_change_at
		 FROM repositories r JOIN projects p ON p.id = r.project_id
		 WHERE p.slug = ? AND p.deleted_at IS NULL AND r.deleted_at IS NULL
		 ORDER BY r.slug ASC`, projectSlug)
	if err != nil {
		return model.AdminProjectDetail{}, fmt.Errorf("list admin project repositories: %w", err)
	}
	repositories := make([]model.AdminProjectRepository, 0)
	for repoRows.Next() {
		var repo model.AdminProjectRepository
		var gitBytes int64
		var visibility string
		var follows, deleteMerged int
		var maxFile sql.NullInt64
		var archivedAt, lastChange sql.NullString
		if err := repoRows.Scan(&repo.ID, &repo.Slug, &repo.Name, &gitBytes, &visibility,
			&follows, &maxFile, &deleteMerged, &archivedAt, &lastChange); err != nil {
			repoRows.Close()
			return model.AdminProjectDetail{}, fmt.Errorf("scan admin project repository: %w", err)
		}
		repo.SizeBytes = gitBytes + fileUsage[repo.ID]
		repo.Visibility = model.Visibility(visibility)
		repo.VisibilityFollowsProject = follows != 0
		repo.DeleteMergedBranch = deleteMerged != 0
		if maxFile.Valid {
			value := maxFile.Int64
			repo.MaxFileBytes = &value
		}
		repo.Archived = archivedAt.Valid
		if lastChange.Valid && strings.TrimSpace(lastChange.String) != "" {
			value := lastChange.String
			repo.LastChangeAt = &value
		}
		repo.CheckedOut = []model.AdminProjectCheckedOut{}
		repositories = append(repositories, repo)
	}
	if err := repoRows.Err(); err != nil {
		repoRows.Close()
		return model.AdminProjectDetail{}, fmt.Errorf("iterate admin project repositories: %w", err)
	}
	repoRows.Close()

	lockRows, err := s.db.QueryContext(ctx,
		`SELECT l.repo_id, u.id, u.username, MIN(l.created_at),
		        CASE WHEN u.disabled_at IS NOT NULL THEN 1 ELSE 0 END
		 FROM file_locks l
		 JOIN repositories r ON r.id = l.repo_id
		 JOIN projects p ON p.id = r.project_id
		 JOIN users u ON u.id = l.owner_id
		 WHERE p.slug = ? AND p.deleted_at IS NULL AND r.deleted_at IS NULL
		   AND (l.expires_at IS NULL OR l.expires_at = '' OR l.expires_at > ?)
		 GROUP BY l.repo_id, l.owner_id, u.id, u.username
		 ORDER BY l.repo_id ASC, u.username ASC`, projectSlug, formatTimestamp(now))
	if err != nil {
		return model.AdminProjectDetail{}, fmt.Errorf("list admin project checked out: %w", err)
	}
	checkedOut := map[int64][]model.AdminProjectCheckedOut{}
	for lockRows.Next() {
		var repoID int64
		var entry model.AdminProjectCheckedOut
		var disabled int
		if err := lockRows.Scan(&repoID, &entry.UserID, &entry.User, &entry.Since, &disabled); err != nil {
			lockRows.Close()
			return model.AdminProjectDetail{}, fmt.Errorf("scan admin project checked out: %w", err)
		}
		entry.Disabled = disabled != 0
		checkedOut[repoID] = append(checkedOut[repoID], entry)
	}
	if err := lockRows.Err(); err != nil {
		lockRows.Close()
		return model.AdminProjectDetail{}, fmt.Errorf("iterate admin project checked out: %w", err)
	}
	lockRows.Close()
	for i := range repositories {
		if entries := checkedOut[repositories[i].ID]; entries != nil {
			repositories[i].CheckedOut = entries
		}
	}
	return model.AdminProjectDetail{AdminProjectSummary: summary, RepositoryList: repositories}, nil
}

func repositoryFileUsageForProjectMap(ctx context.Context, q quotaQueryer, projectID int64) (map[int64]int64, error) {
	query := `SELECT repo_id, SUM(size_bytes) FROM (
		SELECT repo_id, sha256, MAX(size_bytes) AS size_bytes FROM (
			SELECT r.id AS repo_id, l.sha256 AS sha256, l.size_bytes AS size_bytes
			FROM lfs_objects l JOIN repositories r ON r.id = l.repo_id
			WHERE r.project_id = ? AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.id AS repo_id, a.sha256 AS sha256, a.size_bytes AS size_bytes
			FROM artifacts a JOIN repositories r ON r.id = a.repo_id
			WHERE r.project_id = ? AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.id AS repo_id, p.manifest_sha256 AS sha256, length(CAST(p.manifest_json AS BLOB)) AS size_bytes
			FROM record_packages p JOIN repositories r ON r.id = p.repo_id
			WHERE r.project_id = ? AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.id AS repo_id, n.payload_sha256 AS sha256, length(CAST(n.payload_json AS BLOB)) AS size_bytes
			FROM normalized_records n JOIN repositories r ON r.id = n.repo_id
			WHERE r.project_id = ? AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.id AS repo_id, e.sha256 AS sha256, e.size_bytes AS size_bytes
			FROM record_package_raw_evidence e JOIN repositories r ON r.id = e.repo_id
			WHERE r.project_id = ? AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.id AS repo_id, f.sha256 AS sha256, f.size_bytes AS size_bytes
			FROM record_package_artifact_files f
			JOIN record_packages p ON p.id = f.package_id
			JOIN repositories r ON r.id = p.repo_id
			WHERE r.project_id = ? AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.id AS repo_id, w.sha256 AS sha256, w.size_bytes AS size_bytes
			FROM work_item_attachments w JOIN repositories r ON r.id = w.repo_id
			WHERE r.project_id = ? AND r.deleted_at IS NULL
		) GROUP BY repo_id, sha256
	) GROUP BY repo_id`
	rows, err := q.QueryContext(ctx, query, projectID, projectID, projectID, projectID, projectID, projectID, projectID)
	if err != nil {
		return nil, fmt.Errorf("load project repository file storage usage: %w", err)
	}
	defer rows.Close()
	usage := map[int64]int64{}
	for rows.Next() {
		var repoID, bytes int64
		if err := rows.Scan(&repoID, &bytes); err != nil {
			return nil, fmt.Errorf("scan project repository file storage usage: %w", err)
		}
		usage[repoID] = bytes
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate project repository file storage usage: %w", err)
	}
	return usage, nil
}

// AdminUpdateProjectParams carries admin project updates. Nil fields are
// unchanged; Set flags distinguish explicit null limits.
type AdminUpdateProjectParams struct {
	ProjectID          int64
	Name               *string
	Visibility         *model.Visibility
	OwnerID            *int64
	SetStorageLimit    bool
	StorageLimitBytes  *int64
	SetMaxRepositories bool
	MaxRepositories    *int64
	ActorID            int64
	Origin             audit.Origin
	IPAddress          string
	Now                time.Time
}

// AdminUpdateProject updates project name, visibility, owner, and limits in one
// transaction. The new owner must be active at write time; a disabling
// transaction serializes with this write.
func (s *Store) AdminUpdateProject(ctx context.Context, params AdminUpdateProjectParams) (model.Project, error) {
	if params.ProjectID <= 0 || params.ActorID <= 0 {
		return model.Project{}, model.NewError("invalid_request", "project id and actor id are required")
	}
	if params.SetStorageLimit && params.StorageLimitBytes != nil && *params.StorageLimitBytes < 0 {
		return model.Project{}, model.NewError("invalid_request", "storage_limit_bytes must be null or non-negative")
	}
	if params.SetMaxRepositories && params.MaxRepositories != nil && *params.MaxRepositories < 1 {
		return model.Project{}, model.NewError("invalid_request", "max_repositories must be 1 or more, or null for no limit")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	timestamp := formatTimestamp(now)
	origin := normalizeOrigin(params.Origin)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Project{}, fmt.Errorf("begin admin project update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	project, err := loadProjectForLifecycleTx(ctx, tx, params.ProjectID)
	if err != nil {
		return model.Project{}, err
	}
	changes := map[string]any{}
	newName := project.Name
	if params.Name != nil {
		trimmed := strings.TrimSpace(*params.Name)
		if err := model.ValidateName(trimmed); err != nil {
			return model.Project{}, err
		}
		if trimmed != project.Name {
			newName = trimmed
			changes["name"] = map[string]any{"old": project.Name, "new": newName}
		}
	}
	newVisibility := project.Visibility
	if params.Visibility != nil && *params.Visibility != project.Visibility {
		if err := model.ValidateVisibility(*params.Visibility); err != nil {
			return model.Project{}, err
		}
		newVisibility = *params.Visibility
		rows, err := tx.QueryContext(ctx,
			`SELECT id, slug, visibility, is_config_repo, visibility_follows_project
			 FROM repositories WHERE project_id = ? AND deleted_at IS NULL ORDER BY slug ASC`, project.ID)
		if err != nil {
			return model.Project{}, fmt.Errorf("check project visibility ceiling: %w", err)
		}
		violating := []string{}
		type repoVisibilityChange struct {
			id            int64
			oldVisibility string
			newVisibility string
		}
		visibilityChanges := []repoVisibilityChange{}
		for rows.Next() {
			var repoID int64
			var repoSlug, repoVisibility string
			var isConfig, followsProject int
			if err := rows.Scan(&repoID, &repoSlug, &repoVisibility, &isConfig, &followsProject); err != nil {
				rows.Close()
				return model.Project{}, fmt.Errorf("scan project repository visibility: %w", err)
			}
			if isConfig != 0 || followsProject != 0 {
				if repoVisibility != string(newVisibility) {
					visibilityChanges = append(visibilityChanges, repoVisibilityChange{
						id: repoID, oldVisibility: repoVisibility, newVisibility: string(newVisibility),
					})
				}
				continue
			}
			if err := model.ValidateVisibilityCeiling(newVisibility, model.Visibility(repoVisibility)); err != nil {
				violating = append(violating, repoSlug)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return model.Project{}, fmt.Errorf("iterate project repositories for visibility: %w", err)
		}
		rows.Close()
		if len(violating) > 0 {
			return model.Project{}, model.NewErrorWithDetails("visibility_exceeds_project", "project visibility cannot be narrower than its repositories", map[string]any{
				"repositories": violating,
			})
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE repositories SET visibility = ?, last_change_at = ?
			 WHERE project_id = ? AND deleted_at IS NULL AND (is_config_repo = 1 OR visibility_follows_project = 1)`,
			string(newVisibility), timestamp, project.ID); err != nil {
			return model.Project{}, fmt.Errorf("sync following repository visibility: %w", err)
		}
		for _, changed := range visibilityChanges {
			if err := audit.Record(ctx, tx, audit.Event{
				Action: "repo.updated", ActorID: optionalActorID(params.ActorID),
				ScopeType: audit.ScopeRepo, ScopeID: audit.Ptr(changed.id),
				Origin: origin, IPAddress: params.IPAddress,
				Metadata: map[string]any{
					"repoId": changed.id, "projectId": project.ID,
					"changes": map[string]any{"visibility": map[string]any{"old": changed.oldVisibility, "new": changed.newVisibility}},
				},
				CreatedAt: now,
			}); err != nil {
				return model.Project{}, err
			}
		}
		changes["visibility"] = map[string]any{"old": string(project.Visibility), "new": string(newVisibility)}
	}
	newOwnerID := project.OwnerID
	if params.OwnerID != nil {
		if *params.OwnerID <= 0 {
			return model.Project{}, model.NewError("invalid_request", "owner_id must be a positive user id")
		}
		var username, passwordHash string
		var disabledAt sql.NullString
		if err := tx.QueryRowContext(ctx,
			`SELECT username, password_hash, disabled_at FROM users WHERE id = ?`, *params.OwnerID,
		).Scan(&username, &passwordHash, &disabledAt); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.Project{}, model.ErrUserNotFound
			}
			return model.Project{}, fmt.Errorf("load new project owner: %w", err)
		}
		if strings.EqualFold(strings.TrimSpace(username), "admin") && passwordHash == "" {
			return model.Project{}, model.ErrServerAccount
		}
		if disabledAt.Valid {
			return model.Project{}, model.ErrUserDisabled
		}
		if *params.OwnerID != project.OwnerID {
			newOwnerID = *params.OwnerID
			changes["ownerId"] = map[string]any{"old": project.OwnerID, "new": newOwnerID}
		}
	}
	newQuota := project.StorageQuotaBytes
	if params.SetStorageLimit && !int64PtrValuesEqual(project.StorageQuotaBytes, params.StorageLimitBytes) {
		newQuota = cloneInt64PtrValue(params.StorageLimitBytes)
		changes["storage_limit_bytes"] = map[string]any{"old": limitChangeValue(project.StorageQuotaBytes), "new": limitChangeValue(newQuota)}
	}
	newMaxRepos := project.MaxRepositories
	if params.SetMaxRepositories && !int64PtrValuesEqual(project.MaxRepositories, params.MaxRepositories) {
		newMaxRepos = cloneInt64PtrValue(params.MaxRepositories)
		changes["max_repositories"] = map[string]any{"old": limitChangeValue(project.MaxRepositories), "new": limitChangeValue(newMaxRepos)}
	}
	if len(changes) == 0 {
		return project, nil
	}
	var quotaArg, maxRepoArg any
	if newQuota != nil {
		quotaArg = *newQuota
	}
	if newMaxRepos != nil {
		maxRepoArg = *newMaxRepos
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE projects SET name = ?, visibility = ?, owner_id = ?, storage_quota_bytes = ?, max_repositories = ?, last_change_at = ?
		 WHERE id = ? AND deleted_at IS NULL`,
		newName, string(newVisibility), newOwnerID, quotaArg, maxRepoArg, timestamp, project.ID,
	); err != nil {
		return model.Project{}, fmt.Errorf("update admin project: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "project.updated", ActorID: optionalActorID(params.ActorID),
		ScopeType: audit.ScopeProject, ScopeID: audit.Ptr(project.ID),
		Origin: origin, IPAddress: params.IPAddress,
		Metadata: map[string]any{"projectId": project.ID, "changes": changes}, CreatedAt: now,
	}); err != nil {
		return model.Project{}, err
	}
	updated, err := loadProjectForLifecycleTx(ctx, tx, project.ID)
	if err != nil {
		return model.Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Project{}, fmt.Errorf("commit admin project update: %w", err)
	}
	return updated, nil
}

// ReleaseRepositoryUserLocksParams carries an admin release of all locks owned
// by one user in one repository.
type ReleaseRepositoryUserLocksParams struct {
	RepoID    int64
	UserID    int64
	ActorID   int64
	Origin    audit.Origin
	IPAddress string
	Now       time.Time
}

// ReleaseRepositoryUserLocks deletes all file locks held by UserID on RepoID in
// one transaction with audit evidence attributed to the acting admin.
func (s *Store) ReleaseRepositoryUserLocks(ctx context.Context, params ReleaseRepositoryUserLocksParams) error {
	if params.RepoID <= 0 || params.UserID <= 0 || params.ActorID <= 0 {
		return model.NewError("invalid_request", "repository id, user id, and actor id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := normalizeOrigin(params.Origin)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin admin lock release: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var found int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM repositories WHERE id = ? AND deleted_at IS NULL`, params.RepoID).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		return fmt.Errorf("load repository for lock release: %w", err)
	}
	rows, err := tx.QueryContext(ctx,
		`SELECT lock_group_id, path, scope, expires_at, created_at FROM file_locks WHERE repo_id = ? AND owner_id = ? ORDER BY path ASC`,
		params.RepoID, params.UserID)
	if err != nil {
		return fmt.Errorf("load user repository locks: %w", err)
	}
	paths := []string{}
	groups := map[string]struct{}{}
	for rows.Next() {
		var groupID, path, scope, createdAt string
		var expires sql.NullString
		if err := rows.Scan(&groupID, &path, &scope, &expires, &createdAt); err != nil {
			rows.Close()
			return fmt.Errorf("scan user repository lock: %w", err)
		}
		if lockExpired(expires, now) {
			continue
		}
		groups[groupID] = struct{}{}
		paths = append(paths, path)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate user repository locks: %w", err)
	}
	rows.Close()
	if len(paths) == 0 {
		return model.ErrNotCheckedOut
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM file_locks WHERE repo_id = ? AND owner_id = ?`, params.RepoID, params.UserID); err != nil {
		return fmt.Errorf("delete user repository locks: %w", err)
	}
	groupIDs := make([]string, 0, len(groups))
	for id := range groups {
		groupIDs = append(groupIDs, id)
	}
	sort.Strings(groupIDs)
	sort.Strings(paths)
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "repo.lock_released", ActorID: optionalActorID(params.ActorID),
		ScopeType: audit.ScopeRepo, ScopeID: audit.Ptr(params.RepoID),
		Origin: origin, IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"targetUserId": params.UserID, "lockGroupIds": groupIDs, "paths": paths,
			"releasedByAdmin": true,
		},
		CreatedAt: now,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit admin lock release: %w", err)
	}
	return nil
}
