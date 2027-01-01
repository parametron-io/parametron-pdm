package service

import (
	"context"
	"strings"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/store"
)

func (s *Service) serverDefaults() serverconfig.Defaults {
	if s.serverConfig != nil {
		return s.serverConfig.Settings().Defaults
	}
	return serverconfig.BuiltinSettings().Defaults
}

func cloneInt64Pointer(value *int64) *int64 {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func (s *Service) defaultProjectStorageQuotaBytes() *int64 {
	limit := s.serverDefaults().Project.StorageLimitGB
	if limit.Value == nil {
		return nil
	}
	bytes := *limit.Value * serverconfig.BytesPerGB
	return &bytes
}

func (s *Service) defaultUserRole() model.Role {
	return s.serverDefaults().User.Role
}

func (s *Service) defaultMinPasswordLength() int {
	if value := s.serverDefaults().User.MinPasswordLength; value != nil {
		return *value
	}
	return serverconfig.DefaultMinPasswordLength
}

func (s *Service) defaultChangeTemporaryPassword() bool {
	if value := s.serverDefaults().User.ChangeTemporaryPassword; value != nil {
		return *value
	}
	return serverconfig.DefaultChangeTemporaryPassword
}

func enforceRepositoryFileLimit(repo model.Repository, path string, sizeBytes int64) error {
	if repo.IsConfigRepo || repo.MaxFileBytes == nil {
		return nil
	}
	if sizeBytes > *repo.MaxFileBytes {
		return model.NewErrorWithDetails("file_too_large", "file exceeds repository maximum file size", map[string]any{
			"path": path, "size_bytes": sizeBytes, "limit_bytes": *repo.MaxFileBytes,
		})
	}
	return nil
}

func (s *Service) defaultMaxFileBytes() *int64 {
	limit := s.serverDefaults().Repository.MaxFileMB
	if limit.Value == nil {
		return nil
	}
	bytes := *limit.Value * serverconfig.BytesPerMB
	return &bytes
}

func (s *Service) defaultDeleteMergedBranch() bool {
	if value := s.serverDefaults().Repository.DeleteMergedBranch; value != nil {
		return *value
	}
	return serverconfig.DefaultDeleteMergedBranch
}

func (s *Service) sessionTTL() time.Duration {
	hours := serverconfig.DefaultSessionHours
	if value := s.serverDefaults().User.SessionHours; value != nil {
		hours = *value
	}
	return time.Duration(hours) * time.Hour
}

func effectiveProjectLimit(role model.Role, own bool, ownLimit *int64, defaultLimit *int64) (*int64, string) {
	source := "default"
	if own {
		source = "own"
	}
	if role == model.RoleAdmin {
		return nil, source
	}
	if own {
		return cloneInt64Pointer(ownLimit), source
	}
	return cloneInt64Pointer(defaultLimit), source
}

func canCreateProjects(role model.Role) bool {
	return role == model.RoleAdmin || role == model.RoleManager
}

// GetAuthMe returns the authenticated user with project-creation limit state.
func (s *Service) GetAuthMe(ctx context.Context, actor model.User) (model.AuthMe, error) {
	user := actor
	if actor.ID > 0 {
		loaded, err := s.store.GetUserByID(ctx, actor.ID)
		if err == nil {
			user = loaded
		} else if model.Code(err) != "user_not_found" {
			return model.AuthMe{}, model.NewError("storage_failed", "load authenticated user failed")
		}
	}
	if user.Role == "" {
		if user.IsInstanceAdmin {
			user.Role = model.RoleAdmin
		} else {
			user.Role = model.RoleMember
		}
	}
	owned, err := s.store.CountOwnedProjects(ctx, user.ID)
	if err != nil {
		return model.AuthMe{}, model.NewError("storage_failed", "count owned projects failed")
	}
	defaultLimit := s.serverDefaults().User.MaxProjects.Value
	limit, _ := effectiveProjectLimit(user.Role, user.ProjectLimitOwn, user.ProjectLimit, defaultLimit)
	return model.AuthMe{
		User:               user,
		CanCreateProjects:  canCreateProjects(user.Role),
		ProjectsOwned:      owned,
		ProjectLimit:       limit,
		MustChangePassword: user.MustChangePassword,
		MinPasswordLength:  s.defaultMinPasswordLength(),
	}, nil
}

// UpdateAdminUserInput carries partial admin user updates.
type UpdateAdminUserInput struct {
	Role                *string
	Username            *string
	Email               *string
	ProjectLimitSet     bool
	ProjectLimit        *int64
	ProjectLimitDefault bool
}

// UpdateAdminUser updates a user's server role and/or project limit.
func (s *Service) UpdateAdminUser(ctx context.Context, actor model.User, userID int64, input UpdateAdminUserInput, meta RequestMeta) (model.AdminUserUpdateResult, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminUserUpdateResult{}, model.ErrForbidden
	}
	if userID <= 0 {
		return model.AdminUserUpdateResult{}, model.ErrUserNotFound
	}
	if input.ProjectLimitDefault && input.ProjectLimitSet {
		return model.AdminUserUpdateResult{}, model.NewError("invalid_request", "project_limit and project_limit_default cannot be combined")
	}
	var role *model.Role
	if input.Role != nil {
		parsed, err := model.ParseRole(strings.TrimSpace(*input.Role))
		if err != nil {
			return model.AdminUserUpdateResult{}, err
		}
		role = &parsed
	}
	if input.ProjectLimitSet && input.ProjectLimit != nil && *input.ProjectLimit < 1 {
		return model.AdminUserUpdateResult{}, model.NewError("invalid_request", "project_limit must be 1 or more, or null for no limit")
	}
	var username, email *string
	if input.Username != nil {
		trimmed := strings.TrimSpace(*input.Username)
		if err := model.ValidateUsername(trimmed); err != nil {
			return model.AdminUserUpdateResult{}, err
		}
		username = &trimmed
	}
	if input.Email != nil {
		trimmed := strings.TrimSpace(*input.Email)
		if err := model.ValidateEmail(trimmed); err != nil {
			return model.AdminUserUpdateResult{}, err
		}
		email = &trimmed
	}
	if _, err := s.store.UpdateUserRoleAndLimit(ctx, store.UpdateUserRoleAndLimitParams{
		UserID:            userID,
		ActorID:           actor.ID,
		Role:              role,
		Username:          username,
		Email:             email,
		SetProjectLimit:   input.ProjectLimitSet,
		ProjectLimit:      input.ProjectLimit,
		ResetProjectLimit: input.ProjectLimitDefault,
		Origin:            meta.Origin,
		IPAddress:         meta.IPAddress,
		Now:               time.Now().UTC(),
	}); err != nil {
		return model.AdminUserUpdateResult{}, err
	}
	user, err := s.store.GetUserByID(ctx, userID)
	if err != nil {
		return model.AdminUserUpdateResult{}, err
	}
	owned, err := s.store.CountOwnedProjects(ctx, user.ID)
	if err != nil {
		return model.AdminUserUpdateResult{}, model.NewError("storage_failed", "count owned projects failed")
	}
	defaultLimit := s.serverDefaults().User.MaxProjects.Value
	limit, source := effectiveProjectLimit(user.Role, user.ProjectLimitOwn, user.ProjectLimit, defaultLimit)
	return model.AdminUserUpdateResult{
		ID:                 user.ID,
		Role:               user.Role,
		ProjectLimit:       limit,
		ProjectLimitSource: source,
		ProjectsOwned:      owned,
	}, nil
}
