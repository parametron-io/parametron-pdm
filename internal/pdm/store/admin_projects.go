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

const repoDurableSizeUnion = `
	SELECT l.sha256 AS sha256, l.size_bytes AS size_bytes
	FROM lfs_objects l WHERE l.repo_id = %d
	UNION ALL
	SELECT a.sha256 AS sha256, a.size_bytes AS size_bytes
	FROM artifacts a WHERE a.repo_id = %d
	UNION ALL
	SELECT p.manifest_sha256 AS sha256, length(CAST(p.manifest_json AS BLOB)) AS size_bytes
	FROM record_packages p WHERE p.repo_id = %d
	UNION ALL
	SELECT n.payload_sha256 AS sha256, length(CAST(n.payload_json AS BLOB)) AS size_bytes
	FROM normalized_records n WHERE n.repo_id = %d
	UNION ALL
	SELECT e.sha256 AS sha256, e.size_bytes AS size_bytes
	FROM record_package_raw_evidence e WHERE e.repo_id = %d
	UNION ALL
	SELECT f.sha256 AS sha256, f.size_bytes AS size_bytes
	FROM record_package_artifact_files f JOIN record_packages p ON p.id = f.package_id
	WHERE p.repo_id = %d
	UNION ALL
	SELECT w.sha256 AS sha256, w.size_bytes AS size_bytes
	FROM work_item_attachments w WHERE w.repo_id = %d`

func repositoryFileStorageBytesWith(ctx context.Context, q quotaQueryer, repoID int64) (int64, error) {
	union := fmt.Sprintf(repoDurableSizeUnion, repoID, repoID, repoID, repoID, repoID, repoID, repoID)
	query := `SELECT COALESCE(SUM(size_bytes), 0) FROM (
		SELECT sha256, MAX(size_bytes) AS size_bytes FROM (` + union + `) GROUP BY sha256
	)`
	var total int64
	if err := q.QueryRowContext(ctx, query).Scan(&total); err != nil {
		return 0, fmt.Errorf("sum repository file storage size: %w", err)
	}
	return total, nil
}

func updateRepositorySizeTx(ctx context.Context, tx *sql.Tx, repoID, gitSize int64, touchChange bool, changeAt string) error {
	var projectID int64
	if err := tx.QueryRowContext(ctx, `SELECT project_id FROM repositories WHERE id = ?`, repoID).Scan(&projectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		return fmt.Errorf("load repository for size update: %w", err)
	}
	fileSize, err := repositoryFileStorageBytesWith(ctx, tx, repoID)
	if err != nil {
		return err
	}
	if touchChange {
		if _, err := tx.ExecContext(ctx,
			`UPDATE repositories SET size_bytes = ?, size_git_bytes = ?, last_change_at = ? WHERE id = ?`,
			fileSize+gitSize, gitSize, changeAt, repoID,
		); err != nil {
			return fmt.Errorf("update repository size and change time: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET last_change_at = ? WHERE id = ?`, changeAt, projectID); err != nil {
			return fmt.Errorf("update project last change: %w", err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE repositories SET size_bytes = ?, size_git_bytes = ? WHERE id = ?`,
		fileSize+gitSize, gitSize, repoID,
	); err != nil {
		return fmt.Errorf("update repository size: %w", err)
	}
	return nil
}

// UpdateRepositorySize recalculates stored repository file size and combines it
// with the supplied reachable Git object size. touchChange also updates the
// repository and project last_change_at timestamps.
func (s *Store) UpdateRepositorySize(ctx context.Context, repoID, gitSize int64, touchChange bool, now time.Time) error {
	if repoID <= 0 || gitSize < 0 {
		return model.NewError("invalid_request", "repository id and git size are required")
	}
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin repository size update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := updateRepositorySizeTx(ctx, tx, repoID, gitSize, touchChange, formatTimestamp(now)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit repository size update: %w", err)
	}
	return nil
}

// RepositoryIDsNeedingGitSize returns repositories whose Git size has not yet
// been backfilled or set.
func (s *Store) RepositoryIDsNeedingGitSize(ctx context.Context) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM repositories WHERE size_git_bytes IS NULL ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list repositories needing size backfill: %w", err)
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan repository size backfill id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate repository size backfill ids: %w", err)
	}
	return ids, nil
}

// BackfillRepositorySize stores the measured Git size and SQL-derived file
// storage size for one repository without changing last_change_at.
func (s *Store) BackfillRepositorySize(ctx context.Context, repoID, gitSize int64) error {
	if repoID <= 0 || gitSize < 0 {
		return model.NewError("invalid_request", "repository id and git size are required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin repository size backfill: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := updateRepositorySizeTx(ctx, tx, repoID, gitSize, false, ""); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit repository size backfill: %w", err)
	}
	return nil
}

// MarkMissingGitSizesZero marks repositories without a local Git directory as
// measured with zero Git bytes.
func (s *Store) MarkMissingGitSizesZero(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE repositories SET size_git_bytes = 0 WHERE size_git_bytes IS NULL`); err != nil {
		return fmt.Errorf("mark missing git sizes zero: %w", err)
	}
	return nil
}

func durableProjectUsageMap(ctx context.Context, q quotaQueryer) (map[int64]int64, error) {
	query := `SELECT project_id, SUM(size_bytes) FROM (
		SELECT project_id, sha256, MAX(size_bytes) AS size_bytes FROM (
			SELECT r.project_id AS project_id, l.sha256 AS sha256, l.size_bytes AS size_bytes
			FROM lfs_objects l JOIN repositories r ON r.id = l.repo_id
			WHERE r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, a.sha256 AS sha256, a.size_bytes AS size_bytes
			FROM artifacts a JOIN repositories r ON r.id = a.repo_id
			WHERE r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, p.manifest_sha256 AS sha256, length(CAST(p.manifest_json AS BLOB)) AS size_bytes
			FROM record_packages p JOIN repositories r ON r.id = p.repo_id
			WHERE r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, n.payload_sha256 AS sha256, length(CAST(n.payload_json AS BLOB)) AS size_bytes
			FROM normalized_records n JOIN repositories r ON r.id = n.repo_id
			WHERE r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, e.sha256 AS sha256, e.size_bytes AS size_bytes
			FROM record_package_raw_evidence e JOIN repositories r ON r.id = e.repo_id
			WHERE r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, f.sha256 AS sha256, f.size_bytes AS size_bytes
			FROM record_package_artifact_files f
			JOIN record_packages p ON p.id = f.package_id
			JOIN repositories r ON r.id = p.repo_id
			WHERE r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT r.project_id AS project_id, w.sha256 AS sha256, w.size_bytes AS size_bytes
			FROM work_item_attachments w JOIN repositories r ON r.id = w.repo_id
			WHERE r.is_config_repo = 0 AND r.deleted_at IS NULL
		) GROUP BY project_id, sha256
	) GROUP BY project_id`
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("load project durable storage usage: %w", err)
	}
	defer rows.Close()
	usage := map[int64]int64{}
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
	usage, err := durableProjectUsageMap(ctx, s.db)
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
	fileUsage, err := repositoryProjectFileUsage(ctx, s.db, summary.ID)
	if err != nil {
		return model.AdminProjectDetail{}, err
	}
	summary.StorageUsedBytes = fileUsage

	repoRows, err := s.db.QueryContext(ctx,
		`SELECT r.id, r.slug, r.name, r.size_bytes, r.visibility, r.visibility_follows_project,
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
		var visibility string
		var follows, deleteMerged int
		var maxFile sql.NullInt64
		var archivedAt, lastChange sql.NullString
		if err := repoRows.Scan(&repo.ID, &repo.Slug, &repo.Name, &repo.SizeBytes, &visibility,
			&follows, &maxFile, &deleteMerged, &archivedAt, &lastChange); err != nil {
			repoRows.Close()
			return model.AdminProjectDetail{}, fmt.Errorf("scan admin project repository: %w", err)
		}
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
		`SELECT l.repo_id, u.username, MIN(l.created_at),
		        CASE WHEN u.disabled_at IS NOT NULL THEN 1 ELSE 0 END
		 FROM file_locks l
		 JOIN repositories r ON r.id = l.repo_id
		 JOIN projects p ON p.id = r.project_id
		 JOIN users u ON u.id = l.owner_id
		 WHERE p.slug = ? AND p.deleted_at IS NULL AND r.deleted_at IS NULL
		   AND (l.expires_at IS NULL OR l.expires_at = '' OR l.expires_at > ?)
		 GROUP BY l.repo_id, l.owner_id, u.username
		 ORDER BY l.repo_id ASC, u.username ASC`, projectSlug, formatTimestamp(now))
	if err != nil {
		return model.AdminProjectDetail{}, fmt.Errorf("list admin project checked out: %w", err)
	}
	checkedOut := map[int64][]model.AdminProjectCheckedOut{}
	for lockRows.Next() {
		var repoID int64
		var entry model.AdminProjectCheckedOut
		var disabled int
		if err := lockRows.Scan(&repoID, &entry.User, &entry.Since, &disabled); err != nil {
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

func repositoryProjectFileUsage(ctx context.Context, q quotaQueryer, projectID int64) (int64, error) {
	query := `SELECT COALESCE(SUM(size_bytes), 0) FROM (
		SELECT sha256, MAX(size_bytes) AS size_bytes FROM (
			SELECT l.sha256 AS sha256, l.size_bytes AS size_bytes
			FROM lfs_objects l JOIN repositories r ON r.id = l.repo_id
			WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT a.sha256 AS sha256, a.size_bytes AS size_bytes
			FROM artifacts a JOIN repositories r ON r.id = a.repo_id
			WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT p.manifest_sha256 AS sha256, length(CAST(p.manifest_json AS BLOB)) AS size_bytes
			FROM record_packages p JOIN repositories r ON r.id = p.repo_id
			WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT n.payload_sha256 AS sha256, length(CAST(n.payload_json AS BLOB)) AS size_bytes
			FROM normalized_records n JOIN repositories r ON r.id = n.repo_id
			WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT e.sha256 AS sha256, e.size_bytes AS size_bytes
			FROM record_package_raw_evidence e JOIN repositories r ON r.id = e.repo_id
			WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT f.sha256 AS sha256, f.size_bytes AS size_bytes
			FROM record_package_artifact_files f
			JOIN record_packages p ON p.id = f.package_id
			JOIN repositories r ON r.id = p.repo_id
			WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
			UNION ALL
			SELECT w.sha256 AS sha256, w.size_bytes AS size_bytes
			FROM work_item_attachments w JOIN repositories r ON r.id = w.repo_id
			WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
		) GROUP BY sha256
	)`
	var total int64
	if err := q.QueryRowContext(ctx, query, projectID, projectID, projectID, projectID, projectID, projectID, projectID).Scan(&total); err != nil {
		return 0, fmt.Errorf("sum project file storage usage: %w", err)
	}
	return total, nil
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
