package service

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
)

// ServerSettingsView is the admin settings state returned by the HTTP API.
type ServerSettingsView struct {
	Revision *string
	Settings serverconfig.Settings
	HasLogo  bool
	Text     string
}

func serverSettingsView(snapshot serverconfig.Snapshot) (ServerSettingsView, error) {
	text, err := snapshot.Text()
	if err != nil {
		return ServerSettingsView{}, model.NewError("storage_failed", "render server settings failed")
	}
	return ServerSettingsView{
		Revision: snapshot.Revision,
		Settings: snapshot.Settings,
		HasLogo:  snapshot.HasLogo(),
		Text:     text,
	}, nil
}

func mapAdminSettingsValidationError(err error) error {
	if err == nil {
		return nil
	}
	if model.Code(err) != "invalid_request" {
		return err
	}
	var domainErr *model.Error
	if !errors.As(err, &domainErr) {
		return err
	}
	field, _ := domainErr.Details["field"].(string)
	if field == "" {
		field = "settings"
	}
	reason := domainErr.Message
	return model.NewErrorWithDetails("invalid_settings", reason, map[string]any{
		"field": field, "reason": reason,
	})
}

func (s *Service) recordAdminSettingsAudit(ctx context.Context, actor model.User, action string, changes map[string]serverconfig.KeyChange, meta RequestMeta) error {
	if changes == nil {
		changes = map[string]serverconfig.KeyChange{}
	}
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverconfig.SaveCommitTimeout)
	defer cancel()
	if err := s.store.RecordAuditEvent(auditCtx, audit.Event{
		Action:    action,
		ActorID:   audit.Ptr(actor.ID),
		ScopeType: audit.ScopeSystem,
		Origin:    origin,
		IPAddress: meta.IPAddress,
		Metadata: map[string]any{
			"userId": actor.ID, "username": actor.Username, "changes": changes,
		},
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		return model.NewError("storage_failed", "record server settings audit failed")
	}
	return nil
}

// GetAdminSettings returns the current admin settings state.
func (s *Service) GetAdminSettings(ctx context.Context, actor model.User) (ServerSettingsView, error) {
	if !actor.IsInstanceAdmin {
		return ServerSettingsView{}, model.ErrForbidden
	}
	return serverSettingsView(s.ServerSettingsSnapshot())
}

// UpdateAdminSettings validates and saves complete server settings without
// touching the logo, returning the updated admin state.
func (s *Service) UpdateAdminSettings(ctx context.Context, actor model.User, expectedRevision *string, settings serverconfig.Settings, meta RequestMeta) (ServerSettingsView, error) {
	if !actor.IsInstanceAdmin {
		return ServerSettingsView{}, model.ErrForbidden
	}
	if s.serverConfig == nil {
		return ServerSettingsView{}, model.NewError("storage_failed", "server settings are not configured")
	}
	// The admin settings request does not carry the tasks section; preserve
	// task schedules across settings saves.
	settings.Tasks = s.serverConfig.Settings().Tasks
	result, err := s.serverConfig.UpdateSettings(ctx, actor, expectedRevision, settings)
	if err != nil {
		return ServerSettingsView{}, mapAdminSettingsValidationError(err)
	}
	if result.Changed {
		if err := s.recordAdminSettingsAudit(ctx, actor, "server.settings_updated", result.Changes, meta); err != nil {
			return ServerSettingsView{}, err
		}
	}
	return serverSettingsView(result.Snapshot)
}

// UpdateAdminLogo validates and saves a new logo without changing settings.
func (s *Service) UpdateAdminLogo(ctx context.Context, actor model.User, expectedRevision *string, logoBase64 string, meta RequestMeta) (ServerSettingsView, error) {
	if !actor.IsInstanceAdmin {
		return ServerSettingsView{}, model.ErrForbidden
	}
	if s.serverConfig == nil {
		return ServerSettingsView{}, model.NewError("storage_failed", "server settings are not configured")
	}
	trimmed := strings.TrimSpace(logoBase64)
	if trimmed == "" {
		return ServerSettingsView{}, setupFieldError("company.logo_base64", serverconfig.LogoValidationMessage)
	}
	decoded, err := base64.StdEncoding.DecodeString(trimmed)
	if err != nil || len(decoded) == 0 || len(decoded) > serverconfig.MaxLogoBytes {
		return ServerSettingsView{}, setupFieldError("company.logo_base64", serverconfig.LogoValidationMessage)
	}
	if _, _, err := serverconfig.ValidateLogo(decoded); err != nil {
		return ServerSettingsView{}, setupFieldError("company.logo_base64", serverconfig.LogoValidationMessage)
	}
	result, err := s.serverConfig.UpdateLogo(ctx, actor, expectedRevision, decoded)
	if err != nil {
		if model.Code(err) == "invalid_request" {
			var domainErr *model.Error
			if errors.As(err, &domainErr) {
				if field, _ := domainErr.Details["field"].(string); field == "company.logo" {
					return ServerSettingsView{}, setupFieldError("company.logo_base64", domainErr.Message)
				}
			}
		}
		return ServerSettingsView{}, err
	}
	if result.Changed {
		if err := s.recordAdminSettingsAudit(ctx, actor, "server.logo_updated", result.Changes, meta); err != nil {
			return ServerSettingsView{}, err
		}
	}
	return serverSettingsView(result.Snapshot)
}

// DeleteAdminLogo removes the logo without changing settings.
func (s *Service) DeleteAdminLogo(ctx context.Context, actor model.User, expectedRevision *string, meta RequestMeta) (ServerSettingsView, error) {
	if !actor.IsInstanceAdmin {
		return ServerSettingsView{}, model.ErrForbidden
	}
	if s.serverConfig == nil {
		return ServerSettingsView{}, model.NewError("storage_failed", "server settings are not configured")
	}
	result, err := s.serverConfig.DeleteLogo(ctx, actor, expectedRevision)
	if err != nil {
		return ServerSettingsView{}, mapAdminSettingsValidationError(err)
	}
	if result.Changed {
		if err := s.recordAdminSettingsAudit(ctx, actor, "server.logo_deleted", result.Changes, meta); err != nil {
			return ServerSettingsView{}, err
		}
	}
	return serverSettingsView(result.Snapshot)
}
