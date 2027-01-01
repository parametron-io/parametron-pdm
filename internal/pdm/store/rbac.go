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
)

// CreateUser inserts a non-login user record with the default member/admin
// role mapping used by legacy fixtures; new API users use CreateUserAccount or
// CreateUserWithRole.
func (s *Store) CreateUser(ctx context.Context, username, email string, isInstanceAdmin bool) (model.User, error) {
	role := model.RoleMember
	if isInstanceAdmin {
		role = model.RoleAdmin
	}
	return s.CreateUserWithRole(ctx, username, email, role)
}

// CreateUserWithRole inserts a non-login user record with an explicit role.
func (s *Store) CreateUserWithRole(ctx context.Context, username, email string, role model.Role) (model.User, error) {
	username = strings.TrimSpace(username)
	email = strings.TrimSpace(email)
	if username == "" || email == "" {
		return model.User{}, model.NewError("invalid_request", "username and email are required")
	}
	if err := model.ValidateRole(role); err != nil {
		return model.User{}, err
	}
	isInstanceAdmin := role == model.RoleAdmin
	admin := 0
	if isInstanceAdmin {
		admin = 1
	}
	createdAt := formatTimestamp(timeNow())
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, is_instance_admin, role, created_at)
		 VALUES (?, ?, '', ?, ?, ?)`, username, email, admin, string(role), createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.User{}, model.NewError("user_exists", "username or email already exists")
		}
		return model.User{}, fmt.Errorf("insert user: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.User{}, fmt.Errorf("resolve user id: %w", err)
	}
	return model.User{
		ID: id, Username: username, Email: email, IsInstanceAdmin: isInstanceAdmin, Role: role, CreatedAt: createdAt,
	}, nil
}

// GetUserByID loads one user by database id.
func (s *Store) GetUserByID(ctx context.Context, id int64) (model.User, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+selectUserColumns()+` FROM users WHERE id = ?`, id,
	)
	user, err := scanUserRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.User{}, model.ErrUserNotFound
		}
		return model.User{}, fmt.Errorf("load user %d: %w", id, err)
	}
	return user, nil
}

// GetProjectByID loads one project by database id.
func (s *Store) GetProjectByID(ctx context.Context, id int64) (model.Project, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+projectColumns+` FROM projects WHERE id = ? AND deleted_at IS NULL`, id,
	)
	project, err := scanProject(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Project{}, model.ErrNotFound
		}
		return model.Project{}, fmt.Errorf("load project %d: %w", id, err)
	}
	return project, nil
}

// TeamMembership is one project/team/user membership row.
type TeamMembership struct {
	ProjectID int64
	TeamSlug  string
	UserID    int64
}

// ListProjectMemberships returns all concrete team memberships for a project
// ordered deterministically by team slug then user id.
func (s *Store) ListProjectMemberships(ctx context.Context, projectID int64) ([]TeamMembership, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT project_id, team_slug, user_id FROM project_team_members
		 WHERE project_id = ? ORDER BY team_slug ASC, user_id ASC`, projectID,
	)
	if err != nil {
		return nil, fmt.Errorf("list project memberships: %w", err)
	}
	defer rows.Close()
	memberships := make([]TeamMembership, 0)
	for rows.Next() {
		var membership TeamMembership
		if err := rows.Scan(&membership.ProjectID, &membership.TeamSlug, &membership.UserID); err != nil {
			return nil, fmt.Errorf("scan project membership: %w", err)
		}
		memberships = append(memberships, membership)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate project memberships: %w", err)
	}
	return memberships, nil
}

// ListUserTeamSlugs returns the team slugs a user belongs to in a project,
// ordered deterministically.
func (s *Store) ListUserTeamSlugs(ctx context.Context, projectID, userID int64) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT team_slug FROM project_team_members
		 WHERE project_id = ? AND user_id = ? ORDER BY team_slug ASC`, projectID, userID,
	)
	if err != nil {
		return nil, fmt.Errorf("list user team slugs: %w", err)
	}
	defer rows.Close()
	slugs := make([]string, 0)
	for rows.Next() {
		var slug string
		if err := rows.Scan(&slug); err != nil {
			return nil, fmt.Errorf("scan user team slug: %w", err)
		}
		slugs = append(slugs, slug)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate user team slugs: %w", err)
	}
	return slugs, nil
}

// ListTeamMembers returns concrete users assigned to one project team ordered
// deterministically by user id.
func (s *Store) ListTeamMembers(ctx context.Context, projectID int64, teamSlug string) ([]model.ProjectTeamMember, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT m.id, m.project_id, m.team_slug, m.user_id, u.username, u.email, m.assigned_by, m.created_at
		 FROM project_team_members m
		 JOIN users u ON u.id = m.user_id
		 WHERE m.project_id = ? AND m.team_slug = ?
		 ORDER BY m.user_id ASC`, projectID, teamSlug,
	)
	if err != nil {
		return nil, fmt.Errorf("list team members: %w", err)
	}
	defer rows.Close()
	members := make([]model.ProjectTeamMember, 0)
	for rows.Next() {
		var member model.ProjectTeamMember
		var assignedBy sql.NullInt64
		if err := rows.Scan(
			&member.ID, &member.ProjectID, &member.TeamSlug, &member.UserID,
			&member.Username, &member.Email, &assignedBy, &member.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan team member: %w", err)
		}
		if assignedBy.Valid {
			value := assignedBy.Int64
			member.AssignedBy = &value
		}
		members = append(members, member)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate team members: %w", err)
	}
	return members, nil
}

// ReplaceTeamMembersParams carries the inputs for bulk team assignment.
type ReplaceTeamMembersParams struct {
	ProjectID  int64
	TeamSlug   string
	UserIDs    []int64
	AssignedBy int64
	Origin     audit.Origin
	IPAddress  string
	Now        time.Time
}

// ReplaceTeamMembers replaces the full concrete membership of one project team
// in one transaction, validates that referenced users exist, and records a
// project.team_members_updated audit event with deterministic added/removed sets.
func (s *Store) ReplaceTeamMembers(ctx context.Context, params ReplaceTeamMembersParams) ([]int64, []int64, error) {
	if params.ProjectID <= 0 || strings.TrimSpace(params.TeamSlug) == "" {
		return nil, nil, model.NewError("invalid_request", "project id and team slug are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	desiredSet := map[int64]struct{}{}
	for _, id := range params.UserIDs {
		if id <= 0 {
			return nil, nil, model.NewError("invalid_request", "user_ids must be positive integers")
		}
		desiredSet[id] = struct{}{}
	}
	desired := make([]int64, 0, len(desiredSet))
	for id := range desiredSet {
		desired = append(desired, id)
	}
	sort.Slice(desired, func(i, j int) bool { return desired[i] < desired[j] })

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin team members transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var projectFound int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, params.ProjectID).Scan(&projectFound); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, model.ErrNotFound
		}
		return nil, nil, fmt.Errorf("check project for team members: %w", err)
	}
	for _, userID := range desired {
		var found int
		if err := tx.QueryRowContext(ctx, `SELECT 1 FROM users WHERE id = ?`, userID).Scan(&found); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil, nil, model.NewErrorWithDetails("user_not_found", "user not found", map[string]any{"userId": userID})
			}
			return nil, nil, fmt.Errorf("check team member user: %w", err)
		}
	}

	existingSet := map[int64]struct{}{}
	rows, err := tx.QueryContext(ctx,
		`SELECT user_id FROM project_team_members WHERE project_id = ? AND team_slug = ? ORDER BY user_id ASC`,
		params.ProjectID, params.TeamSlug,
	)
	if err != nil {
		return nil, nil, fmt.Errorf("load existing team members: %w", err)
	}
	for rows.Next() {
		var userID int64
		if err := rows.Scan(&userID); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("scan existing team member: %w", err)
		}
		existingSet[userID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, nil, fmt.Errorf("iterate existing team members: %w", err)
	}
	rows.Close()

	added := make([]int64, 0)
	removed := make([]int64, 0)
	for _, id := range desired {
		if _, exists := existingSet[id]; !exists {
			added = append(added, id)
		}
	}
	for id := range existingSet {
		if _, exists := desiredSet[id]; !exists {
			removed = append(removed, id)
		}
	}
	sort.Slice(added, func(i, j int) bool { return added[i] < added[j] })
	sort.Slice(removed, func(i, j int) bool { return removed[i] < removed[j] })

	if _, err := tx.ExecContext(ctx,
		`DELETE FROM project_team_members WHERE project_id = ? AND team_slug = ?`,
		params.ProjectID, params.TeamSlug,
	); err != nil {
		return nil, nil, fmt.Errorf("clear team members: %w", err)
	}
	createdAt := formatTimestamp(now)
	var assignedBy any
	if params.AssignedBy > 0 {
		assignedBy = params.AssignedBy
	}
	for _, userID := range desired {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO project_team_members (project_id, team_slug, user_id, assigned_by, created_at)
			 VALUES (?, ?, ?, ?, ?)`,
			params.ProjectID, params.TeamSlug, userID, assignedBy, createdAt,
		); err != nil {
			return nil, nil, fmt.Errorf("insert team member: %w", err)
		}
	}

	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "project.team_members_updated",
		ActorID:   optionalActorID(params.AssignedBy),
		ScopeType: audit.ScopeProject,
		ScopeID:   audit.Ptr(params.ProjectID),
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"teamSlug": params.TeamSlug,
			"userIds":  desired,
			"added":    added,
			"removed":  removed,
		},
		CreatedAt: now,
	}); err != nil {
		return nil, nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit team members: %w", err)
	}
	return added, removed, nil
}

// SetRepoMetadataValueParams carries one repository metadata field value write.
type SetRepoMetadataValueParams struct {
	RepoID    int64
	FieldKey  string
	ValueJSON string
	UpdatedBy int64
	Origin    audit.Origin
	IPAddress string
	Now       time.Time
}

// SetRepoMetadataValue upserts one repository metadata value and records a
// repo.metadata_changed audit event in the same transaction.
func (s *Store) SetRepoMetadataValue(ctx context.Context, params SetRepoMetadataValueParams) error {
	if params.RepoID <= 0 || strings.TrimSpace(params.FieldKey) == "" {
		return model.NewError("invalid_request", "repository id and field key are required")
	}
	if !json.Valid([]byte(params.ValueJSON)) {
		return model.NewError("invalid_request", "metadata value must be valid JSON")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin repo metadata transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var found int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM repositories WHERE id = ?`, params.RepoID).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		return fmt.Errorf("check repository for metadata: %w", err)
	}
	updatedAt := formatTimestamp(now)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO repo_metadata_values (repo_id, field_key, value_json, updated_by, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(repo_id, field_key) DO UPDATE SET
		   value_json = excluded.value_json,
		   updated_by = excluded.updated_by,
		   updated_at = excluded.updated_at`,
		params.RepoID, params.FieldKey, params.ValueJSON, nullableInt64Param(params.UpdatedBy), updatedAt,
	); err != nil {
		return fmt.Errorf("upsert repo metadata value: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "repo.metadata_changed",
		ActorID:   optionalActorID(params.UpdatedBy),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(params.RepoID),
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"fieldKey": params.FieldKey,
			"value":    json.RawMessage(params.ValueJSON),
		},
		CreatedAt: now,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit repo metadata value: %w", err)
	}
	return nil
}

// DeleteRepoMetadataValueParams carries one repository metadata field reset.
type DeleteRepoMetadataValueParams struct {
	RepoID    int64
	FieldKey  string
	UpdatedBy int64
	Origin    audit.Origin
	IPAddress string
	Now       time.Time
}

// DeleteRepoMetadataValue removes one stored repository metadata override and
// records a repo.metadata_changed audit event with a null value.
func (s *Store) DeleteRepoMetadataValue(ctx context.Context, params DeleteRepoMetadataValueParams) error {
	if params.RepoID <= 0 || strings.TrimSpace(params.FieldKey) == "" {
		return model.NewError("invalid_request", "repository id and field key are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin repo metadata delete transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM repo_metadata_values WHERE repo_id = ? AND field_key = ?`,
		params.RepoID, params.FieldKey,
	); err != nil {
		return fmt.Errorf("delete repo metadata value: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "repo.metadata_changed",
		ActorID:   optionalActorID(params.UpdatedBy),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(params.RepoID),
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"fieldKey": params.FieldKey,
			"value":    nil,
			"removed":  true,
		},
		CreatedAt: now,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit repo metadata delete: %w", err)
	}
	return nil
}

// GetRepoMetadataValues returns all stored metadata values for a repository
// keyed by field key.
func (s *Store) GetRepoMetadataValues(ctx context.Context, repoID int64) (map[string]json.RawMessage, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT field_key, value_json FROM repo_metadata_values WHERE repo_id = ? ORDER BY field_key ASC`, repoID,
	)
	if err != nil {
		return nil, fmt.Errorf("list repo metadata values: %w", err)
	}
	defer rows.Close()
	values := map[string]json.RawMessage{}
	for rows.Next() {
		var key, value string
		if err := rows.Scan(&key, &value); err != nil {
			return nil, fmt.Errorf("scan repo metadata value: %w", err)
		}
		values[key] = json.RawMessage(value)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate repo metadata values: %w", err)
	}
	return values, nil
}

// GetRepoMetadataValue returns one stored metadata value, if present.
func (s *Store) GetRepoMetadataValue(ctx context.Context, repoID int64, fieldKey string) (json.RawMessage, bool, error) {
	var value string
	err := s.db.QueryRowContext(ctx,
		`SELECT value_json FROM repo_metadata_values WHERE repo_id = ? AND field_key = ?`, repoID, fieldKey,
	).Scan(&value)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("load repo metadata value: %w", err)
	}
	return json.RawMessage(value), true, nil
}

func nullableInt64Param(value int64) any {
	if value <= 0 {
		return nil
	}
	return value
}
