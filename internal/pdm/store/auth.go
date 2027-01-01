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

// CreateUserAccountParams carries production user creation inputs.
type CreateUserAccountParams struct {
	Username           string
	Email              string
	PasswordHash       string
	IsInstanceAdmin    bool
	Role               model.Role
	MustChangePassword bool
	ActorID            int64
	Origin             audit.Origin
	IPAddress          string
	Now                time.Time
}

func scanUserRow(row scanner) (model.User, error) {
	var user model.User
	var isAdmin, projectLimitOwn, mustChange int
	var role string
	var disabledAt, lastSignIn sql.NullString
	var projectLimit sql.NullInt64
	if err := row.Scan(&user.ID, &user.Username, &user.Email, &isAdmin, &role, &projectLimit, &projectLimitOwn, &disabledAt, &user.CreatedAt, &lastSignIn, &mustChange); err != nil {
		return model.User{}, err
	}
	user.Role = model.Role(role)
	user.IsInstanceAdmin = user.Role == model.RoleAdmin
	user.Disabled = disabledAt.Valid
	if projectLimit.Valid {
		value := projectLimit.Int64
		user.ProjectLimit = &value
	}
	user.ProjectLimitOwn = projectLimitOwn != 0
	if lastSignIn.Valid && strings.TrimSpace(lastSignIn.String) != "" {
		value := lastSignIn.String
		user.LastSignInAt = &value
	}
	user.MustChangePassword = mustChange != 0
	return user, nil
}

func selectUserColumns() string {
	return `id, username, email, is_instance_admin, role, project_limit, project_limit_own, disabled_at, created_at, last_sign_in_at, must_change_password`
}

// CreateUserAccount inserts a login-capable user with a password hash and
// records a secret-free auth.user_created audit event.
func (s *Store) CreateUserAccount(ctx context.Context, params CreateUserAccountParams) (model.User, error) {
	username := strings.TrimSpace(params.Username)
	email := strings.TrimSpace(params.Email)
	if err := model.ValidateUsername(username); err != nil {
		return model.User{}, err
	}
	if err := model.ValidateEmail(email); err != nil {
		return model.User{}, err
	}
	if strings.TrimSpace(params.PasswordHash) == "" {
		return model.User{}, model.NewError("invalid_password", "password hash is required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	role := params.Role
	if role == "" {
		if params.IsInstanceAdmin {
			role = model.RoleAdmin
		} else {
			role = model.RoleMember
		}
	}
	if err := model.ValidateRole(role); err != nil {
		return model.User{}, err
	}
	if (role == model.RoleAdmin) != params.IsInstanceAdmin {
		return model.User{}, model.NewError("invalid_request", "role and is_instance_admin must agree")
	}
	isAdmin := 0
	if role == model.RoleAdmin {
		isAdmin = 1
	}
	createdAt := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.User{}, fmt.Errorf("begin user creation transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	mustChange := 0
	if params.MustChangePassword {
		mustChange = 1
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, is_instance_admin, role, disabled_at, must_change_password, created_at)
		 VALUES (?, ?, ?, ?, ?, NULL, ?, ?)`, username, email, params.PasswordHash, isAdmin, string(role), mustChange, createdAt,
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
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "auth.user_created",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeSystem,
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"userId": id, "username": username, "isInstanceAdmin": role == model.RoleAdmin, "role": string(role),
		},
		CreatedAt: now,
	}); err != nil {
		return model.User{}, err
	}
	if role == model.RoleAdmin {
		if err := markSetupCompletedIfAdminExistsTx(ctx, tx, now); err != nil {
			return model.User{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.User{}, fmt.Errorf("commit user creation: %w", err)
	}
	return model.User{
		ID: id, Username: username, Email: email, IsInstanceAdmin: role == model.RoleAdmin, Role: role,
		MustChangePassword: params.MustChangePassword, CreatedAt: createdAt,
	}, nil
}

// UserCredentials is the internal login lookup result; PasswordHash must never
// be serialized to API responses, logs, or audit metadata.
type UserCredentials struct {
	User         model.User
	PasswordHash string
}

// GetUserCredentialsByIdentifier looks up a user by exact username, then email.
func (s *Store) GetUserCredentialsByIdentifier(ctx context.Context, identifier string) (UserCredentials, error) {
	identifier = strings.TrimSpace(identifier)
	if identifier == "" {
		return UserCredentials{}, model.ErrInvalidCredentials
	}
	queries := []string{
		`SELECT ` + selectUserColumns() + `, password_hash FROM users WHERE username = ?`,
		`SELECT ` + selectUserColumns() + `, password_hash FROM users WHERE email = ?`,
	}
	for _, query := range queries {
		row := s.db.QueryRowContext(ctx, query, identifier)
		var credentials UserCredentials
		var isAdmin, projectLimitOwn, mustChange int
		var role string
		var disabledAt, lastSignIn sql.NullString
		var projectLimit sql.NullInt64
		if err := row.Scan(&credentials.User.ID, &credentials.User.Username, &credentials.User.Email, &isAdmin, &role,
			&projectLimit, &projectLimitOwn, &disabledAt, &credentials.User.CreatedAt, &lastSignIn, &mustChange, &credentials.PasswordHash); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			return UserCredentials{}, fmt.Errorf("load user credentials: %w", err)
		}
		credentials.User.Role = model.Role(role)
		credentials.User.IsInstanceAdmin = credentials.User.Role == model.RoleAdmin
		if projectLimit.Valid {
			value := projectLimit.Int64
			credentials.User.ProjectLimit = &value
		}
		credentials.User.ProjectLimitOwn = projectLimitOwn != 0
		credentials.User.Disabled = disabledAt.Valid
		if lastSignIn.Valid && strings.TrimSpace(lastSignIn.String) != "" {
			value := lastSignIn.String
			credentials.User.LastSignInAt = &value
		}
		credentials.User.MustChangePassword = mustChange != 0
		return credentials, nil
	}
	return UserCredentials{}, model.ErrUserNotFound
}

// GetUserCredentialsByID returns the password hash and user record for one id.
func (s *Store) GetUserCredentialsByID(ctx context.Context, userID int64) (UserCredentials, error) {
	if userID <= 0 {
		return UserCredentials{}, model.ErrUserNotFound
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+selectUserColumns()+`, password_hash FROM users WHERE id = ?`, userID)
	var credentials UserCredentials
	var isAdmin, projectLimitOwn, mustChange int
	var role string
	var disabledAt, lastSignIn sql.NullString
	var projectLimit sql.NullInt64
	if err := row.Scan(&credentials.User.ID, &credentials.User.Username, &credentials.User.Email, &isAdmin, &role,
		&projectLimit, &projectLimitOwn, &disabledAt, &credentials.User.CreatedAt, &lastSignIn, &mustChange, &credentials.PasswordHash); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return UserCredentials{}, model.ErrUserNotFound
		}
		return UserCredentials{}, fmt.Errorf("load user credentials: %w", err)
	}
	credentials.User.Role = model.Role(role)
	credentials.User.IsInstanceAdmin = credentials.User.Role == model.RoleAdmin
	if projectLimit.Valid {
		value := projectLimit.Int64
		credentials.User.ProjectLimit = &value
	}
	credentials.User.ProjectLimitOwn = projectLimitOwn != 0
	credentials.User.Disabled = disabledAt.Valid
	if lastSignIn.Valid && strings.TrimSpace(lastSignIn.String) != "" {
		value := lastSignIn.String
		credentials.User.LastSignInAt = &value
	}
	credentials.User.MustChangePassword = mustChange != 0
	return credentials, nil
}

// ListUsers returns bounded users in deterministic ascending id order.
func (s *Store) ListUsers(ctx context.Context, limit, offset int) ([]model.User, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count users: %w", err)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+selectUserColumns()+` FROM users ORDER BY id ASC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("list users: %w", err)
	}
	defer rows.Close()
	users := make([]model.User, 0)
	for rows.Next() {
		user, err := scanUserRow(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan user: %w", err)
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate users: %w", err)
	}
	return users, total, nil
}

// ListProjectUsers returns the project owner plus concrete team members in
// deterministic ascending user id order.
func (s *Store) ListProjectUsers(ctx context.Context, projectID int64) ([]model.User, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT u.id, u.username, u.email, u.is_instance_admin, u.role, u.project_limit, u.project_limit_own, u.disabled_at, u.created_at, u.last_sign_in_at, u.must_change_password
		 FROM users u
		 WHERE u.id = (SELECT owner_id FROM projects WHERE id = ?)
		    OR u.id IN (SELECT user_id FROM project_team_members WHERE project_id = ?)
		 ORDER BY u.id ASC`, projectID, projectID)
	if err != nil {
		return nil, fmt.Errorf("list project users: %w", err)
	}
	defer rows.Close()
	users := make([]model.User, 0)
	for rows.Next() {
		user, err := scanUserRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan project user: %w", err)
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate project users: %w", err)
	}
	return users, nil
}

// SetUserDisabledParams carries admin disable/enable inputs.
type SetUserDisabledParams struct {
	UserID       int64
	Disabled     bool
	ReleaseLocks bool
	ActorID      int64
	Origin       audit.Origin
	IPAddress    string
	Now          time.Time
}

// SetUserDisabled explicitly disables or enables a user. Disabling revokes all
// active sessions/API tokens and prevents leaving zero active instance admins.
func (s *Store) SetUserDisabled(ctx context.Context, params SetUserDisabledParams) (model.User, error) {
	if params.UserID <= 0 || params.ActorID <= 0 {
		return model.User{}, model.NewError("invalid_request", "user id and actor id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	timestamp := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.User{}, fmt.Errorf("begin user disable transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx, `SELECT `+selectUserColumns()+` FROM users WHERE id = ?`, params.UserID)
	target, err := scanUserRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.User{}, model.ErrUserNotFound
		}
		return model.User{}, fmt.Errorf("load user for status change: %w", err)
	}
	var serverAccount int
	if err := tx.QueryRowContext(ctx,
		`SELECT CASE WHEN lower(username) = 'admin' AND password_hash = '' THEN 1 ELSE 0 END FROM users WHERE id = ?`,
		params.UserID,
	).Scan(&serverAccount); err != nil {
		return model.User{}, fmt.Errorf("check server account: %w", err)
	}
	if serverAccount != 0 {
		return model.User{}, model.ErrServerAccount
	}
	if target.Disabled == params.Disabled {
		if params.Disabled && params.ReleaseLocks {
			lockResult, lockErr := tx.ExecContext(ctx, `DELETE FROM file_locks WHERE owner_id = ?`, target.ID)
			if lockErr != nil {
				return model.User{}, fmt.Errorf("release disabled user locks: %w", lockErr)
			}
			releasedLocks, _ := lockResult.RowsAffected()
			if releasedLocks > 0 {
				if err := audit.Record(ctx, tx, audit.Event{
					Action: "auth.user_disabled", ActorID: optionalActorID(params.ActorID),
					ScopeType: audit.ScopeSystem, Origin: origin, IPAddress: params.IPAddress,
					Metadata: map[string]any{
						"userId": target.ID, "username": target.Username,
						"releasedLocks": releasedLocks,
					},
					CreatedAt: now,
				}); err != nil {
					return model.User{}, err
				}
				if err := tx.Commit(); err != nil {
					return model.User{}, fmt.Errorf("commit lock release: %w", err)
				}
			}
		}
		return target, nil
	}
	changed := "auth.user_enabled"
	revokedSessions := int64(0)
	revokedTokens := int64(0)
	releasedLocks := int64(0)
	if params.Disabled {
		if target.ID == params.ActorID {
			return model.User{}, model.NewErrorWithDetails("self_lockout", "cannot disable own account", map[string]any{"userId": target.ID})
		}
		if target.IsInstanceAdmin {
			var activeAdmins int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM users
				 WHERE role = 'admin' AND disabled_at IS NULL
				   AND NOT (lower(username) = 'admin' AND password_hash = '')`,
			).Scan(&activeAdmins); err != nil {
				return model.User{}, fmt.Errorf("count active instance admins: %w", err)
			}
			if activeAdmins <= 1 {
				return model.User{}, model.NewErrorWithDetails("self_lockout", "cannot disable the last active instance admin", map[string]any{"userId": target.ID})
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE users SET disabled_at = ? WHERE id = ?`, timestamp, target.ID); err != nil {
			return model.User{}, fmt.Errorf("disable user: %w", err)
		}
		result, err := tx.ExecContext(ctx, `UPDATE user_sessions SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, timestamp, target.ID)
		if err != nil {
			return model.User{}, fmt.Errorf("revoke disabled user sessions: %w", err)
		}
		revokedSessions, _ = result.RowsAffected()
		result, err = tx.ExecContext(ctx, `UPDATE user_api_tokens SET revoked_at = ? WHERE user_id = ? AND revoked_at IS NULL`, timestamp, target.ID)
		if err != nil {
			return model.User{}, fmt.Errorf("revoke disabled user api tokens: %w", err)
		}
		revokedTokens, _ = result.RowsAffected()
		if params.ReleaseLocks {
			lockResult, err := tx.ExecContext(ctx, `DELETE FROM file_locks WHERE owner_id = ?`, target.ID)
			if err != nil {
				return model.User{}, fmt.Errorf("release disabled user locks: %w", err)
			}
			releasedLocks, _ = lockResult.RowsAffected()
		}
		changed = "auth.user_disabled"
	} else {
		if _, err := tx.ExecContext(ctx, `UPDATE users SET disabled_at = NULL WHERE id = ?`, target.ID); err != nil {
			return model.User{}, fmt.Errorf("enable user: %w", err)
		}
		if err := markSetupCompletedIfAdminExistsTx(ctx, tx, now); err != nil {
			return model.User{}, err
		}
	}
	metadata := map[string]any{
		"userId": target.ID, "username": target.Username, "disabled": params.Disabled,
	}
	if params.Disabled {
		metadata["revokedSessions"] = revokedSessions
		metadata["revokedApiTokens"] = revokedTokens
		metadata["releasedLocks"] = releasedLocks
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: changed, ActorID: optionalActorID(params.ActorID),
		ScopeType: audit.ScopeSystem, Origin: origin, IPAddress: params.IPAddress,
		Metadata: metadata, CreatedAt: now,
	}); err != nil {
		return model.User{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.User{}, fmt.Errorf("commit user status change: %w", err)
	}
	target.Disabled = params.Disabled
	return target, nil
}

// CreateSessionParams carries login session creation inputs.
type CreateSessionParams struct {
	UserID               int64
	Username             string
	ExpectedPasswordHash string
	TokenHash            string
	ExpiresAt            time.Time
	UserAgent            string
	IPAddress            string
	Origin               audit.Origin
	Now                  time.Time
}

// CreateSession inserts a hashed session token and records auth.login_succeeded,
// only if the account is still enabled and its password hash is unchanged.
func (s *Store) CreateSession(ctx context.Context, params CreateSessionParams) (int64, error) {
	if params.UserID <= 0 || strings.TrimSpace(params.TokenHash) == "" || params.ExpiresAt.IsZero() {
		return 0, model.NewError("invalid_request", "user id, token hash, and expiry are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	createdAt := formatTimestamp(now)
	expiresAt := formatTimestamp(params.ExpiresAt)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin session transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var currentPasswordHash string
	var disabledAt sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT password_hash, disabled_at FROM users WHERE id = ?`, params.UserID,
	).Scan(&currentPasswordHash, &disabledAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, model.ErrInvalidCredentials
		}
		return 0, fmt.Errorf("recheck login user: %w", err)
	}
	if disabledAt.Valid || currentPasswordHash != params.ExpectedPasswordHash {
		return 0, model.ErrInvalidCredentials
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO user_sessions (user_id, token_hash, expires_at, user_agent, ip_address, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		params.UserID, params.TokenHash, expiresAt, params.UserAgent, params.IPAddress, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return 0, model.NewError("conflict", "session token collision")
		}
		return 0, fmt.Errorf("insert session: %w", err)
	}
	sessionID, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("resolve session id: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE users SET last_sign_in_at = ? WHERE id = ?`, createdAt, params.UserID); err != nil {
		return 0, fmt.Errorf("update last sign-in: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "auth.login_succeeded",
		ActorID:   audit.Ptr(params.UserID),
		ScopeType: audit.ScopeSystem,
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"userId": params.UserID, "username": params.Username,
			"sessionId": sessionID, "expiresAt": expiresAt,
		},
		CreatedAt: now,
	}); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit session: %w", err)
	}
	return sessionID, nil
}

func parseOptionalTimestamp(value sql.NullString) (time.Time, bool) {
	if !value.Valid || strings.TrimSpace(value.String) == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, value.String)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// AuthenticateSession resolves an active, unexpired session token to its user.
func (s *Store) AuthenticateSession(ctx context.Context, tokenHash string, now time.Time) (model.User, int64, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return model.User{}, 0, model.ErrNotFound
	}
	if now.IsZero() {
		now = timeNow()
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT s.id, s.expires_at, s.revoked_at,
		        u.id, u.username, u.email, u.is_instance_admin, u.role, u.project_limit, u.project_limit_own, u.disabled_at, u.created_at, u.last_sign_in_at, u.must_change_password
		 FROM user_sessions s JOIN users u ON u.id = s.user_id
		 WHERE s.token_hash = ?`, tokenHash)
	var sessionID int64
	var expiresAt string
	var revokedAt, disabledAt, lastSignIn sql.NullString
	var user model.User
	var isAdmin, projectLimitOwn, mustChange int
	var role string
	var projectLimit sql.NullInt64
	if err := row.Scan(&sessionID, &expiresAt, &revokedAt,
		&user.ID, &user.Username, &user.Email, &isAdmin, &role, &projectLimit, &projectLimitOwn, &disabledAt, &user.CreatedAt, &lastSignIn, &mustChange); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.User{}, 0, model.ErrNotFound
		}
		return model.User{}, 0, fmt.Errorf("load session: %w", err)
	}
	if revokedAt.Valid || disabledAt.Valid {
		return model.User{}, 0, model.ErrNotFound
	}
	expiry, err := time.Parse(time.RFC3339Nano, expiresAt)
	if err != nil || !expiry.After(now) {
		return model.User{}, 0, model.ErrNotFound
	}
	user.Role = model.Role(role)
	user.IsInstanceAdmin = user.Role == model.RoleAdmin
	if projectLimit.Valid {
		value := projectLimit.Int64
		user.ProjectLimit = &value
	}
	user.ProjectLimitOwn = projectLimitOwn != 0
	if lastSignIn.Valid && strings.TrimSpace(lastSignIn.String) != "" {
		value := lastSignIn.String
		user.LastSignInAt = &value
	}
	user.MustChangePassword = mustChange != 0
	_, _ = s.db.ExecContext(ctx, `UPDATE user_sessions SET last_used_at = ? WHERE id = ?`, formatTimestamp(now), sessionID)
	return user, sessionID, nil
}

// RevokeSessionByTokenHash revokes one session token used for logout.
func (s *Store) RevokeSessionByTokenHash(ctx context.Context, tokenHash string, actorID int64, origin audit.Origin, ipAddress string, now time.Time) (bool, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return false, nil
	}
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin session revocation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var sessionID, userID int64
	var revokedAt sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT id, user_id, revoked_at FROM user_sessions WHERE token_hash = ?`, tokenHash).Scan(&sessionID, &userID, &revokedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("load session for revocation: %w", err)
	}
	if revokedAt.Valid {
		return false, nil
	}
	timestamp := formatTimestamp(now)
	if _, err := tx.ExecContext(ctx, `UPDATE user_sessions SET revoked_at = ? WHERE id = ?`, timestamp, sessionID); err != nil {
		return false, fmt.Errorf("revoke session: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "auth.logout", ActorID: optionalActorID(actorID), ScopeType: audit.ScopeSystem,
		Origin: normalizeOrigin(origin), IPAddress: ipAddress,
		Metadata: map[string]any{"userId": userID, "sessionId": sessionID}, CreatedAt: now,
	}); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit session revocation: %w", err)
	}
	return true, nil
}

// CreateAPITokenParams carries one API token issue input.
type CreateAPITokenParams struct {
	UserID    int64
	Name      string
	Prefix    string
	TokenHash string
	ExpiresAt *time.Time
	ActorID   int64
	Origin    audit.Origin
	IPAddress string
	Now       time.Time
}

func scanAPITokenRow(row scanner) (model.APIToken, error) {
	var token model.APIToken
	var expiresAt, revokedAt, lastUsedAt sql.NullString
	if err := row.Scan(&token.ID, &token.UserID, &token.Name, &token.Prefix, &token.CreatedAt,
		&expiresAt, &revokedAt, &lastUsedAt); err != nil {
		return model.APIToken{}, err
	}
	if expiresAt.Valid {
		value := expiresAt.String
		token.ExpiresAt = &value
	}
	if revokedAt.Valid {
		value := revokedAt.String
		token.RevokedAt = &value
	}
	if lastUsedAt.Valid {
		value := lastUsedAt.String
		token.LastUsedAt = &value
	}
	return token, nil
}

// CreateAPIToken inserts an API token hash and records auth.api_token_created.
func (s *Store) CreateAPIToken(ctx context.Context, params CreateAPITokenParams) (model.APIToken, error) {
	name := strings.TrimSpace(params.Name)
	if params.UserID <= 0 || name == "" || strings.TrimSpace(params.TokenHash) == "" || strings.TrimSpace(params.Prefix) == "" {
		return model.APIToken{}, model.NewError("invalid_request", "user id, name, prefix, and token hash are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	createdAt := formatTimestamp(now)
	var expiresArg any
	var expiresText string
	if params.ExpiresAt != nil {
		expiresText = formatTimestamp(*params.ExpiresAt)
		expiresArg = expiresText
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.APIToken{}, fmt.Errorf("begin api token transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`INSERT INTO user_api_tokens (user_id, name, token_prefix, token_hash, expires_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		params.UserID, name, params.Prefix, params.TokenHash, expiresArg, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.APIToken{}, model.NewError("conflict", "api token collision")
		}
		return model.APIToken{}, fmt.Errorf("insert api token: %w", err)
	}
	tokenID, err := result.LastInsertId()
	if err != nil {
		return model.APIToken{}, fmt.Errorf("resolve api token id: %w", err)
	}
	metadata := map[string]any{"tokenId": tokenID, "userId": params.UserID, "name": name, "prefix": params.Prefix}
	if expiresText != "" {
		metadata["expiresAt"] = expiresText
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "auth.api_token_created", ActorID: optionalActorID(params.ActorID), ScopeType: audit.ScopeSystem,
		Origin: origin, IPAddress: params.IPAddress, Metadata: metadata, CreatedAt: now,
	}); err != nil {
		return model.APIToken{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.APIToken{}, fmt.Errorf("commit api token: %w", err)
	}
	token := model.APIToken{ID: tokenID, UserID: params.UserID, Name: name, Prefix: params.Prefix, CreatedAt: createdAt}
	if expiresText != "" {
		token.ExpiresAt = &expiresText
	}
	return token, nil
}

// ListAPITokens returns a user's API token metadata in deterministic id order.
func (s *Store) ListAPITokens(ctx context.Context, userID int64) ([]model.APIToken, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, user_id, name, token_prefix, created_at, expires_at, revoked_at, last_used_at
		 FROM user_api_tokens WHERE user_id = ? ORDER BY id ASC`, userID)
	if err != nil {
		return nil, fmt.Errorf("list api tokens: %w", err)
	}
	defer rows.Close()
	tokens := make([]model.APIToken, 0)
	for rows.Next() {
		token, err := scanAPITokenRow(rows)
		if err != nil {
			return nil, fmt.Errorf("scan api token: %w", err)
		}
		tokens = append(tokens, token)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate api tokens: %w", err)
	}
	return tokens, nil
}

// RevokeAPIToken revokes one API token owned by userID.
func (s *Store) RevokeAPIToken(ctx context.Context, userID, tokenID, actorID int64, origin audit.Origin, ipAddress string, now time.Time) (model.APIToken, error) {
	if userID <= 0 || tokenID <= 0 {
		return model.APIToken{}, model.ErrAPITokenNotFound
	}
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.APIToken{}, fmt.Errorf("begin api token revocation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx,
		`SELECT id, user_id, name, token_prefix, created_at, expires_at, revoked_at, last_used_at
		 FROM user_api_tokens WHERE id = ? AND user_id = ?`, tokenID, userID)
	token, err := scanAPITokenRow(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.APIToken{}, model.ErrAPITokenNotFound
		}
		return model.APIToken{}, fmt.Errorf("load api token for revocation: %w", err)
	}
	if token.RevokedAt != nil {
		return token, nil
	}
	timestamp := formatTimestamp(now)
	if _, err := tx.ExecContext(ctx, `UPDATE user_api_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`, timestamp, tokenID); err != nil {
		return model.APIToken{}, fmt.Errorf("revoke api token: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "auth.api_token_revoked", ActorID: optionalActorID(actorID), ScopeType: audit.ScopeSystem,
		Origin: normalizeOrigin(origin), IPAddress: ipAddress,
		Metadata:  map[string]any{"tokenId": token.ID, "userId": token.UserID, "name": token.Name, "prefix": token.Prefix},
		CreatedAt: now,
	}); err != nil {
		return model.APIToken{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.APIToken{}, fmt.Errorf("commit api token revocation: %w", err)
	}
	token.RevokedAt = &timestamp
	return token, nil
}

// RevokeAPITokenByHash revokes an API token identified by its raw-token hash
// (used by logout for a currently authenticated API token).
func (s *Store) RevokeAPITokenByHash(ctx context.Context, tokenHash string, actorID int64, origin audit.Origin, ipAddress string, now time.Time) (bool, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return false, nil
	}
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin api token hash revocation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var tokenID, userID int64
	var name, prefix string
	var revokedAt sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT id, user_id, name, token_prefix, revoked_at FROM user_api_tokens WHERE token_hash = ?`, tokenHash).
		Scan(&tokenID, &userID, &name, &prefix, &revokedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, fmt.Errorf("load api token by hash: %w", err)
	}
	if revokedAt.Valid {
		return false, nil
	}
	timestamp := formatTimestamp(now)
	if _, err := tx.ExecContext(ctx, `UPDATE user_api_tokens SET revoked_at = ? WHERE id = ?`, timestamp, tokenID); err != nil {
		return false, fmt.Errorf("revoke api token by hash: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "auth.api_token_revoked", ActorID: optionalActorID(actorID), ScopeType: audit.ScopeSystem,
		Origin: normalizeOrigin(origin), IPAddress: ipAddress,
		Metadata:  map[string]any{"tokenId": tokenID, "userId": userID, "name": name, "prefix": prefix, "via": "logout"},
		CreatedAt: now,
	}); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit api token hash revocation: %w", err)
	}
	return true, nil
}

// AuthenticateAPIToken resolves an active, unexpired API token to its user.
func (s *Store) AuthenticateAPIToken(ctx context.Context, tokenHash string, now time.Time) (model.User, int64, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return model.User{}, 0, model.ErrNotFound
	}
	if now.IsZero() {
		now = timeNow()
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT t.id, t.expires_at, t.revoked_at,
		        u.id, u.username, u.email, u.is_instance_admin, u.role, u.project_limit, u.project_limit_own, u.disabled_at, u.created_at, u.last_sign_in_at, u.must_change_password
		 FROM user_api_tokens t JOIN users u ON u.id = t.user_id
		 WHERE t.token_hash = ?`, tokenHash)
	var tokenID int64
	var expiresAt, revokedAt, disabledAt, lastSignIn sql.NullString
	var user model.User
	var isAdmin, projectLimitOwn, mustChange int
	var role string
	var projectLimit sql.NullInt64
	if err := row.Scan(&tokenID, &expiresAt, &revokedAt,
		&user.ID, &user.Username, &user.Email, &isAdmin, &role, &projectLimit, &projectLimitOwn, &disabledAt, &user.CreatedAt, &lastSignIn, &mustChange); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.User{}, 0, model.ErrNotFound
		}
		return model.User{}, 0, fmt.Errorf("load api token: %w", err)
	}
	if revokedAt.Valid || disabledAt.Valid {
		return model.User{}, 0, model.ErrNotFound
	}
	if expires, ok := parseOptionalTimestamp(expiresAt); ok && !expires.After(now) {
		return model.User{}, 0, model.ErrNotFound
	}
	user.Role = model.Role(role)
	user.IsInstanceAdmin = user.Role == model.RoleAdmin
	if projectLimit.Valid {
		value := projectLimit.Int64
		user.ProjectLimit = &value
	}
	user.ProjectLimitOwn = projectLimitOwn != 0
	if lastSignIn.Valid && strings.TrimSpace(lastSignIn.String) != "" {
		value := lastSignIn.String
		user.LastSignInAt = &value
	}
	user.MustChangePassword = mustChange != 0
	_, _ = s.db.ExecContext(ctx, `UPDATE user_api_tokens SET last_used_at = ? WHERE id = ?`, formatTimestamp(now), tokenID)
	return user, tokenID, nil
}

// BootstrapCredential is the persisted break-glass bootstrap token state.
type BootstrapCredential struct {
	TokenHash  string
	DisabledAt *string
	CreatedAt  string
	UpdatedAt  string
	UpdatedBy  *int64
}

// GetBootstrapCredential returns the singleton break-glass credential row.
func (s *Store) GetBootstrapCredential(ctx context.Context) (BootstrapCredential, bool, error) {
	row := s.db.QueryRowContext(ctx, `SELECT token_hash, disabled_at, created_at, updated_at, updated_by FROM bootstrap_credentials WHERE id = 1`)
	var credential BootstrapCredential
	var disabledAt sql.NullString
	var updatedBy sql.NullInt64
	if err := row.Scan(&credential.TokenHash, &disabledAt, &credential.CreatedAt, &credential.UpdatedAt, &updatedBy); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return BootstrapCredential{}, false, nil
		}
		return BootstrapCredential{}, false, fmt.Errorf("load bootstrap credential: %w", err)
	}
	if disabledAt.Valid {
		value := disabledAt.String
		credential.DisabledAt = &value
	}
	if updatedBy.Valid {
		value := updatedBy.Int64
		credential.UpdatedBy = &value
	}
	return credential, true, nil
}

// EnsureBootstrapCredential seeds the singleton credential only when no row
// exists; restart/config flags never overwrite rotated or disabled state.
func (s *Store) EnsureBootstrapCredential(ctx context.Context, tokenHash string, actorID int64, origin audit.Origin, ipAddress string, now time.Time) (bool, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return false, model.NewError("invalid_request", "bootstrap token hash is required")
	}
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin bootstrap credential transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var found int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM bootstrap_credentials WHERE id = 1`).Scan(&found); err == nil {
		return false, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("check bootstrap credential: %w", err)
	}
	timestamp := formatTimestamp(now)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO bootstrap_credentials (id, token_hash, disabled_at, created_at, updated_at, updated_by)
		 VALUES (1, ?, NULL, ?, ?, ?)`, tokenHash, timestamp, timestamp, nullableInt64Param(actorID),
	); err != nil {
		if isUniqueConstraint(err) {
			return false, nil
		}
		return false, fmt.Errorf("insert bootstrap credential: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "auth.bootstrap_initialized", ActorID: optionalActorID(actorID), ScopeType: audit.ScopeSystem,
		Origin: normalizeOrigin(origin), IPAddress: ipAddress,
		Metadata: map[string]any{"initializedBy": actorID}, CreatedAt: now,
	}); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit bootstrap credential: %w", err)
	}
	return true, nil
}

// RotateBootstrapCredential replaces the hashed break-glass token and clears
// any disabled state, recording auth.bootstrap_rotated without token material.
func (s *Store) RotateBootstrapCredential(ctx context.Context, tokenHash string, actorID int64, origin audit.Origin, ipAddress string, now time.Time) (string, error) {
	if strings.TrimSpace(tokenHash) == "" || actorID <= 0 {
		return "", model.NewError("invalid_request", "bootstrap token hash and actor id are required")
	}
	if now.IsZero() {
		now = timeNow()
	}
	timestamp := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin bootstrap rotation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO bootstrap_credentials (id, token_hash, disabled_at, created_at, updated_at, updated_by)
		 VALUES (1, ?, NULL, ?, ?, ?)
		 ON CONFLICT(id) DO UPDATE SET
		   token_hash = excluded.token_hash,
		   disabled_at = NULL,
		   updated_at = excluded.updated_at,
		   updated_by = excluded.updated_by`,
		tokenHash, timestamp, timestamp, actorID,
	); err != nil {
		return "", fmt.Errorf("rotate bootstrap credential: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "auth.bootstrap_rotated", ActorID: audit.Ptr(actorID), ScopeType: audit.ScopeSystem,
		Origin: normalizeOrigin(origin), IPAddress: ipAddress,
		Metadata: map[string]any{"rotatedBy": actorID}, CreatedAt: now,
	}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit bootstrap rotation: %w", err)
	}
	return timestamp, nil
}

// DisableBootstrapCredential disables break-glass bootstrap authentication.
func (s *Store) DisableBootstrapCredential(ctx context.Context, actorID int64, origin audit.Origin, ipAddress string, now time.Time) (string, error) {
	if actorID <= 0 {
		return "", model.NewError("invalid_request", "actor id is required")
	}
	if now.IsZero() {
		now = timeNow()
	}
	timestamp := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin bootstrap disable: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var disabledAt sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT disabled_at FROM bootstrap_credentials WHERE id = 1`).Scan(&disabledAt)
	if err == nil {
		if disabledAt.Valid {
			return disabledAt.String, nil
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE bootstrap_credentials SET disabled_at = ?, updated_at = ?, updated_by = ? WHERE id = 1`,
			timestamp, timestamp, actorID); err != nil {
			return "", fmt.Errorf("disable bootstrap credential: %w", err)
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO bootstrap_credentials (id, token_hash, disabled_at, created_at, updated_at, updated_by)
			 VALUES (1, '', ?, ?, ?, ?)`, timestamp, timestamp, timestamp, actorID); err != nil {
			return "", fmt.Errorf("insert disabled bootstrap credential: %w", err)
		}
	} else {
		return "", fmt.Errorf("load bootstrap credential for disable: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action: "auth.bootstrap_disabled", ActorID: audit.Ptr(actorID), ScopeType: audit.ScopeSystem,
		Origin: normalizeOrigin(origin), IPAddress: ipAddress,
		Metadata: map[string]any{"disabledBy": actorID}, CreatedAt: now,
	}); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit bootstrap disable: %w", err)
	}
	return timestamp, nil
}
