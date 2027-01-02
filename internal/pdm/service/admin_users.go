package service

import (
	"context"
	"crypto/subtle"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/auth"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

// ChangePasswordInput is the self-service password change request.
type ChangePasswordInput struct {
	CurrentPassword string `json:"current_password"`
	NewPassword     string `json:"new_password"`
}

// AdminCreateUserResult is returned by POST /api/v1/admin/users.
type AdminCreateUserResult struct {
	ID                 int64      `json:"id"`
	Username           string     `json:"username"`
	User               model.User `json:"user"`
	Email              string     `json:"email"`
	MustChangePassword bool       `json:"must_change_password"`
}

// AdminSetPasswordInput is the admin temporary password reset request.
type AdminSetPasswordInput struct {
	Password      string `json:"password"`
	SendEmail     bool   `json:"send_email,omitempty"`
	ServerAddress string `json:"server_address,omitempty"`
}

// AdminSignOutResult is returned by POST /api/v1/admin/users/{id}/sign-out.
type AdminSignOutResult struct {
	Sessions int64 `json:"sessions"`
	Tokens   int64 `json:"tokens"`
}

func (s *Service) serverEmailConfigured() bool {
	return strings.TrimSpace(s.currentServerEmail().Host) != ""
}

func validateServerAddress(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", model.NewError("invalid_request", "server_address is required when send_email is true")
	}
	if strings.ContainsAny(trimmed, " 	\r\n") {
		return "", model.NewError("invalid_request", "server_address must contain only http or https scheme, host, and optional port")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.User != nil || parsed.Opaque != "" || parsed.RawQuery != "" || parsed.Fragment != "" ||
		(parsed.Path != "" && parsed.Path != "/") {
		return "", model.NewError("invalid_request", "server_address must contain only http or https scheme, host, and optional port")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", model.NewError("invalid_request", "server_address must use http or https")
	}
	host := parsed.Hostname()
	portText := parsed.Port()
	if host == "" || strings.HasSuffix(parsed.Host, ":") {
		return "", model.NewError("invalid_request", "server_address must include a host")
	}
	if portText != "" {
		port, err := strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			return "", model.NewError("invalid_request", "server_address port must be between 1 and 65535")
		}
		return scheme + "://" + net.JoinHostPort(host, portText), nil
	}
	return scheme + "://" + parsed.Host, nil
}

func (s *Service) ensureServerEmailForSend(serverAddress string) (string, error) {
	if !s.serverEmailConfigured() {
		return "", model.ErrEmailNotSetUp
	}
	normalized, err := validateServerAddress(serverAddress)
	if err != nil {
		return "", err
	}
	return normalized, nil
}

func (s *Service) sendServerTemporaryPasswordEmail(ctx context.Context, to, username, temporaryPassword, serverAddress string) error {
	config := s.currentServerEmail()
	if strings.TrimSpace(config.Host) == "" {
		return model.ErrEmailNotSetUp
	}
	timeout := s.notificationPolicy.SMTPTimeout
	if timeout <= 0 {
		timeout = defaultSMTPTimeout
	}
	subject := "Parametron PDM temporary password"
	body := "A temporary password was set for your Parametron PDM account.\n\n" +
		"Server: " + serverAddress + "\n" +
		"Username: " + username + "\n" +
		"Temporary password: " + temporaryPassword + "\n\n" +
		"Sign in and choose a new password.\n"
	return s.emailTransport.Send(ctx, EmailMessage{
		Host: config.Host, Port: config.Port, From: config.From, To: to,
		Username: config.Username, Password: config.Password, UseTLS: config.UseTLS,
		Subject: subject, Body: body, Timeout: timeout, RootCAs: s.smtpRootCAs,
	})
}

// ChangePassword verifies the current password, validates and changes the
// password only if the checked hash is still current, clears
// must_change_password, and ends all other sessions while keeping the current
// session. API access tokens are not affected.
func (s *Service) ChangePassword(ctx context.Context, actor model.User, input ChangePasswordInput, rawToken string, meta RequestMeta) error {
	if actor.ID <= 0 {
		return model.ErrForbidden
	}
	credentials, err := s.store.GetUserCredentialsByID(ctx, actor.ID)
	if err != nil {
		if model.Code(err) == "user_not_found" {
			return model.ErrUserNotFound
		}
		return wrapAuthStorageError(err)
	}
	if strings.EqualFold(credentials.User.Username, "admin") && credentials.PasswordHash == "" {
		return model.ErrServerAccount
	}
	now := s.authTimeNow()
	key := accountThrottleKey(actor.ID)
	reservation, blocked, retryAfter := s.loginThrottle.begin(key, now)
	if blocked {
		return tooManySignInsError(retryAfter)
	}
	verified, verifyErr := s.verifyPassword(credentials.PasswordHash, input.CurrentPassword)
	if verifyErr != nil || !verified {
		if reservation.startedWait {
			userID := actor.ID
			s.recordLoginPaused(ctx, actor.Username, &userID, meta, now)
			return tooManySignInsError(reservation.wait)
		}
		return model.ErrWrongPassword
	}
	s.loginThrottle.reset(key)
	if subtle.ConstantTimeCompare([]byte(input.CurrentPassword), []byte(input.NewPassword)) == 1 {
		return model.ErrPasswordUnchanged
	}
	if err := model.ValidatePasswordWithMinLength(input.NewPassword, s.defaultMinPasswordLength()); err != nil {
		return err
	}
	passwordHash, err := auth.HashPassword(input.NewPassword)
	if err != nil {
		return model.NewError("storage_failed", "password hashing failed")
	}
	currentHash := ""
	if strings.TrimSpace(rawToken) != "" {
		currentHash = auth.HashToken(rawToken)
	}
	if _, _, err := s.store.ChangeOwnPassword(ctx, store.ChangeOwnPasswordParams{
		UserID:               actor.ID,
		PasswordHash:         passwordHash,
		ExpectedPasswordHash: credentials.PasswordHash,
		CurrentTokenHash:     currentHash,
		Origin:               meta.Origin,
		IPAddress:            meta.IPAddress,
		Now:                  now,
	}); err != nil {
		return wrapAuthStorageError(err)
	}
	return nil
}

// CreateAdminUser creates a user and optionally sends the temporary password
// by server email. A failed email does not undo the user creation.
func (s *Service) CreateAdminUser(ctx context.Context, actor model.User, input CreateUserInput, meta RequestMeta) (AdminCreateUserResult, error) {
	if !actor.IsInstanceAdmin {
		return AdminCreateUserResult{}, model.ErrForbidden
	}
	serverAddress := ""
	if input.SendEmail {
		normalized, err := s.ensureServerEmailForSend(input.ServerAddress)
		if err != nil {
			return AdminCreateUserResult{}, err
		}
		serverAddress = normalized
	}
	if input.MustChangePassword == nil {
		defaultValue := s.defaultChangeTemporaryPassword()
		input.MustChangePassword = &defaultValue
	}
	user, err := s.CreateUser(ctx, actor, input, meta)
	if err != nil {
		return AdminCreateUserResult{}, err
	}
	emailStatus := "not_requested"
	if input.SendEmail {
		if sendErr := s.sendServerTemporaryPasswordEmail(ctx, user.Email, user.Username, input.Password, serverAddress); sendErr != nil {
			emailStatus = "failed"
		} else {
			emailStatus = "sent"
		}
	}
	return AdminCreateUserResult{ID: user.ID, Username: user.Username, User: user, Email: emailStatus, MustChangePassword: user.MustChangePassword}, nil
}

// SetAdminUserPassword sets a temporary password, revokes all target sessions
// and tokens, forces a password change, and optionally sends the temporary
// password email without undoing a failed send.
func (s *Service) SetAdminUserPassword(ctx context.Context, actor model.User, userID int64, input AdminSetPasswordInput, meta RequestMeta) (string, error) {
	if !actor.IsInstanceAdmin {
		return "", model.ErrForbidden
	}
	if userID <= 0 {
		return "", model.ErrUserNotFound
	}
	if err := model.ValidatePasswordWithMinLength(input.Password, s.defaultMinPasswordLength()); err != nil {
		return "", err
	}
	serverAddress := ""
	if input.SendEmail {
		normalized, err := s.ensureServerEmailForSend(input.ServerAddress)
		if err != nil {
			return "", err
		}
		serverAddress = normalized
	}
	passwordHash, err := auth.HashPassword(input.Password)
	if err != nil {
		return "", model.NewError("storage_failed", "password hashing failed")
	}
	if err := s.store.SetAdminUserPassword(ctx, store.SetAdminUserPasswordParams{
		UserID: userID, PasswordHash: passwordHash, ActorID: actor.ID,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	}); err != nil {
		return "", wrapAuthStorageError(err)
	}
	emailStatus := "not_requested"
	if input.SendEmail {
		target, err := s.store.GetUserByID(ctx, userID)
		if err != nil {
			emailStatus = "failed"
		} else if sendErr := s.sendServerTemporaryPasswordEmail(ctx, target.Email, target.Username, input.Password, serverAddress); sendErr != nil {
			emailStatus = "failed"
		} else {
			emailStatus = "sent"
		}
	}
	return emailStatus, nil
}

// AdminSignOutUser revokes all sessions and API tokens for one user.
func (s *Service) AdminSignOutUser(ctx context.Context, actor model.User, userID int64, meta RequestMeta) (AdminSignOutResult, error) {
	if !actor.IsInstanceAdmin {
		return AdminSignOutResult{}, model.ErrForbidden
	}
	if userID <= 0 {
		return AdminSignOutResult{}, model.ErrUserNotFound
	}
	sessions, tokens, err := s.store.RevokeUserSessionsAndTokens(ctx, store.RevokeUserSessionsParams{
		UserID: userID, ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		return AdminSignOutResult{}, wrapAuthStorageError(err)
	}
	return AdminSignOutResult{Sessions: sessions, Tokens: tokens}, nil
}

func (s *Service) applyAdminUserEffectiveLimit(summary *model.AdminUserSummary) {
	defaultLimit := s.serverDefaults().User.MaxProjects.Value
	limit, source := effectiveProjectLimit(summary.Role, summary.ProjectLimitOwn, summary.ProjectLimitRaw, defaultLimit)
	summary.ProjectLimit = limit
	summary.ProjectLimitSource = source
}

// ListAdminUsers returns admin user summaries sorted by username.
func (s *Service) ListAdminUsers(ctx context.Context, actor model.User, limit, offset int) (model.AdminUserList, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminUserList{}, model.ErrForbidden
	}
	if limit < 0 || offset < 0 || limit > 200 {
		return model.AdminUserList{}, model.NewError("invalid_request", "limit must be 0..200 and offset non-negative")
	}
	if limit == 0 {
		limit = 50
	}
	users, total, err := s.store.ListAdminUsers(ctx, limit, offset, time.Now().UTC())
	if err != nil {
		return model.AdminUserList{}, wrapAuthStorageError(err)
	}
	if users == nil {
		users = []model.AdminUserSummary{}
	}
	for i := range users {
		s.applyAdminUserEffectiveLimit(&users[i])
	}
	return model.AdminUserList{Users: users, Total: total}, nil
}

// GetAdminUserDetail returns one admin user summary plus projects and
// checked-out repositories.
func (s *Service) GetAdminUserDetail(ctx context.Context, actor model.User, userID int64) (model.AdminUserDetail, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminUserDetail{}, model.ErrForbidden
	}
	if userID <= 0 {
		return model.AdminUserDetail{}, model.ErrUserNotFound
	}
	now := time.Now().UTC()
	summary, err := s.store.GetAdminUserSummary(ctx, userID, now)
	if err != nil {
		return model.AdminUserDetail{}, wrapAuthStorageError(err)
	}
	s.applyAdminUserEffectiveLimit(&summary)
	projects, err := s.store.ListAdminUserProjects(ctx, userID)
	if err != nil {
		return model.AdminUserDetail{}, model.NewError("storage_failed", "load user projects failed")
	}
	for i := range projects {
		compiled, policyErr := s.loadCompiledPolicy(ctx, projects[i].ID)
		if policyErr != nil {
			continue
		}
		names := make(map[string]string, len(compiled.RBAC.Teams))
		for _, team := range compiled.RBAC.Teams {
			names[team.Slug] = team.Name
		}
		for j := range projects[i].Teams {
			if name := strings.TrimSpace(names[projects[i].Teams[j].Slug]); name != "" {
				projects[i].Teams[j].Name = name
			}
		}
	}
	checkedOut, err := s.store.ListAdminUserCheckedOut(ctx, userID, now)
	if err != nil {
		return model.AdminUserDetail{}, model.NewError("storage_failed", "load user checked-out repositories failed")
	}
	if projects == nil {
		projects = []model.AdminUserProject{}
	}
	if checkedOut == nil {
		checkedOut = []model.AdminUserCheckedOut{}
	}
	return model.AdminUserDetail{AdminUserSummary: summary, Projects: projects, CheckedOut: checkedOut}, nil
}
