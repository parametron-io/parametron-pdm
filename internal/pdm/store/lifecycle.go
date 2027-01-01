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

const maxLifecycleDescriptionLength = 2048

func int64PtrValuesEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func stringPointer(value string) *string {
	return &value
}

func limitChangeValue(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func validateLifecycleDescription(value string) (string, error) {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) > maxLifecycleDescriptionLength {
		return "", model.NewError("invalid_request", "description must be at most 2048 characters")
	}
	if strings.ContainsAny(trimmed, "\x00\r") {
		return "", model.NewError("invalid_request", "description contains invalid control characters")
	}
	return trimmed, nil
}

func lastProjectSlug(id int64) string {
	return fmt.Sprintf("deleted-%d", id)
}

func lastRepositorySlug(id int64) string {
	return fmt.Sprintf("deleted-%d", id)
}

func loadProjectForLifecycleTx(ctx context.Context, tx *sql.Tx, id int64) (model.Project, error) {
	project, err := scanProject(tx.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM projects WHERE id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Project{}, model.ErrNotFound
		}
		return model.Project{}, fmt.Errorf("load project for lifecycle: %w", err)
	}
	if project.DeletedAt != nil {
		return model.Project{}, model.ErrNotFound
	}
	return project, nil
}

func loadRepositoryForLifecycleTx(ctx context.Context, tx *sql.Tx, id int64) (model.Repository, error) {
	repository, err := scanRepository(tx.QueryRowContext(ctx, `SELECT `+repositoryColumns+` FROM repositories WHERE id = ?`, id))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Repository{}, model.ErrNotFound
		}
		return model.Repository{}, fmt.Errorf("load repository for lifecycle: %w", err)
	}
	if repository.DeletedAt != nil {
		return model.Repository{}, model.ErrNotFound
	}
	return repository, nil
}

// UpdateProjectLifecycleParams carries project display/rename/visibility
// updates. Nil fields are left unchanged.
type UpdateProjectLifecycleParams struct {
	ProjectID   int64
	Slug        *string
	Name        *string
	Description *string
	Visibility  *model.Visibility
	ActorID     int64
	Origin      audit.Origin
	IPAddress   string
	Now         time.Time
}

// UpdateProjectLifecycle applies active project metadata/visibility updates
// atomically with project.updated audit evidence.
func (s *Store) UpdateProjectLifecycle(ctx context.Context, params UpdateProjectLifecycleParams) (model.Project, error) {
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Project{}, fmt.Errorf("begin project update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	project, err := loadProjectForLifecycleTx(ctx, tx, params.ProjectID)
	if err != nil {
		return model.Project{}, err
	}
	if project.ArchivedAt != nil {
		return model.Project{}, model.ErrProjectArchived
	}
	changes := map[string]any{}
	newSlug, newName, newDescription := project.Slug, project.Name, project.Description
	newVisibility := project.Visibility
	if params.Slug != nil && *params.Slug != project.Slug {
		if err := model.ValidateSlug(*params.Slug); err != nil {
			return model.Project{}, err
		}
		exists, err := slugExists(ctx, tx, `SELECT 1 FROM projects WHERE slug = ? AND id <> ?`, *params.Slug, project.ID)
		if err != nil {
			return model.Project{}, fmt.Errorf("check project slug uniqueness: %w", err)
		}
		if exists {
			return model.Project{}, model.ErrProjectExists
		}
		newSlug = *params.Slug
		changes["slug"] = map[string]any{"old": project.Slug, "new": newSlug}
	}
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
	if params.Description != nil {
		trimmed, err := validateLifecycleDescription(*params.Description)
		if err != nil {
			return model.Project{}, err
		}
		if trimmed != project.Description {
			newDescription = trimmed
			changes["description"] = map[string]any{"old": project.Description, "new": newDescription}
		}
	}
	if params.Visibility != nil && *params.Visibility != project.Visibility {
		if err := model.ValidateVisibility(*params.Visibility); err != nil {
			return model.Project{}, err
		}
		newVisibility = *params.Visibility
		rows, err := tx.QueryContext(ctx, `SELECT id, slug, visibility, is_config_repo, visibility_follows_project FROM repositories WHERE project_id = ? AND deleted_at IS NULL ORDER BY slug ASC`, project.ID)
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
		rows.Close()
		if len(violating) > 0 {
			return model.Project{}, model.NewErrorWithDetails("visibility_exceeds_project", "project visibility cannot be narrower than its repositories", map[string]any{
				"repositories": violating,
			})
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE repositories SET visibility = ?, last_change_at = ? WHERE project_id = ? AND deleted_at IS NULL AND (is_config_repo = 1 OR visibility_follows_project = 1)`,
			string(newVisibility), formatTimestamp(now), project.ID); err != nil {
			return model.Project{}, fmt.Errorf("sync following repository visibility: %w", err)
		}
		for _, changed := range visibilityChanges {
			if err := audit.Record(ctx, tx, audit.Event{
				Action: "repo.updated", ActorID: optionalActorID(params.ActorID),
				ScopeType: audit.ScopeRepo, ScopeID: audit.Ptr(changed.id),
				Origin: normalizedOrigin(params.Origin), IPAddress: params.IPAddress,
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
	if len(changes) == 0 {
		return project, nil
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE projects SET slug = ?, name = ?, description = ?, visibility = ?, last_change_at = ? WHERE id = ? AND deleted_at IS NULL`,
		newSlug, newName, newDescription, string(newVisibility), formatTimestamp(now), project.ID,
	); err != nil {
		if isUniqueConstraint(err) {
			return model.Project{}, model.ErrProjectExists
		}
		return model.Project{}, fmt.Errorf("update project lifecycle: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "project.updated", ActorID: optionalActorID(params.ActorID),
		ScopeType: audit.ScopeProject, ScopeID: audit.Ptr(project.ID),
		Origin: normalizedOrigin(params.Origin), IPAddress: params.IPAddress,
		Metadata: map[string]any{"projectId": project.ID, "changes": changes}, CreatedAt: now,
	}); err != nil {
		return model.Project{}, err
	}
	updated, err := loadProjectForLifecycleTx(ctx, tx, project.ID)
	if err != nil {
		return model.Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Project{}, fmt.Errorf("commit project update: %w", err)
	}
	return updated, nil
}

// UpdateRepositoryLifecycleParams carries repository display/rename/visibility
// and repository-default setting updates. Nil/Set=false fields are left
// unchanged.
type UpdateRepositoryLifecycleParams struct {
	RepoID                   int64
	Slug                     *string
	Name                     *string
	Description              *string
	Visibility               *model.Visibility
	VisibilityFollowsProject *bool
	MaxFileBytesSet          bool
	MaxFileBytes             *int64
	DeleteMergedBranch       *bool
	ActorID                  int64
	Origin                   audit.Origin
	IPAddress                string
	Now                      time.Time
}

// UpdateRepositoryLifecycle applies active repository metadata/visibility
// updates atomically with repo.updated audit evidence.
func (s *Store) UpdateRepositoryLifecycle(ctx context.Context, params UpdateRepositoryLifecycleParams) (model.Repository, error) {
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Repository{}, fmt.Errorf("begin repository update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	repository, err := loadRepositoryForLifecycleTx(ctx, tx, params.RepoID)
	if err != nil {
		return model.Repository{}, err
	}
	if repository.ArchivedAt != nil {
		return model.Repository{}, model.ErrRepositoryArchived
	}
	project, err := loadProjectForLifecycleTx(ctx, tx, repository.ProjectID)
	if err != nil {
		return model.Repository{}, err
	}
	if project.ArchivedAt != nil {
		return model.Repository{}, model.ErrProjectArchived
	}
	changes := map[string]any{}
	newSlug, newName, newDescription := repository.Slug, repository.Name, repository.Description
	newVisibility := repository.Visibility
	newVisibilityFollowsProject := repository.VisibilityFollowsProject
	newMaxFileBytes := cloneInt64PtrValue(repository.MaxFileBytes)
	newDeleteMergedBranch := repository.DeleteMergedBranch
	if params.Slug != nil && *params.Slug != repository.Slug {
		if err := model.ValidateSlug(*params.Slug); err != nil {
			return model.Repository{}, err
		}
		if repository.IsConfigRepo {
			return model.Repository{}, model.ErrConfigRepoProtected
		}
		exists, err := slugExists(ctx, tx, `SELECT 1 FROM repositories WHERE project_id = ? AND slug = ? AND id <> ?`,
			repository.ProjectID, *params.Slug, repository.ID)
		if err != nil {
			return model.Repository{}, fmt.Errorf("check repository slug uniqueness: %w", err)
		}
		if exists {
			return model.Repository{}, model.ErrRepositoryExists
		}
		newSlug = *params.Slug
		changes["slug"] = map[string]any{"old": repository.Slug, "new": newSlug}
	}
	if params.Name != nil {
		trimmed := strings.TrimSpace(*params.Name)
		if err := model.ValidateName(trimmed); err != nil {
			return model.Repository{}, err
		}
		if trimmed != repository.Name {
			if repository.IsConfigRepo {
				return model.Repository{}, model.ErrConfigRepoProtected
			}
			newName = trimmed
			changes["name"] = map[string]any{"old": repository.Name, "new": newName}
		}
	}
	if params.Description != nil {
		trimmed, err := validateLifecycleDescription(*params.Description)
		if err != nil {
			return model.Repository{}, err
		}
		if trimmed != repository.Description {
			newDescription = trimmed
			changes["description"] = map[string]any{"old": repository.Description, "new": newDescription}
		}
	}
	if params.VisibilityFollowsProject != nil && *params.VisibilityFollowsProject && params.Visibility != nil {
		return model.Repository{}, model.NewError("invalid_request", "visibility and visibility_follows_project cannot be combined when visibility_follows_project is true")
	}
	if repository.IsConfigRepo && (params.VisibilityFollowsProject != nil || params.MaxFileBytesSet || params.DeleteMergedBranch != nil) {
		return model.Repository{}, model.ErrConfigRepoProtected
	}
	if params.Visibility != nil && *params.Visibility != repository.Visibility {
		if err := model.ValidateVisibility(*params.Visibility); err != nil {
			return model.Repository{}, err
		}
		if err := model.ValidateVisibilityCeiling(project.Visibility, *params.Visibility); err != nil {
			return model.Repository{}, err
		}
		newVisibility = *params.Visibility
		changes["visibility"] = map[string]any{"old": string(repository.Visibility), "new": string(newVisibility)}
	}
	if params.Visibility != nil && repository.VisibilityFollowsProject {
		newVisibilityFollowsProject = false
		changes["visibility_follows_project"] = map[string]any{"old": true, "new": false}
	}
	if params.VisibilityFollowsProject != nil {
		desired := *params.VisibilityFollowsProject
		if desired {
			if project.Visibility != newVisibility {
				changes["visibility"] = map[string]any{"old": string(newVisibility), "new": string(project.Visibility)}
				newVisibility = project.Visibility
			}
		}
		if desired != newVisibilityFollowsProject {
			changes["visibility_follows_project"] = map[string]any{"old": newVisibilityFollowsProject, "new": desired}
			newVisibilityFollowsProject = desired
		}
	}
	if params.MaxFileBytesSet {
		if params.MaxFileBytes != nil && *params.MaxFileBytes < 1 {
			return model.Repository{}, model.NewError("invalid_request", "max_file_bytes must be 1 or more, or null for no limit")
		}
		if !int64PtrValuesEqual(repository.MaxFileBytes, params.MaxFileBytes) {
			oldValue := limitChangeValue(repository.MaxFileBytes)
			newValue := limitChangeValue(params.MaxFileBytes)
			changes["max_file_bytes"] = map[string]any{"old": oldValue, "new": newValue}
		}
		newMaxFileBytes = cloneInt64PtrValue(params.MaxFileBytes)
	}
	if params.DeleteMergedBranch != nil && *params.DeleteMergedBranch != repository.DeleteMergedBranch {
		newDeleteMergedBranch = *params.DeleteMergedBranch
		changes["delete_merged_branch"] = map[string]any{"old": repository.DeleteMergedBranch, "new": newDeleteMergedBranch}
	}
	if len(changes) == 0 {
		return repository, nil
	}
	followsArg := 0
	if newVisibilityFollowsProject {
		followsArg = 1
	}
	deleteMergedArg := 0
	if newDeleteMergedBranch {
		deleteMergedArg = 1
	}
	var maxFileArg any
	if newMaxFileBytes != nil {
		maxFileArg = *newMaxFileBytes
	}
	timestamp := formatTimestamp(now)
	if _, err := tx.ExecContext(ctx,
		`UPDATE repositories SET slug = ?, name = ?, description = ?, visibility = ?, visibility_follows_project = ?, max_file_bytes = ?, delete_merged_branch = ?, last_change_at = ? WHERE id = ? AND deleted_at IS NULL`,
		newSlug, newName, newDescription, string(newVisibility), followsArg, maxFileArg, deleteMergedArg, timestamp, repository.ID,
	); err != nil {
		if isUniqueConstraint(err) {
			return model.Repository{}, model.ErrRepositoryExists
		}
		return model.Repository{}, fmt.Errorf("update repository lifecycle: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET last_change_at = ? WHERE id = ?`, timestamp, repository.ProjectID); err != nil {
		return model.Repository{}, fmt.Errorf("update project last change: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "repo.updated", ActorID: optionalActorID(params.ActorID),
		ScopeType: audit.ScopeRepo, ScopeID: audit.Ptr(repository.ID),
		Origin: normalizedOrigin(params.Origin), IPAddress: params.IPAddress,
		Metadata: map[string]any{"repoId": repository.ID, "projectId": repository.ProjectID, "changes": changes}, CreatedAt: now,
	}); err != nil {
		return model.Repository{}, err
	}
	updated, err := loadRepositoryForLifecycleTx(ctx, tx, repository.ID)
	if err != nil {
		return model.Repository{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Repository{}, fmt.Errorf("commit repository update: %w", err)
	}
	return updated, nil
}

// SetProjectArchived archives/unarchives a project with idempotent audit.
func (s *Store) SetProjectArchived(ctx context.Context, projectID, actorID int64, archived bool, origin audit.Origin, ipAddress string, now time.Time) (model.Project, bool, error) {
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Project{}, false, fmt.Errorf("begin project archive: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	project, err := loadProjectForLifecycleTx(ctx, tx, projectID)
	if err != nil {
		return model.Project{}, false, err
	}
	if archived == (project.ArchivedAt != nil) {
		return project, false, nil
	}
	action := "project.unarchived"
	timestamp := formatTimestamp(now)
	if archived {
		action = "project.archived"
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET archived_at = ?, last_change_at = ? WHERE id = ?`, timestamp, timestamp, project.ID); err != nil {
			return model.Project{}, false, fmt.Errorf("archive project: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET archived_at = NULL, last_change_at = ? WHERE id = ?`, timestamp, project.ID); err != nil {
			return model.Project{}, false, fmt.Errorf("unarchive project: %w", err)
		}
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: action, ActorID: optionalActorID(actorID),
		ScopeType: audit.ScopeProject, ScopeID: audit.Ptr(project.ID),
		Origin: normalizedOrigin(origin), IPAddress: ipAddress,
		Metadata: map[string]any{"projectId": project.ID, "slug": project.Slug}, CreatedAt: now,
	}); err != nil {
		return model.Project{}, false, err
	}
	updated, err := loadProjectForLifecycleTx(ctx, tx, project.ID)
	if err != nil {
		return model.Project{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return model.Project{}, false, fmt.Errorf("commit project archive: %w", err)
	}
	return updated, true, nil
}

// SetRepositoryArchived archives/unarchives a repository with idempotent audit.
func (s *Store) SetRepositoryArchived(ctx context.Context, repoID, actorID int64, archived bool, origin audit.Origin, ipAddress string, now time.Time) (model.Repository, bool, error) {
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Repository{}, false, fmt.Errorf("begin repository archive: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	repository, err := loadRepositoryForLifecycleTx(ctx, tx, repoID)
	if err != nil {
		return model.Repository{}, false, err
	}
	if archived && repository.IsConfigRepo {
		return model.Repository{}, false, model.ErrConfigRepoProtected
	}
	if archived == (repository.ArchivedAt != nil) {
		return repository, false, nil
	}
	action := "repo.unarchived"
	timestamp := formatTimestamp(now)
	if archived {
		action = "repo.archived"
		if _, err := tx.ExecContext(ctx, `UPDATE repositories SET archived_at = ?, last_change_at = ? WHERE id = ?`, timestamp, timestamp, repository.ID); err != nil {
			return model.Repository{}, false, fmt.Errorf("archive repository: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE repositories SET archived_at = NULL, last_change_at = ? WHERE id = ?`, timestamp, repository.ID); err != nil {
			return model.Repository{}, false, fmt.Errorf("unarchive repository: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET last_change_at = ? WHERE id = ?`, timestamp, repository.ProjectID); err != nil {
		return model.Repository{}, false, fmt.Errorf("update project last change: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: action, ActorID: optionalActorID(actorID),
		ScopeType: audit.ScopeRepo, ScopeID: audit.Ptr(repository.ID),
		Origin: normalizedOrigin(origin), IPAddress: ipAddress,
		Metadata: map[string]any{"repoId": repository.ID, "projectId": repository.ProjectID, "slug": repository.Slug}, CreatedAt: now,
	}); err != nil {
		return model.Repository{}, false, err
	}
	updated, err := loadRepositoryForLifecycleTx(ctx, tx, repository.ID)
	if err != nil {
		return model.Repository{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return model.Repository{}, false, fmt.Errorf("commit repository archive: %w", err)
	}
	return updated, true, nil
}

func activeLockPathsTx(ctx context.Context, tx *sql.Tx, repoID int64, now time.Time) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT path, expires_at FROM file_locks WHERE repo_id = ? ORDER BY path ASC`, repoID)
	if err != nil {
		return nil, fmt.Errorf("list active locks: %w", err)
	}
	defer rows.Close()
	paths := []string{}
	for rows.Next() {
		var path string
		var expires sql.NullString
		if err := rows.Scan(&path, &expires); err != nil {
			return nil, fmt.Errorf("scan active lock: %w", err)
		}
		active := true
		if expires.Valid && expires.String != "" {
			if parsed, err := time.Parse(time.RFC3339Nano, expires.String); err == nil {
				active = parsed.After(now)
			}
		}
		if active {
			paths = append(paths, path)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return paths, nil
}

func activeJobIDsTx(ctx context.Context, tx *sql.Tx, repoID int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM jobs WHERE repo_id = ? AND status IN ('queued', 'running') ORDER BY id ASC`, repoID)
	if err != nil {
		return nil, fmt.Errorf("list active jobs: %w", err)
	}
	defer rows.Close()
	ids := []int64{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func openPRNumbersTx(ctx context.Context, tx *sql.Tx, repoID int64) ([]int, error) {
	rows, err := tx.QueryContext(ctx, `SELECT number FROM work_items WHERE repo_id = ? AND kind = 'pr' AND state = 'open' ORDER BY number ASC`, repoID)
	if err != nil {
		return nil, fmt.Errorf("list open pull requests: %w", err)
	}
	defer rows.Close()
	numbers := []int{}
	for rows.Next() {
		var number int
		if err := rows.Scan(&number); err != nil {
			return nil, err
		}
		numbers = append(numbers, number)
	}
	return numbers, rows.Err()
}

// DeleteRepositoryLifecycleParams controls soft-delete retention semantics.
type DeleteRepositoryLifecycleParams struct {
	RepoID    int64
	ActorID   int64
	Force     bool
	Origin    audit.Origin
	IPAddress string
	Now       time.Time
}

// DeleteRepositoryLifecycle soft-deletes a repository (releasing its slug while
// retaining rows, Git, objects and provenance), with active-work and force
// safety checks and repo.deleted audit evidence.
func (s *Store) DeleteRepositoryLifecycle(ctx context.Context, params DeleteRepositoryLifecycleParams) (model.RepositoryDeleteResult, error) {
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.RepositoryDeleteResult{}, fmt.Errorf("begin repository deletion: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	repository, err := loadRepositoryForLifecycleTx(ctx, tx, params.RepoID)
	if err != nil {
		return model.RepositoryDeleteResult{}, err
	}
	if repository.IsConfigRepo {
		return model.RepositoryDeleteResult{}, model.ErrConfigRepoProtected
	}
	locks, err := activeLockPathsTx(ctx, tx, repository.ID, now)
	if err != nil {
		return model.RepositoryDeleteResult{}, model.NewError("storage_failed", "check active locks failed")
	}
	if len(locks) > 0 {
		return model.RepositoryDeleteResult{}, model.NewErrorWithDetails("repository_has_active_locks", "repository has active file locks", map[string]any{
			"repo_id": repository.ID, "paths": locks,
		})
	}
	jobs, err := activeJobIDsTx(ctx, tx, repository.ID)
	if err != nil {
		return model.RepositoryDeleteResult{}, model.NewError("storage_failed", "check active jobs failed")
	}
	if len(jobs) > 0 {
		return model.RepositoryDeleteResult{}, model.NewErrorWithDetails("repository_has_active_jobs", "repository has active jobs", map[string]any{
			"repo_id": repository.ID, "job_ids": jobs,
		})
	}
	prs, err := openPRNumbersTx(ctx, tx, repository.ID)
	if err != nil {
		return model.RepositoryDeleteResult{}, model.NewError("storage_failed", "check open pull requests failed")
	}
	if len(prs) > 0 {
		return model.RepositoryDeleteResult{}, model.NewErrorWithDetails("repository_has_open_pull_requests", "repository has open pull requests", map[string]any{
			"repo_id": repository.ID, "pr_numbers": prs,
		})
	}
	var forkRefs, syncPlans int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM repositories WHERE forked_from_repo_id = ? AND deleted_at IS NULL`, repository.ID).Scan(&forkRefs); err != nil {
		return model.RepositoryDeleteResult{}, fmt.Errorf("count fork references: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM repo_sync_plans WHERE source_repo_id = ? OR repo_id = ?`, repository.ID, repository.ID).Scan(&syncPlans); err != nil {
		return model.RepositoryDeleteResult{}, fmt.Errorf("count sync plans: %w", err)
	}
	if !params.Force && (forkRefs > 0 || syncPlans > 0) {
		return model.RepositoryDeleteResult{}, model.NewErrorWithDetails("force_required", "repository has fork/sync provenance references; pass force=true to retain provenance and delete", map[string]any{
			"repo_id": repository.ID, "fork_references": forkRefs, "sync_plans": syncPlans,
		})
	}
	deletedAt := formatTimestamp(now)
	origin := normalizedOrigin(params.Origin)
	if _, err := tx.ExecContext(ctx,
		`UPDATE repositories SET forked_from_source_deleted_at = ? WHERE forked_from_repo_id = ? AND deleted_at IS NULL AND forked_from_source_deleted_at IS NULL`,
		deletedAt, repository.ID,
	); err != nil {
		return model.RepositoryDeleteResult{}, fmt.Errorf("mark fork source deleted: %w", err)
	}
	newSlug := lastRepositorySlug(repository.ID)
	if _, err := tx.ExecContext(ctx,
		`UPDATE repositories SET deleted_at = ?, slug = ? WHERE id = ? AND deleted_at IS NULL`,
		deletedAt, newSlug, repository.ID,
	); err != nil {
		return model.RepositoryDeleteResult{}, fmt.Errorf("soft delete repository: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET last_change_at = ? WHERE id = ?`, deletedAt, repository.ProjectID); err != nil {
		return model.RepositoryDeleteResult{}, fmt.Errorf("update project last change: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "repo.deleted", ActorID: optionalActorID(params.ActorID),
		ScopeType: audit.ScopeRepo, ScopeID: audit.Ptr(repository.ID),
		Origin: origin, IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"repoId": repository.ID, "projectId": repository.ProjectID,
			"oldSlug": repository.Slug, "oldName": repository.Name, "newSlug": newSlug,
			"deletedAt": deletedAt, "forkReferences": forkRefs, "syncPlans": syncPlans,
			"forced": params.Force, "retention": "soft_delete",
		},
		CreatedAt: now,
	}); err != nil {
		return model.RepositoryDeleteResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.RepositoryDeleteResult{}, fmt.Errorf("commit repository deletion: %w", err)
	}
	return model.RepositoryDeleteResult{
		RepoID: repository.ID, ProjectID: repository.ProjectID,
		Slug: repository.Slug, Name: repository.Name, DeletedAt: deletedAt,
		ForkReferences: forkRefs, SyncPlans: syncPlans, Forced: params.Force,
	}, nil
}

// DeleteProjectLifecycleParams controls soft-delete retention semantics.
type DeleteProjectLifecycleParams struct {
	ProjectID int64
	ActorID   int64
	Force     bool
	Origin    audit.Origin
	IPAddress string
	Now       time.Time
}

// DeleteProjectLifecycle soft-deletes a project and its repositories while
// retaining rows, Git, objects, audit and fork/sync provenance.
func (s *Store) DeleteProjectLifecycle(ctx context.Context, params DeleteProjectLifecycleParams) (model.ProjectDeleteResult, error) {
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.ProjectDeleteResult{}, fmt.Errorf("begin project deletion: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	project, err := loadProjectForLifecycleTx(ctx, tx, params.ProjectID)
	if err != nil {
		return model.ProjectDeleteResult{}, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT `+repositoryColumns+` FROM repositories WHERE project_id = ? AND deleted_at IS NULL ORDER BY slug ASC`, project.ID)
	if err != nil {
		return model.ProjectDeleteResult{}, fmt.Errorf("list project repositories for deletion: %w", err)
	}
	repositories := []model.Repository{}
	for rows.Next() {
		repo, err := scanRepository(rows)
		if err != nil {
			rows.Close()
			return model.ProjectDeleteResult{}, fmt.Errorf("scan project repository for deletion: %w", err)
		}
		repositories = append(repositories, repo)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return model.ProjectDeleteResult{}, err
	}
	lockDetails := make([]map[string]any, 0)
	jobDetails := make([]map[string]any, 0)
	prDetails := make([]map[string]any, 0)
	for _, repo := range repositories {
		locks, err := activeLockPathsTx(ctx, tx, repo.ID, now)
		if err != nil {
			return model.ProjectDeleteResult{}, model.NewError("storage_failed", "check active locks failed")
		}
		if len(locks) > 0 {
			lockDetails = append(lockDetails, map[string]any{"repo_id": repo.ID, "slug": repo.Slug, "paths": locks})
		}
		jobs, err := activeJobIDsTx(ctx, tx, repo.ID)
		if err != nil {
			return model.ProjectDeleteResult{}, model.NewError("storage_failed", "check active jobs failed")
		}
		if len(jobs) > 0 {
			jobDetails = append(jobDetails, map[string]any{"repo_id": repo.ID, "slug": repo.Slug, "job_ids": jobs})
		}
		prs, err := openPRNumbersTx(ctx, tx, repo.ID)
		if err != nil {
			return model.ProjectDeleteResult{}, model.NewError("storage_failed", "check open pull requests failed")
		}
		if len(prs) > 0 {
			prDetails = append(prDetails, map[string]any{"repo_id": repo.ID, "slug": repo.Slug, "pr_numbers": prs})
		}
	}
	if len(lockDetails) > 0 {
		return model.ProjectDeleteResult{}, model.NewErrorWithDetails("project_has_active_locks", "project has active file locks", map[string]any{"repositories": lockDetails})
	}
	if len(jobDetails) > 0 {
		return model.ProjectDeleteResult{}, model.NewErrorWithDetails("project_has_active_jobs", "project has active jobs", map[string]any{"repositories": jobDetails})
	}
	if len(prDetails) > 0 {
		return model.ProjectDeleteResult{}, model.NewErrorWithDetails("project_has_open_pull_requests", "project has open pull requests", map[string]any{"repositories": prDetails})
	}
	nonConfigRepos := 0
	for _, repo := range repositories {
		if !repo.IsConfigRepo {
			nonConfigRepos++
		}
	}
	var forkRefs, syncPlans int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM repositories f JOIN repositories src ON f.forked_from_repo_id = src.id
		 WHERE src.project_id = ? AND f.deleted_at IS NULL`, project.ID).Scan(&forkRefs); err != nil {
		return model.ProjectDeleteResult{}, fmt.Errorf("count project fork references: %w", err)
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM repo_sync_plans
		 WHERE source_repo_id IN (SELECT id FROM repositories WHERE project_id = ? AND deleted_at IS NULL)`,
		project.ID).Scan(&syncPlans); err != nil {
		return model.ProjectDeleteResult{}, fmt.Errorf("count project sync plans: %w", err)
	}
	if !params.Force && (nonConfigRepos > 0 || forkRefs > 0 || syncPlans > 0) {
		return model.ProjectDeleteResult{}, model.NewErrorWithDetails("force_required", "project has repositories or fork/sync provenance; pass force=true to retain provenance and delete", map[string]any{
			"project_id": project.ID, "non_config_repositories": nonConfigRepos,
			"fork_references": forkRefs, "sync_plans": syncPlans,
		})
	}
	deletedAt := formatTimestamp(now)
	origin := normalizedOrigin(params.Origin)
	if _, err := tx.ExecContext(ctx,
		`UPDATE repositories SET forked_from_source_deleted_at = ?
		 WHERE forked_from_repo_id IN (SELECT id FROM repositories WHERE project_id = ? AND deleted_at IS NULL)
		   AND deleted_at IS NULL AND forked_from_source_deleted_at IS NULL`,
		deletedAt, project.ID,
	); err != nil {
		return model.ProjectDeleteResult{}, fmt.Errorf("mark project fork sources deleted: %w", err)
	}
	deletedRepos := make([]model.ProjectDeletedRepository, 0, len(repositories))
	auditRepos := make([]map[string]any, 0, len(repositories))
	for _, repo := range repositories {
		newSlug := lastRepositorySlug(repo.ID)
		if _, err := tx.ExecContext(ctx,
			`UPDATE repositories SET deleted_at = ?, slug = ? WHERE id = ? AND deleted_at IS NULL`,
			deletedAt, newSlug, repo.ID,
		); err != nil {
			return model.ProjectDeleteResult{}, fmt.Errorf("soft delete project repository: %w", err)
		}
		deletedRepos = append(deletedRepos, model.ProjectDeletedRepository{
			RepoID: repo.ID, Slug: repo.Slug, Name: repo.Name, IsConfigRepo: repo.IsConfigRepo,
		})
		auditRepos = append(auditRepos, map[string]any{
			"repoId": repo.ID, "oldSlug": repo.Slug, "oldName": repo.Name,
			"newSlug": newSlug, "isConfigRepo": repo.IsConfigRepo,
		})
		if err := audit.Record(ctx, tx, audit.Event{
			Action: "repo.deleted", ActorID: optionalActorID(params.ActorID),
			ScopeType: audit.ScopeRepo, ScopeID: audit.Ptr(repo.ID),
			Origin: origin, IPAddress: params.IPAddress,
			Metadata: map[string]any{
				"repoId": repo.ID, "projectId": project.ID, "projectDeleted": true,
				"oldSlug": repo.Slug, "oldName": repo.Name, "newSlug": newSlug,
				"deletedAt": deletedAt, "forced": params.Force, "retention": "soft_delete",
			},
			CreatedAt: now,
		}); err != nil {
			return model.ProjectDeleteResult{}, err
		}
	}
	newProjectSlug := lastProjectSlug(project.ID)
	if _, err := tx.ExecContext(ctx,
		`UPDATE projects SET deleted_at = ?, slug = ? WHERE id = ? AND deleted_at IS NULL`,
		deletedAt, newProjectSlug, project.ID,
	); err != nil {
		return model.ProjectDeleteResult{}, fmt.Errorf("soft delete project: %w", err)
	}
	sort.Slice(deletedRepos, func(i, j int) bool { return deletedRepos[i].Slug < deletedRepos[j].Slug })
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "project.deleted", ActorID: optionalActorID(params.ActorID),
		ScopeType: audit.ScopeProject, ScopeID: audit.Ptr(project.ID),
		Origin: origin, IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"projectId": project.ID, "oldSlug": project.Slug, "oldName": project.Name,
			"newSlug": newProjectSlug, "deletedAt": deletedAt,
			"repositories": auditRepos, "forkReferences": forkRefs, "syncPlans": syncPlans,
			"forced": params.Force, "retention": "soft_delete",
		},
		CreatedAt: now,
	}); err != nil {
		return model.ProjectDeleteResult{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ProjectDeleteResult{}, fmt.Errorf("commit project deletion: %w", err)
	}
	return model.ProjectDeleteResult{
		ProjectID: project.ID, Slug: project.Slug, Name: project.Name, DeletedAt: deletedAt,
		Repositories: deletedRepos, ForkReferences: forkRefs, SyncPlans: syncPlans, Forced: params.Force,
	}, nil
}
