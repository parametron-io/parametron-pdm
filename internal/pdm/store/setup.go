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

const setupMarkerQuery = `INSERT OR IGNORE INTO server_setup (id, completed_at)
SELECT 1, ?
WHERE EXISTS (
    SELECT 1 FROM users
    WHERE is_instance_admin = 1
      AND disabled_at IS NULL
      AND password_hash <> ''
)`

func markSetupCompletedIfAdminExistsTx(ctx context.Context, tx *sql.Tx, now time.Time) error {
	if _, err := tx.ExecContext(ctx, setupMarkerQuery, formatTimestamp(now)); err != nil {
		return fmt.Errorf("mark setup completed: %w", err)
	}
	return nil
}

// MarkSetupCompletedIfAdminExists sets the persistent setup-completed marker
// when an active instance administrator with a non-empty password hash exists.
func (s *Store) MarkSetupCompletedIfAdminExists(ctx context.Context, now time.Time) (bool, error) {
	if now.IsZero() {
		now = timeNow()
	}
	result, err := s.db.ExecContext(ctx, setupMarkerQuery, formatTimestamp(now))
	if err != nil {
		return false, fmt.Errorf("mark setup completed: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, nil
	}
	return affected > 0, nil
}

// SetupCompleted reports whether the persistent setup-completed marker exists.
func (s *Store) SetupCompleted(ctx context.Context) (bool, error) {
	var found int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM server_setup WHERE id = 1`).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read setup marker: %w", err)
	}
	return true, nil
}

func userConflictField(ctx context.Context, queryRow func(context.Context, string, ...any) *sql.Row, username, email string) (string, error) {
	var found int
	err := queryRow(ctx, `SELECT 1 FROM users WHERE username = ?`, username).Scan(&found)
	if err == nil {
		return "administrator.username", nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("check setup username: %w", err)
	}
	err = queryRow(ctx, `SELECT 1 FROM users WHERE email = ?`, email).Scan(&found)
	if err == nil {
		return "administrator.email", nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("check setup email: %w", err)
	}
	return "", nil
}

// UserConflictField reports the setup administrator field whose username or
// email already exists, checking username first and then email.
func (s *Store) UserConflictField(ctx context.Context, username, email string) (string, error) {
	return userConflictField(ctx, s.db.QueryRowContext, strings.TrimSpace(username), strings.TrimSpace(email))
}

// CompleteInitialSetupParams carries first-server setup completion inputs. All
// writes happen in one transaction with the setup-completed marker.
type CompleteInitialSetupParams struct {
	Username     string
	Email        string
	PasswordHash string
	TokenHash    string
	ExpiresAt    time.Time
	UserAgent    string
	IPAddress    string
	Origin       audit.Origin
	CompanyName  string
	Now          time.Time
}

// CompleteInitialSetup creates the first real administrator, its session, the
// setup.completed/auth.user_created/auth.login_succeeded audit events, and the
// setup-completed marker in one transaction.
func (s *Store) CompleteInitialSetup(ctx context.Context, params CompleteInitialSetupParams) (model.User, error) {
	username := strings.TrimSpace(params.Username)
	email := strings.TrimSpace(params.Email)
	if username == "" || email == "" || strings.TrimSpace(params.PasswordHash) == "" ||
		strings.TrimSpace(params.TokenHash) == "" || params.ExpiresAt.IsZero() {
		return model.User{}, model.NewError("invalid_request", "setup administrator credentials are required")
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
		return model.User{}, fmt.Errorf("begin setup transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var marker int
	err = tx.QueryRowContext(ctx, `SELECT 1 FROM server_setup WHERE id = 1`).Scan(&marker)
	if err == nil {
		return model.User{}, model.NewError("setup_already_done", "setup is already completed")
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return model.User{}, fmt.Errorf("check setup marker: %w", err)
	}
	conflictField, err := userConflictField(ctx, tx.QueryRowContext, username, email)
	if err != nil {
		return model.User{}, err
	}
	if conflictField != "" {
		return model.User{}, model.NewErrorWithDetails("user_exists", "username or email already exists", map[string]any{"field": conflictField})
	}
	createdAt := formatTimestamp(now)
	expiresAt := formatTimestamp(params.ExpiresAt)
	result, err := tx.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, is_instance_admin, role, disabled_at, created_at)
		 VALUES (?, ?, ?, 1, ?, NULL, ?)`, username, email, params.PasswordHash, string(model.RoleAdmin), createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			_ = tx.Rollback()
			field, lookupErr := s.UserConflictField(ctx, username, email)
			if lookupErr != nil || field == "" {
				field = "administrator.username"
			}
			return model.User{}, model.NewErrorWithDetails("user_exists", "username or email already exists", map[string]any{"field": field})
		}
		return model.User{}, fmt.Errorf("insert setup administrator: %w", err)
	}
	userID, err := result.LastInsertId()
	if err != nil {
		return model.User{}, fmt.Errorf("resolve setup administrator id: %w", err)
	}
	sessionResult, err := tx.ExecContext(ctx,
		`INSERT INTO user_sessions (user_id, token_hash, expires_at, user_agent, ip_address, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		userID, params.TokenHash, expiresAt, params.UserAgent, params.IPAddress, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.User{}, model.NewError("conflict", "session token collision")
		}
		return model.User{}, fmt.Errorf("insert setup session: %w", err)
	}
	sessionID, err := sessionResult.LastInsertId()
	if err != nil {
		return model.User{}, fmt.Errorf("resolve setup session id: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "setup.completed",
		ActorID:   audit.Ptr(userID),
		ScopeType: audit.ScopeSystem,
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"userId": userID, "username": username, "company": strings.TrimSpace(params.CompanyName),
		},
		CreatedAt: now,
	}); err != nil {
		return model.User{}, err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "auth.user_created",
		ActorID:   audit.Ptr(userID),
		ScopeType: audit.ScopeSystem,
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"userId": userID, "username": username, "isInstanceAdmin": true,
		},
		CreatedAt: now,
	}); err != nil {
		return model.User{}, err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "auth.login_succeeded",
		ActorID:   audit.Ptr(userID),
		ScopeType: audit.ScopeSystem,
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"userId": userID, "username": username, "sessionId": sessionID, "expiresAt": expiresAt,
		},
		CreatedAt: now,
	}); err != nil {
		return model.User{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO server_setup (id, completed_at) VALUES (1, ?)`, createdAt); err != nil {
		return model.User{}, fmt.Errorf("insert setup marker: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return model.User{}, fmt.Errorf("commit setup: %w", err)
	}
	return model.User{
		ID: userID, Username: username, Email: email, IsInstanceAdmin: true, Role: model.RoleAdmin, CreatedAt: createdAt,
	}, nil
}
