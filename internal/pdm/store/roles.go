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

// CountOwnedProjects counts projects owned by userID, including archived but
// excluding soft-deleted projects.
func (s *Store) CountOwnedProjects(ctx context.Context, userID int64) (int64, error) {
	if userID <= 0 {
		return 0, nil
	}
	var count int64
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM projects WHERE owner_id = ? AND deleted_at IS NULL`, userID,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count owned projects: %w", err)
	}
	return count, nil
}

// UpdateUserRoleAndLimitParams carries admin user role/project-limit updates.
type UpdateUserRoleAndLimitParams struct {
	UserID            int64
	ActorID           int64
	Role              *model.Role
	Username          *string
	Email             *string
	SetProjectLimit   bool
	ProjectLimit      *int64
	ResetProjectLimit bool
	Origin            audit.Origin
	IPAddress         string
	Now               time.Time
}

// UpdateUserRoleAndLimit atomically updates a user's role and/or project limit
// and records an auth.user_updated audit event attributed to the acting admin.
func (s *Store) UpdateUserRoleAndLimit(ctx context.Context, params UpdateUserRoleAndLimitParams) (model.User, error) {
	if params.UserID <= 0 || params.ActorID <= 0 {
		return model.User{}, model.NewError("invalid_request", "user id and actor id are required")
	}
	if params.ResetProjectLimit && params.SetProjectLimit {
		return model.User{}, model.NewError("invalid_request", "project_limit and project_limit_default cannot be combined")
	}
	if params.Role != nil {
		if err := model.ValidateRole(*params.Role); err != nil {
			return model.User{}, err
		}
	}
	if params.ProjectLimit != nil && *params.ProjectLimit < 1 {
		return model.User{}, model.NewError("invalid_request", "project_limit must be 1 or more, or null for no limit")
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
		return model.User{}, fmt.Errorf("begin user role update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var username, email, passwordHash, roleValue string
	var disabledAt sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT username, email, password_hash, role, disabled_at FROM users WHERE id = ?`, params.UserID,
	).Scan(&username, &email, &passwordHash, &roleValue, &disabledAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.User{}, model.ErrUserNotFound
		}
		return model.User{}, fmt.Errorf("load user for role update: %w", err)
	}
	if strings.EqualFold(username, "admin") && passwordHash == "" {
		return model.User{}, model.ErrServerAccount
	}
	if disabledAt.Valid {
		return model.User{}, model.ErrUserDisabled
	}
	oldRole := model.Role(roleValue)
	newUsername := username
	if params.Username != nil {
		trimmed := strings.TrimSpace(*params.Username)
		if err := model.ValidateUsername(trimmed); err != nil {
			return model.User{}, err
		}
		if trimmed != username {
			newUsername = trimmed
			if _, err := tx.ExecContext(ctx, `UPDATE users SET username = ? WHERE id = ?`, newUsername, params.UserID); err != nil {
				if isUniqueConstraint(err) {
					return model.User{}, model.NewError("user_exists", "username or email already exists")
				}
				return model.User{}, fmt.Errorf("update username: %w", err)
			}
		}
	}
	newEmail := email
	if params.Email != nil {
		trimmed := strings.TrimSpace(*params.Email)
		if err := model.ValidateEmail(trimmed); err != nil {
			return model.User{}, err
		}
		if trimmed != email {
			newEmail = trimmed
			if _, err := tx.ExecContext(ctx, `UPDATE users SET email = ? WHERE id = ?`, newEmail, params.UserID); err != nil {
				if isUniqueConstraint(err) {
					return model.User{}, model.NewError("user_exists", "username or email already exists")
				}
				return model.User{}, fmt.Errorf("update email: %w", err)
			}
		}
	}
	if params.Role != nil {
		if params.UserID == params.ActorID {
			return model.User{}, model.NewErrorWithDetails("self_lockout", "cannot change own role", map[string]any{"userId": params.UserID})
		}
		newRole := *params.Role
		if oldRole == model.RoleAdmin && newRole != model.RoleAdmin {
			var otherAdmins int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM users
				 WHERE role = 'admin' AND disabled_at IS NULL AND id <> ?
				   AND NOT (lower(username) = 'admin' AND password_hash = '')`,
				params.UserID,
			).Scan(&otherAdmins); err != nil {
				return model.User{}, fmt.Errorf("count active real admins: %w", err)
			}
			if otherAdmins == 0 {
				return model.User{}, model.NewErrorWithDetails("self_lockout", "cannot demote the last active admin", map[string]any{"userId": params.UserID})
			}
		}
		isAdmin := 0
		if newRole == model.RoleAdmin {
			isAdmin = 1
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET role = ?, is_instance_admin = ? WHERE id = ?`, string(newRole), isAdmin, params.UserID,
		); err != nil {
			return model.User{}, fmt.Errorf("update user role: %w", err)
		}
		if newRole == model.RoleAdmin {
			if err := markSetupCompletedIfAdminExistsTx(ctx, tx, now); err != nil {
				return model.User{}, err
			}
		}
	}
	if params.ResetProjectLimit {
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET project_limit = NULL, project_limit_own = 0 WHERE id = ?`, params.UserID,
		); err != nil {
			return model.User{}, fmt.Errorf("reset user project limit: %w", err)
		}
	} else if params.SetProjectLimit {
		var limitArg any
		if params.ProjectLimit != nil {
			limitArg = *params.ProjectLimit
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE users SET project_limit = ?, project_limit_own = 1 WHERE id = ?`, limitArg, params.UserID,
		); err != nil {
			return model.User{}, fmt.Errorf("set user project limit: %w", err)
		}
	}

	metadata := map[string]any{
		"userId": params.UserID, "username": newUsername, "oldRole": string(oldRole),
	}
	if params.Username != nil && newUsername != username {
		metadata["oldUsername"] = username
		metadata["changedUsername"] = newUsername
	}
	if params.Email != nil && newEmail != email {
		metadata["oldEmail"] = email
		metadata["changedEmail"] = newEmail
	}
	if params.Role != nil {
		metadata["role"] = string(*params.Role)
	}
	if params.SetProjectLimit || params.ResetProjectLimit {
		metadata["projectLimitOwn"] = params.SetProjectLimit
		if params.SetProjectLimit {
			if params.ProjectLimit == nil {
				metadata["projectLimit"] = nil
			} else {
				metadata["projectLimit"] = *params.ProjectLimit
			}
		}
	}
	if params.Role != nil || params.SetProjectLimit || params.ResetProjectLimit ||
		(params.Username != nil && newUsername != username) || (params.Email != nil && newEmail != email) {
		if err := audit.Record(ctx, tx, audit.Event{
			Action: "auth.user_updated", ActorID: optionalActorID(params.ActorID),
			ScopeType: audit.ScopeSystem, Origin: normalizeOrigin(origin), IPAddress: params.IPAddress,
			Metadata: metadata, CreatedAt: now,
		}); err != nil {
			return model.User{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.User{}, fmt.Errorf("commit user role update: %w", err)
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+selectUserColumns()+` FROM users WHERE id = ?`, params.UserID)
	updated, err := scanUserRow(row)
	if err != nil {
		return model.User{}, fmt.Errorf("load updated user: %w", err)
	}
	return updated, nil
}
