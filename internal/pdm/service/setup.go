package service

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"parametron/internal/pdm/auth"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/store"
)

// ServerSetupCompanyInput carries company fields from the setup request.
type ServerSetupCompanyInput struct {
	Name       string
	TimeZone   string
	LogoBase64 string
}

// ServerSetupAdministratorInput carries administrator fields from setup.
type ServerSetupAdministratorInput struct {
	Username string
	Email    string
	Password string
}

// ServerSetupInput is the raw first-server setup finish request.
type ServerSetupInput struct {
	Company       *ServerSetupCompanyInput
	Administrator *ServerSetupAdministratorInput
	Approvals     *int
}

func setupFieldError(field, message string) error {
	return model.NewErrorWithDetails("invalid_request", message, map[string]any{"field": field})
}

func setupValidationMessage(err error) string {
	var domainErr *model.Error
	if errors.As(err, &domainErr) {
		return domainErr.Message
	}
	return "value is invalid"
}

// SetupCompleted reports whether the persistent setup-completed marker exists.
func (s *Service) SetupCompleted(ctx context.Context) (bool, error) {
	return s.store.SetupCompleted(ctx)
}

// ServerSettingsSnapshot returns the current in-memory server settings state.
func (s *Service) ServerSettingsSnapshot() serverconfig.Snapshot {
	if s.serverConfig != nil {
		return s.serverConfig.Snapshot()
	}
	return serverconfig.Snapshot{Settings: serverconfig.BuiltinSettings()}
}

// CompleteServerSetup validates and finishes first-server setup. Only one
// finish runs at a time and it checks the setup marker before writing anything.
func (s *Service) CompleteServerSetup(ctx context.Context, input ServerSetupInput, meta RequestMeta) (model.UserSession, error) {
	s.setupFinishMu.Lock()
	defer s.setupFinishMu.Unlock()

	completed, err := s.store.SetupCompleted(ctx)
	if err != nil {
		return model.UserSession{}, model.NewError("storage_failed", "read setup marker failed")
	}
	if completed {
		return model.UserSession{}, model.NewError("setup_already_done", "setup is already completed")
	}

	if input.Company == nil {
		return model.UserSession{}, setupFieldError("company.name", "company.name is required")
	}
	approvals := 0
	if input.Approvals != nil {
		approvals = *input.Approvals
	}
	normalized, err := serverconfig.ValidateSettings(serverconfig.Settings{
		Company:  &serverconfig.Company{Name: input.Company.Name, TimeZone: input.Company.TimeZone},
		Defaults: serverconfig.Defaults{Project: serverconfig.ProjectDefaults{Approvals: 0}},
	})
	if err != nil {
		var domainErr *model.Error
		field := "company.name"
		message := setupValidationMessage(err)
		if errors.As(err, &domainErr) {
			if raw, ok := domainErr.Details["field"].(string); ok && raw != "" {
				field = raw
			}
		}
		return model.UserSession{}, setupFieldError(field, message)
	}
	var logoBytes []byte
	if trimmed := strings.TrimSpace(input.Company.LogoBase64); trimmed != "" {
		decoded, decodeErr := base64.StdEncoding.DecodeString(trimmed)
		if decodeErr != nil || len(decoded) == 0 || len(decoded) > serverconfig.MaxLogoBytes {
			return model.UserSession{}, setupFieldError("company.logo_base64", serverconfig.LogoValidationMessage)
		}
		if _, _, validateErr := serverconfig.ValidateLogo(decoded); validateErr != nil {
			return model.UserSession{}, setupFieldError("company.logo_base64", serverconfig.LogoValidationMessage)
		}
		logoBytes = decoded
	}
	if input.Administrator == nil {
		return model.UserSession{}, setupFieldError("administrator.username", "administrator.username is required")
	}
	username := strings.TrimSpace(input.Administrator.Username)
	email := strings.TrimSpace(input.Administrator.Email)
	password := input.Administrator.Password
	if err := model.ValidateUsername(username); err != nil {
		return model.UserSession{}, setupFieldError("administrator.username", setupValidationMessage(err))
	}
	if err := model.ValidateEmail(email); err != nil {
		return model.UserSession{}, setupFieldError("administrator.email", setupValidationMessage(err))
	}
	if err := model.ValidatePasswordWithMinLength(password, s.defaultMinPasswordLength()); err != nil {
		return model.UserSession{}, setupFieldError("administrator.password", setupValidationMessage(err))
	}
	if input.Approvals == nil {
		return model.UserSession{}, setupFieldError("approvals", "approvals is required")
	}
	if approvals != 0 && approvals != 1 {
		return model.UserSession{}, setupFieldError("approvals", "approvals must be 0 or 1")
	}
	normalized.Defaults.Project.Approvals = approvals

	conflictField, err := s.store.UserConflictField(ctx, username, email)
	if err != nil {
		return model.UserSession{}, model.NewError("storage_failed", "check existing users failed")
	}
	if conflictField != "" {
		return model.UserSession{}, model.NewErrorWithDetails("user_exists", "username or email already exists", map[string]any{"field": conflictField})
	}

	if s.serverConfig == nil {
		return model.UserSession{}, model.NewError("storage_failed", "server settings are not configured")
	}
	if err := s.serverConfig.Save(ctx, model.User{Username: username, Email: email}, normalized, logoBytes); err != nil {
		if model.Code(err) == "" {
			return model.UserSession{}, model.NewError("storage_failed", "save server settings failed")
		}
		return model.UserSession{}, err
	}

	passwordHash, err := auth.HashPassword(password)
	if err != nil {
		return model.UserSession{}, model.NewError("storage_failed", "password hashing failed")
	}
	token, tokenHash, err := auth.GenerateToken(SessionTokenPrefix)
	if err != nil {
		return model.UserSession{}, model.NewError("storage_failed", "session token generation failed")
	}
	now := time.Now().UTC()
	sessionHours := serverconfig.DefaultSessionHours
	if normalized.Defaults.User.SessionHours != nil {
		sessionHours = *normalized.Defaults.User.SessionHours
	}
	expiresAt := now.Add(time.Duration(sessionHours) * time.Hour)
	origin := meta.Origin
	user, err := s.store.CompleteInitialSetup(ctx, store.CompleteInitialSetupParams{
		Username:     username,
		Email:        email,
		PasswordHash: passwordHash,
		TokenHash:    tokenHash,
		ExpiresAt:    expiresAt,
		UserAgent:    meta.UserAgent,
		IPAddress:    meta.IPAddress,
		Origin:       origin,
		CompanyName:  normalized.Company.Name,
		Now:          now,
	})
	if err != nil {
		if model.Code(err) == "" {
			return model.UserSession{}, wrapAuthStorageError(err)
		}
		return model.UserSession{}, err
	}
	return model.UserSession{
		Token:     token,
		TokenType: "Bearer",
		ExpiresAt: formatAuthTime(expiresAt),
		User:      user,
	}, nil
}
