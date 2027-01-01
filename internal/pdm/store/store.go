package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/storage"
)

// Store is the SQL persistence layer for PDM metadata. It writes audit events
// in the same transaction as the domain mutation they describe.
type Store struct {
	db *storage.DB
}

// New builds a Store over an opened, migrated PDM database.
func New(db *storage.DB) *Store {
	return &Store{db: db}
}

// Ping reports database reachability.
func (s *Store) Ping(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

// DatabasePath reports the database file path.
func (s *Store) DatabasePath() string {
	return s.db.Path()
}

func timeNow() time.Time {
	return time.Now().UTC()
}

func formatTimestamp(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// EnsureBootstrapUser creates the fixed Phase 1 bootstrap identity if it does
// not exist and returns it. It is idempotent.
func (s *Store) EnsureBootstrapUser(ctx context.Context, username, email string) (model.User, error) {
	username = strings.TrimSpace(username)
	email = strings.TrimSpace(email)
	if username == "" || email == "" {
		return model.User{}, model.NewError("invalid_request", "bootstrap username and email are required")
	}

	user, err := s.GetUserByUsername(ctx, username)
	if err == nil {
		return user, nil
	}
	if model.Code(err) != "not_found" {
		return model.User{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.User{}, fmt.Errorf("begin bootstrap user transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	createdAt := formatTimestamp(timeNow())
	_, err = tx.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, is_instance_admin, role, created_at)
		 VALUES (?, ?, '', 1, ?, ?)`, username, email, string(model.RoleAdmin), createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			_ = tx.Rollback()
			existing, lookupErr := s.GetUserByUsername(ctx, username)
			if lookupErr == nil {
				return existing, nil
			}
			return model.User{}, fmt.Errorf("insert bootstrap user: %w", err)
		}
		return model.User{}, fmt.Errorf("insert bootstrap user: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.User{}, fmt.Errorf("commit bootstrap user: %w", err)
	}
	return s.GetUserByUsername(ctx, username)
}

// GetUserByUsername loads one user by username.
func (s *Store) GetUserByUsername(ctx context.Context, username string) (model.User, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+selectUserColumns()+` FROM users WHERE username = ?`, username,
	)
	user, err := scanUserRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.User{}, model.ErrNotFound
		}
		return model.User{}, fmt.Errorf("load user %q: %w", username, err)
	}
	return user, nil
}

const projectColumns = `id, slug, name, description, owner_id, visibility, config_repo_id, degraded_policy, storage_quota_bytes, max_repositories, archived_at, deleted_at, created_at, last_change_at`
const repositoryColumns = `id, project_id, slug, name, description, default_branch, visibility, visibility_follows_project, max_file_bytes, delete_merged_branch, is_config_repo, forked_from_repo_id, forked_from_label, forked_from_sha, forked_from_source_deleted_at, archived_at, deleted_at, created_at, last_change_at`

// CreateProjectParams carries the validated inputs for one project.
type CreateProjectParams struct {
	Slug               string
	Name               string
	Visibility         model.Visibility
	OwnerID            int64
	ActorID            int64
	StorageQuotaBytes  *int64
	MaxRepositories    *int64
	DefaultMaxProjects *int64
	Origin             audit.Origin
	IPAddress          string
}

// CreateProject inserts a project and its project.created audit event in one
// transaction. Role and project-limit checks run in the same transaction.
func (s *Store) CreateProject(ctx context.Context, params CreateProjectParams) (model.Project, error) {
	if err := model.ValidateSlug(params.Slug); err != nil {
		return model.Project{}, err
	}
	if err := model.ValidateName(params.Name); err != nil {
		return model.Project{}, err
	}
	if err := model.ValidateVisibility(params.Visibility); err != nil {
		return model.Project{}, err
	}
	if params.OwnerID <= 0 {
		return model.Project{}, model.NewError("invalid_request", "project owner is required")
	}
	if params.StorageQuotaBytes != nil && *params.StorageQuotaBytes < 0 {
		return model.Project{}, model.NewError("invalid_request", "storage_quota_bytes must be null or non-negative")
	}
	if params.MaxRepositories != nil && *params.MaxRepositories < 1 {
		return model.Project{}, model.NewError("invalid_request", "max_repositories must be 1 or more, or null for no limit")
	}
	actorID := params.ActorID
	if actorID <= 0 {
		actorID = params.OwnerID
	}
	name := strings.TrimSpace(params.Name)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Project{}, fmt.Errorf("begin project transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Load owner and enforce role/limit atomically with creation.
	var ownerRole string
	var ownerLimit sql.NullInt64
	var ownerLimitOwn int
	var ownerDisabled sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT role, project_limit, project_limit_own, disabled_at FROM users WHERE id = ?`, params.OwnerID,
	).Scan(&ownerRole, &ownerLimit, &ownerLimitOwn, &ownerDisabled); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Project{}, model.ErrUserNotFound
		}
		return model.Project{}, fmt.Errorf("load project owner: %w", err)
	}
	if ownerDisabled.Valid {
		return model.Project{}, model.ErrUserDisabled
	}
	actorRole := ownerRole
	if actorID != params.OwnerID {
		var actorRoleValue sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT role FROM users WHERE id = ?`, actorID).Scan(&actorRoleValue); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.Project{}, model.ErrUserNotFound
			}
			return model.Project{}, fmt.Errorf("load project actor: %w", err)
		}
		actorRole = actorRoleValue.String
		if model.Role(actorRole) != model.RoleAdmin {
			return model.Project{}, model.ErrForbidden
		}
	} else {
		switch model.Role(actorRole) {
		case model.RoleMember:
			return model.Project{}, model.ErrProjectCreateForbidden
		case model.RoleManager:
			var limit *int64
			if ownerLimitOwn != 0 {
				if ownerLimit.Valid {
					value := ownerLimit.Int64
					limit = &value
				}
			} else if params.DefaultMaxProjects != nil {
				value := *params.DefaultMaxProjects
				limit = &value
			}
			if limit != nil {
				var owned int64
				if err := tx.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM projects WHERE owner_id = ? AND deleted_at IS NULL`, params.OwnerID,
				).Scan(&owned); err != nil {
					return model.Project{}, fmt.Errorf("count owned projects: %w", err)
				}
				if owned >= *limit {
					return model.Project{}, model.NewErrorWithDetails(
						"project_limit_reached", "project creation limit reached",
						map[string]any{"limit": *limit, "owned": owned},
					)
				}
			}
		case model.RoleAdmin:
		default:
			return model.Project{}, model.NewError("invalid_request", "project owner role is invalid")
		}
	}

	exists, err := slugExists(ctx, tx, `SELECT 1 FROM projects WHERE slug = ?`, params.Slug)
	if err != nil {
		return model.Project{}, fmt.Errorf("check project slug: %w", err)
	}
	if exists {
		return model.Project{}, model.ErrProjectExists
	}

	now := timeNow()
	createdAt := formatTimestamp(now)
	var quotaArg any
	if params.StorageQuotaBytes != nil {
		quotaArg = *params.StorageQuotaBytes
	}
	var maxRepoArg any
	if params.MaxRepositories != nil {
		maxRepoArg = *params.MaxRepositories
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO projects (slug, name, owner_id, visibility, storage_quota_bytes, max_repositories, created_at, last_change_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		params.Slug, name, params.OwnerID, string(params.Visibility), quotaArg, maxRepoArg, createdAt, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.Project{}, model.ErrProjectExists
		}
		return model.Project{}, fmt.Errorf("insert project: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.Project{}, fmt.Errorf("resolve project id: %w", err)
	}

	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "project.created",
		ActorID:   audit.Ptr(actorID),
		ScopeType: audit.ScopeProject,
		ScopeID:   audit.Ptr(id),
		Origin:    params.Origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"slug":       params.Slug,
			"visibility": string(params.Visibility),
			"ownerId":    params.OwnerID,
		},
		CreatedAt: now,
	}); err != nil {
		return model.Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Project{}, fmt.Errorf("commit project: %w", err)
	}

	return model.Project{
		ID:                id,
		Slug:              params.Slug,
		Name:              name,
		OwnerID:           params.OwnerID,
		Visibility:        params.Visibility,
		StorageQuotaBytes: params.StorageQuotaBytes,
		MaxRepositories:   params.MaxRepositories,
		CreatedAt:         createdAt,
		LastChangeAt:      createdAt,
	}, nil
}

// GetProjectBySlug loads one project by slug.
func (s *Store) GetProjectBySlug(ctx context.Context, slug string) (model.Project, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+projectColumns+` FROM projects WHERE slug = ? AND deleted_at IS NULL`, slug,
	)
	project, err := scanProject(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Project{}, model.ErrNotFound
		}
		return model.Project{}, fmt.Errorf("load project %q: %w", slug, err)
	}
	return project, nil
}

// ListProjects returns all projects ordered deterministically by slug.
func (s *Store) ListProjects(ctx context.Context) ([]model.Project, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+projectColumns+` FROM projects WHERE deleted_at IS NULL ORDER BY slug ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer rows.Close()

	projects := make([]model.Project, 0)
	for rows.Next() {
		project, err := scanProject(rows)
		if err != nil {
			return nil, fmt.Errorf("scan project: %w", err)
		}
		projects = append(projects, project)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate projects: %w", err)
	}
	return projects, nil
}

// CreateRepositoryParams carries the validated inputs for one repository.
type CreateRepositoryParams struct {
	ProjectSlug              string
	Slug                     string
	Name                     string
	Description              string
	DefaultBranch            string
	Visibility               model.Visibility
	VisibilityFollowsProject bool
	MaxFileBytes             *int64
	DeleteMergedBranch       bool
	IsConfigRepo             bool
	ActorID                  int64
	Origin                   audit.Origin
	IPAddress                string
}

// CreateRepository inserts a repository row, runs beforeCommit (used to create
// the bare Git repository on disk) with the assigned repository id, and writes
// the repo.created audit event in one transaction. If beforeCommit fails, the
// database transaction is rolled back.
func (s *Store) CreateRepository(
	ctx context.Context,
	params CreateRepositoryParams,
	beforeCommit func(repoID int64) error,
) (model.Repository, error) {
	if err := model.ValidateSlug(params.ProjectSlug); err != nil {
		return model.Repository{}, err
	}
	if params.IsConfigRepo {
		if params.Slug != model.ConfigRepoSlug {
			return model.Repository{}, model.NewError("invalid_slug", "config repository slug must be .parametron")
		}
	} else if err := model.ValidateSlug(params.Slug); err != nil {
		return model.Repository{}, err
	}
	if err := model.ValidateVisibility(params.Visibility); err != nil {
		return model.Repository{}, err
	}
	if strings.TrimSpace(params.DefaultBranch) == "" {
		return model.Repository{}, model.NewError("invalid_request", "default branch is required")
	}
	if params.MaxFileBytes != nil && *params.MaxFileBytes < 1 {
		return model.Repository{}, model.NewError("invalid_request", "max_file_bytes must be 1 or more, or null for no limit")
	}
	if params.ActorID <= 0 {
		return model.Repository{}, model.NewError("invalid_request", "actor is required")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Repository{}, fmt.Errorf("begin repository transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var projectID int64
	var projectVisibility string
	var maxRepositories sql.NullInt64
	err = tx.QueryRowContext(ctx,
		`SELECT id, visibility, max_repositories FROM projects WHERE slug = ? AND deleted_at IS NULL`, params.ProjectSlug,
	).Scan(&projectID, &projectVisibility, &maxRepositories)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Repository{}, model.ErrNotFound
		}
		return model.Repository{}, fmt.Errorf("load project for repository: %w", err)
	}
	if err := model.ValidateVisibilityCeiling(model.Visibility(projectVisibility), params.Visibility); err != nil {
		return model.Repository{}, err
	}
	if !params.IsConfigRepo && maxRepositories.Valid {
		var count int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM repositories
			 WHERE project_id = ? AND is_config_repo = 0 AND deleted_at IS NULL`, projectID,
		).Scan(&count); err != nil {
			return model.Repository{}, fmt.Errorf("count project repositories: %w", err)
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
		return model.Repository{}, fmt.Errorf("check repository slug: %w", err)
	}
	if exists {
		return model.Repository{}, model.ErrRepositoryExists
	}

	now := timeNow()
	createdAt := formatTimestamp(now)
	isConfigRepo := 0
	if params.IsConfigRepo {
		isConfigRepo = 1
	}
	repoName := strings.TrimSpace(params.Name)
	if repoName == "" {
		repoName = params.Slug
	}
	repoDescription := strings.TrimSpace(params.Description)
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
		`INSERT INTO repositories (project_id, slug, name, description, default_branch, visibility, visibility_follows_project, max_file_bytes, delete_merged_branch, is_config_repo, size_measure_mark, created_at, last_change_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
		projectID, params.Slug, repoName, repoDescription, params.DefaultBranch, string(params.Visibility), followsProject, maxFileArg, deleteMerged, isConfigRepo, createdAt, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.Repository{}, model.ErrRepositoryExists
		}
		return model.Repository{}, fmt.Errorf("insert repository: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.Repository{}, fmt.Errorf("resolve repository id: %w", err)
	}
	if params.IsConfigRepo {
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET config_repo_id = ?, last_change_at = ? WHERE id = ?`, id, formatTimestamp(now), projectID); err != nil {
			return model.Repository{}, fmt.Errorf("link project config repository: %w", err)
		}
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE projects SET last_change_at = ? WHERE id = ?`, formatTimestamp(now), projectID); err != nil {
			return model.Repository{}, fmt.Errorf("update project last change: %w", err)
		}
	}

	if beforeCommit != nil {
		if err := beforeCommit(id); err != nil {
			return model.Repository{}, err
		}
	}

	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "repo.created",
		ActorID:   audit.Ptr(params.ActorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(id),
		Origin:    params.Origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"slug":          params.Slug,
			"projectId":     projectID,
			"projectSlug":   params.ProjectSlug,
			"visibility":    string(params.Visibility),
			"defaultBranch": params.DefaultBranch,
			"isConfigRepo":  params.IsConfigRepo,
		},
		CreatedAt: now,
	}); err != nil {
		return model.Repository{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Repository{}, fmt.Errorf("commit repository: %w", err)
	}

	return model.Repository{
		ID:                       id,
		ProjectID:                projectID,
		Slug:                     params.Slug,
		Name:                     repoName,
		Description:              repoDescription,
		DefaultBranch:            params.DefaultBranch,
		Visibility:               params.Visibility,
		VisibilityFollowsProject: params.VisibilityFollowsProject,
		MaxFileBytes:             cloneInt64PtrValue(params.MaxFileBytes),
		DeleteMergedBranch:       params.DeleteMergedBranch,
		IsConfigRepo:             params.IsConfigRepo,
		CreatedAt:                createdAt,
		LastChangeAt:             createdAt,
	}, nil
}

// GetRepositoryBySlug loads one repository by project slug and repository slug.
func (s *Store) GetRepositoryBySlug(ctx context.Context, projectSlug, repoSlug string) (model.Repository, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT r.id, r.project_id, r.slug, r.name, r.description, r.default_branch, r.visibility,
		        r.visibility_follows_project, r.max_file_bytes, r.delete_merged_branch, r.is_config_repo,
		        r.forked_from_repo_id, r.forked_from_label, r.forked_from_sha, r.forked_from_source_deleted_at,
		        r.archived_at, r.deleted_at, r.created_at, r.last_change_at
		 FROM repositories r
		 JOIN projects p ON p.id = r.project_id
		 WHERE p.slug = ? AND r.slug = ? AND p.deleted_at IS NULL AND r.deleted_at IS NULL`, projectSlug, repoSlug,
	)
	repository, err := scanRepository(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Repository{}, model.ErrNotFound
		}
		return model.Repository{}, fmt.Errorf("load repository %q/%q: %w", projectSlug, repoSlug, err)
	}
	return repository, nil
}

// ListRepositories returns a project's repositories ordered deterministically
// by slug.
func (s *Store) ListRepositories(ctx context.Context, projectSlug string) ([]model.Repository, error) {
	if _, err := s.GetProjectBySlug(ctx, projectSlug); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT r.id, r.project_id, r.slug, r.name, r.description, r.default_branch, r.visibility,
		        r.visibility_follows_project, r.max_file_bytes, r.delete_merged_branch, r.is_config_repo,
		        r.forked_from_repo_id, r.forked_from_label, r.forked_from_sha, r.forked_from_source_deleted_at,
		        r.archived_at, r.deleted_at, r.created_at, r.last_change_at
		 FROM repositories r
		 JOIN projects p ON p.id = r.project_id
		 WHERE p.slug = ? AND p.deleted_at IS NULL AND r.deleted_at IS NULL
		 ORDER BY r.slug ASC`, projectSlug,
	)
	if err != nil {
		return nil, fmt.Errorf("list repositories: %w", err)
	}
	defer rows.Close()

	repositories := make([]model.Repository, 0)
	for rows.Next() {
		repository, err := scanRepository(rows)
		if err != nil {
			return nil, fmt.Errorf("scan repository: %w", err)
		}
		repositories = append(repositories, repository)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate repositories: %w", err)
	}
	return repositories, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanProject(row scanner) (model.Project, error) {
	var project model.Project
	var visibility string
	var configRepoID sql.NullInt64
	var degradedPolicy int
	var storageQuota sql.NullInt64
	var maxRepositories sql.NullInt64
	var archivedAt, deletedAt, lastChangeAt sql.NullString
	if err := row.Scan(
		&project.ID, &project.Slug, &project.Name, &project.Description, &project.OwnerID, &visibility,
		&configRepoID, &degradedPolicy, &storageQuota, &maxRepositories, &archivedAt, &deletedAt, &project.CreatedAt, &lastChangeAt,
	); err != nil {
		return model.Project{}, err
	}
	project.Visibility = model.Visibility(visibility)
	if configRepoID.Valid {
		project.ConfigRepoID = configRepoID.Int64
	}
	project.DegradedPolicy = degradedPolicy != 0
	if storageQuota.Valid {
		value := storageQuota.Int64
		project.StorageQuotaBytes = &value
	}
	if maxRepositories.Valid {
		value := maxRepositories.Int64
		project.MaxRepositories = &value
	}
	if archivedAt.Valid {
		value := archivedAt.String
		project.ArchivedAt = &value
	}
	if deletedAt.Valid {
		value := deletedAt.String
		project.DeletedAt = &value
	}
	if lastChangeAt.Valid && strings.TrimSpace(lastChangeAt.String) != "" {
		project.LastChangeAt = lastChangeAt.String
	}
	return project, nil
}

func cloneInt64PtrValue(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func scanRepository(row scanner) (model.Repository, error) {
	var repository model.Repository
	var visibility string
	var followsProject, deleteMerged, isConfigRepo int
	var maxFileBytes sql.NullInt64
	var forkedFromRepoID sql.NullInt64
	var forkedFromLabel, forkedFromSHA, forkedSourceDeletedAt sql.NullString
	var archivedAt, deletedAt, lastChangeAt sql.NullString
	if err := row.Scan(
		&repository.ID,
		&repository.ProjectID,
		&repository.Slug,
		&repository.Name,
		&repository.Description,
		&repository.DefaultBranch,
		&visibility,
		&followsProject,
		&maxFileBytes,
		&deleteMerged,
		&isConfigRepo,
		&forkedFromRepoID,
		&forkedFromLabel,
		&forkedFromSHA,
		&forkedSourceDeletedAt,
		&archivedAt,
		&deletedAt,
		&repository.CreatedAt,
		&lastChangeAt,
	); err != nil {
		return model.Repository{}, err
	}
	repository.Visibility = model.Visibility(visibility)
	repository.VisibilityFollowsProject = followsProject != 0
	if maxFileBytes.Valid {
		value := maxFileBytes.Int64
		repository.MaxFileBytes = &value
	}
	repository.DeleteMergedBranch = deleteMerged != 0
	repository.IsConfigRepo = isConfigRepo != 0
	if forkedFromRepoID.Valid {
		value := forkedFromRepoID.Int64
		repository.ForkedFromRepoID = &value
	}
	if forkedFromLabel.Valid {
		repository.ForkedFromLabel = forkedFromLabel.String
	}
	if forkedFromSHA.Valid {
		repository.ForkedFromSHA = forkedFromSHA.String
	}
	if forkedSourceDeletedAt.Valid {
		value := forkedSourceDeletedAt.String
		repository.ForkedFromSourceDeletedAt = &value
	}
	if archivedAt.Valid {
		value := archivedAt.String
		repository.ArchivedAt = &value
	}
	if deletedAt.Valid {
		value := deletedAt.String
		repository.DeletedAt = &value
	}
	if lastChangeAt.Valid && strings.TrimSpace(lastChangeAt.String) != "" {
		repository.LastChangeAt = lastChangeAt.String
	}
	return repository, nil
}

func slugExists(ctx context.Context, tx *sql.Tx, query string, args ...any) (bool, error) {
	var found int
	err := tx.QueryRowContext(ctx, query, args...).Scan(&found)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func repositorySlugExists(ctx context.Context, tx *sql.Tx, projectID int64, slug string) (bool, error) {
	return slugExists(ctx, tx, `SELECT 1 FROM repositories WHERE project_id = ? AND slug = ?`, projectID, slug)
}

func isUniqueConstraint(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(err.Error(), "UNIQUE constraint failed")
}
