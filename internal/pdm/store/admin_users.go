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
)

const adminUserSummarySelect = `SELECT u.id, u.username, u.email, u.role, u.project_limit, u.project_limit_own,
	u.created_at, u.last_sign_in_at, u.disabled_at, u.must_change_password,
	CASE WHEN u.password_hash = '' AND lower(u.username) = 'admin' THEN 1 ELSE 0 END,
	(SELECT COUNT(*) FROM projects p WHERE p.owner_id = u.id AND p.deleted_at IS NULL),
	(SELECT COUNT(DISTINCT p.id) FROM projects p
	 WHERE p.deleted_at IS NULL AND (p.owner_id = u.id OR EXISTS (
	   SELECT 1 FROM project_team_members m WHERE m.project_id = p.id AND m.user_id = u.id))),
	(SELECT COUNT(*) FROM user_sessions s WHERE s.user_id = u.id AND s.revoked_at IS NULL AND s.expires_at > ?)
	FROM users u`

func scanAdminUserSummary(row scanner) (model.AdminUserSummary, error) {
	var summary model.AdminUserSummary
	var role string
	var projectLimit sql.NullInt64
	var projectLimitOwn, mustChange, serverAccount int
	var lastSignIn, disabledAt sql.NullString
	if err := row.Scan(
		&summary.ID, &summary.Username, &summary.Email, &role, &projectLimit, &projectLimitOwn,
		&summary.CreatedAt, &lastSignIn, &disabledAt, &mustChange,
		&serverAccount, &summary.ProjectsOwned, &summary.ProjectsCount, &summary.Sessions,
	); err != nil {
		return model.AdminUserSummary{}, err
	}
	summary.Role = model.Role(role)
	if projectLimit.Valid {
		value := projectLimit.Int64
		summary.ProjectLimitRaw = &value
	}
	summary.ProjectLimitOwn = projectLimitOwn != 0
	if lastSignIn.Valid && strings.TrimSpace(lastSignIn.String) != "" {
		value := lastSignIn.String
		summary.LastSignInAt = &value
	}
	summary.Disabled = disabledAt.Valid
	summary.MustChangePassword = mustChange != 0
	summary.ServerAccount = serverAccount != 0
	return summary, nil
}

// SetAdminUserPasswordParams carries an admin temporary password reset.
type SetAdminUserPasswordParams struct {
	UserID       int64
	PasswordHash string
	ActorID      int64
	Origin       audit.Origin
	IPAddress    string
	Now          time.Time
}

// ChangeOwnPasswordParams carries a self-service password change.
type ChangeOwnPasswordParams struct {
	UserID           int64
	PasswordHash     string
	CurrentTokenHash string
	Origin           audit.Origin
	IPAddress        string
	Now              time.Time
}

// RevokeUserSessionsParams carries an admin sign-out of another user.
type RevokeUserSessionsParams struct {
	UserID    int64
	ActorID   int64
	Origin    audit.Origin
	IPAddress string
	Now       time.Time
}

// ListAdminUsers returns bounded admin user summaries sorted by username.
func (s *Store) ListAdminUsers(ctx context.Context, limit, offset int, now time.Time) ([]model.AdminUserSummary, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	if now.IsZero() {
		now = timeNow()
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count users: %w", err)
	}
	rows, err := s.db.QueryContext(ctx,
		adminUserSummarySelect+` ORDER BY u.username ASC, u.id ASC LIMIT ? OFFSET ?`,
		formatTimestamp(now), limit, offset,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list admin users: %w", err)
	}
	defer rows.Close()
	users := make([]model.AdminUserSummary, 0)
	for rows.Next() {
		summary, err := scanAdminUserSummary(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan admin user: %w", err)
		}
		users = append(users, summary)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate admin users: %w", err)
	}
	return users, total, nil
}

// GetAdminUserSummary returns one admin user summary by id.
func (s *Store) GetAdminUserSummary(ctx context.Context, userID int64, now time.Time) (model.AdminUserSummary, error) {
	if userID <= 0 {
		return model.AdminUserSummary{}, model.ErrUserNotFound
	}
	if now.IsZero() {
		now = timeNow()
	}
	summary, err := scanAdminUserSummary(s.db.QueryRowContext(ctx,
		adminUserSummarySelect+` WHERE u.id = ?`, formatTimestamp(now), userID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.AdminUserSummary{}, model.ErrUserNotFound
		}
		return model.AdminUserSummary{}, fmt.Errorf("load admin user summary: %w", err)
	}
	return summary, nil
}

// ListAdminUserProjects returns projects owned by or joined by the user via a
// team, with the slugs of the user's teams per project.
func (s *Store) ListAdminUserProjects(ctx context.Context, userID int64) ([]model.AdminUserProject, error) {
	if userID <= 0 {
		return nil, model.ErrUserNotFound
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT p.id, p.slug, p.name,
			CASE WHEN p.owner_id = ? THEN 1 ELSE 0 END,
			CASE WHEN p.archived_at IS NOT NULL THEN 1 ELSE 0 END
		 FROM projects p
		 WHERE p.deleted_at IS NULL AND (p.owner_id = ? OR EXISTS (
		   SELECT 1 FROM project_team_members m WHERE m.project_id = p.id AND m.user_id = ?))
		 ORDER BY p.slug ASC, p.id ASC`, userID, userID, userID)
	if err != nil {
		return nil, fmt.Errorf("list admin user projects: %w", err)
	}
	defer rows.Close()
	projects := make([]model.AdminUserProject, 0)
	for rows.Next() {
		var project model.AdminUserProject
		var owner, archived int
		if err := rows.Scan(&project.ID, &project.Slug, &project.Name, &owner, &archived); err != nil {
			return nil, fmt.Errorf("scan admin user project: %w", err)
		}
		project.Owner = owner != 0
		project.Archived = archived != 0
		project.Teams = []model.AdminUserTeam{}
		projects = append(projects, project)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate admin user projects: %w", err)
	}
	for i := range projects {
		teamRows, err := s.db.QueryContext(ctx,
			`SELECT DISTINCT team_slug FROM project_team_members
			 WHERE project_id = ? AND user_id = ? ORDER BY team_slug ASC`,
			projects[i].ID, userID)
		if err != nil {
			return nil, fmt.Errorf("list admin user project teams: %w", err)
		}
		for teamRows.Next() {
			var slug string
			if err := teamRows.Scan(&slug); err != nil {
				teamRows.Close()
				return nil, fmt.Errorf("scan admin user project team: %w", err)
			}
			projects[i].Teams = append(projects[i].Teams, model.AdminUserTeam{Slug: slug, Name: slug})
		}
		if err := teamRows.Err(); err != nil {
			teamRows.Close()
			return nil, fmt.Errorf("iterate admin user project teams: %w", err)
		}
		teamRows.Close()
	}
	return projects, nil
}

// ListAdminUserCheckedOut returns one entry per repository where the user has
// active locks, using the earliest lock creation time as since.
func (s *Store) ListAdminUserCheckedOut(ctx context.Context, userID int64, now time.Time) ([]model.AdminUserCheckedOut, error) {
	if userID <= 0 {
		return nil, model.ErrUserNotFound
	}
	if now.IsZero() {
		now = timeNow()
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT p.slug, r.slug, MIN(l.created_at)
		 FROM file_locks l
		 JOIN repositories r ON r.id = l.repo_id
		 JOIN projects p ON p.id = r.project_id
		 WHERE l.owner_id = ? AND r.deleted_at IS NULL AND p.deleted_at IS NULL
		   AND (l.expires_at IS NULL OR l.expires_at = '' OR l.expires_at > ?)
		 GROUP BY r.id, p.slug, r.slug
		 ORDER BY p.slug ASC, r.slug ASC`, userID, formatTimestamp(now))
	if err != nil {
		return nil, fmt.Errorf("list admin user checked-out repositories: %w", err)
	}
	defer rows.Close()
	checkedOut := make([]model.AdminUserCheckedOut, 0)
	for rows.Next() {
		var entry model.AdminUserCheckedOut
		if err := rows.Scan(&entry.Project, &entry.Repository, &entry.Since); err != nil {
			return nil, fmt.Errorf("scan admin user checked-out repository: %w", err)
		}
		checkedOut = append(checkedOut, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate admin user checked-out repositories: %w", err)
	}
	return checkedOut, nil
}

// SetAdminUserPassword sets a temporary password for a target user, forces a
// password change at next sign-in, revokes all sessions and API tokens, and
// records a secret-free auth.user_password_reset audit event.
func (s *Store) SetAdminUserPassword(ctx context.Context, params SetAdminUserPasswordParams) error {
	if params.UserID <= 0 || params.ActorID <= 0 || strings.TrimSpace(params.PasswordHash) == "" {
		return model.NewError("invalid_request", "user id, actor id, and password hash are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin admin password reset: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var username, passwordHash string
	var disabledAt sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT username, password_hash, disabled_at FROM users WHERE id = ?`, params.UserID,
	).Scan(&username, &passwordHash, &disabledAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrUserNotFound
		}
		return fmt.Errorf("load user for password reset: %w", err)
	}
	if isServerAccountColumn(username, passwordHash) {
		return model.ErrServerAccount
	}
	if disabledAt.Valid {
		return model.ErrUserDisabled
	}
	if params.UserID == params.ActorID {
		return model.NewErrorWithDetails("self_lockout", "cannot reset own password", map[string]any{"userId": params.UserID})
	}
	timestamp := formatTimestamp(now)
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET password_hash = ?, must_change_password = 1 WHERE id = ?`,
		params.PasswordHash, params.UserID); err != nil {
		return fmt.Errorf("update admin reset password: %w", err)
	}
	sessionResult, err := tx.ExecContext(ctx,
		`UPDATE user_sessions SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, timestamp, params.UserID)
	if err != nil {
		return fmt.Errorf("revoke reset user sessions: %w", err)
	}
	sessionsRevoked, _ := sessionResult.RowsAffected()
	tokenResult, err := tx.ExecContext(ctx,
		`UPDATE user_api_tokens SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, timestamp, params.UserID)
	if err != nil {
		return fmt.Errorf("revoke reset user tokens: %w", err)
	}
	tokensRevoked, _ := tokenResult.RowsAffected()
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "auth.user_password_reset", ActorID: optionalActorID(params.ActorID), ScopeType: audit.ScopeSystem,
		Origin: normalizeOrigin(params.Origin), IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"userId": params.UserID, "username": username,
			"revokedSessions": sessionsRevoked, "revokedApiTokens": tokensRevoked,
		},
		CreatedAt: now,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit admin password reset: %w", err)
	}
	return nil
}

func isServerAccountColumn(username, passwordHash string) bool {
	return strings.EqualFold(strings.TrimSpace(username), "admin") && passwordHash == ""
}

// ChangeOwnPassword updates the actor password, clears must_change_password,
// revokes all sessions/tokens except the current bearer token, and records a
// secret-free auth.password_changed audit event.
func (s *Store) ChangeOwnPassword(ctx context.Context, params ChangeOwnPasswordParams) (int64, int64, error) {
	if params.UserID <= 0 || strings.TrimSpace(params.PasswordHash) == "" {
		return 0, 0, model.NewError("invalid_request", "user id and password hash are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin password change: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var username, passwordHash string
	if err := tx.QueryRowContext(ctx,
		`SELECT username, password_hash FROM users WHERE id = ?`, params.UserID,
	).Scan(&username, &passwordHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, model.ErrUserNotFound
		}
		return 0, 0, fmt.Errorf("load user for password change: %w", err)
	}
	if isServerAccountColumn(username, passwordHash) {
		return 0, 0, model.ErrServerAccount
	}
	timestamp := formatTimestamp(now)
	if _, err := tx.ExecContext(ctx,
		`UPDATE users SET password_hash = ?, must_change_password = 0 WHERE id = ?`,
		params.PasswordHash, params.UserID); err != nil {
		return 0, 0, fmt.Errorf("update own password: %w", err)
	}
	sessionResult, err := tx.ExecContext(ctx,
		`UPDATE user_sessions SET revoked_at = ?
		 WHERE user_id = ? AND revoked_at IS NULL AND token_hash <> ?`,
		timestamp, params.UserID, params.CurrentTokenHash)
	if err != nil {
		return 0, 0, fmt.Errorf("revoke other sessions: %w", err)
	}
	sessionsRevoked, _ := sessionResult.RowsAffected()
	tokensRevoked := int64(0)
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "auth.password_changed", ActorID: optionalActorID(params.UserID), ScopeType: audit.ScopeSystem,
		Origin: normalizeOrigin(params.Origin), IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"userId": params.UserID, "username": username,
			"revokedSessions": sessionsRevoked, "revokedApiTokens": tokensRevoked,
		},
		CreatedAt: now,
	}); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit password change: %w", err)
	}
	return sessionsRevoked, tokensRevoked, nil
}

// RevokeUserSessionsAndTokens revokes every active session and API token of a
// target user and records a secret-free auth.user_signed_out audit event.
func (s *Store) RevokeUserSessionsAndTokens(ctx context.Context, params RevokeUserSessionsParams) (int64, int64, error) {
	if params.UserID <= 0 || params.ActorID <= 0 {
		return 0, 0, model.NewError("invalid_request", "user id and actor id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("begin user sign-out: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var username, passwordHash string
	if err := tx.QueryRowContext(ctx,
		`SELECT username, password_hash FROM users WHERE id = ?`, params.UserID,
	).Scan(&username, &passwordHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, 0, model.ErrUserNotFound
		}
		return 0, 0, fmt.Errorf("load user for sign-out: %w", err)
	}
	if isServerAccountColumn(username, passwordHash) {
		return 0, 0, model.ErrServerAccount
	}
	if params.UserID == params.ActorID {
		return 0, 0, model.NewErrorWithDetails("self_lockout", "cannot sign out own account", map[string]any{"userId": params.UserID})
	}
	timestamp := formatTimestamp(now)
	sessionResult, err := tx.ExecContext(ctx,
		`UPDATE user_sessions SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, timestamp, params.UserID)
	if err != nil {
		return 0, 0, fmt.Errorf("revoke user sessions: %w", err)
	}
	sessionsRevoked, _ := sessionResult.RowsAffected()
	tokenResult, err := tx.ExecContext(ctx,
		`UPDATE user_api_tokens SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, timestamp, params.UserID)
	if err != nil {
		return 0, 0, fmt.Errorf("revoke user api tokens: %w", err)
	}
	tokensRevoked, _ := tokenResult.RowsAffected()
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "auth.user_signed_out", ActorID: optionalActorID(params.ActorID), ScopeType: audit.ScopeSystem,
		Origin: normalizeOrigin(params.Origin), IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"userId": params.UserID, "username": username,
			"revokedSessions": sessionsRevoked, "revokedApiTokens": tokensRevoked,
		},
		CreatedAt: now,
	}); err != nil {
		return 0, 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("commit user sign-out: %w", err)
	}
	return sessionsRevoked, tokensRevoked, nil
}
