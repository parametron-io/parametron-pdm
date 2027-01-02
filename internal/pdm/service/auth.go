package service

import (
	"context"
	"crypto/subtle"
	"errors"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/auth"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

const (
	// SessionTokenPrefix marks short-lived login session bearer tokens.
	SessionTokenPrefix = "pdp_sess_"
	// APITokenPrefix marks long-lived revocable user API tokens.
	APITokenPrefix = "pdp_api_"
	// BootstrapTokenPrefix marks rotated break-glass bootstrap credentials.
	BootstrapTokenPrefix = "pdp_boot_"

	// SessionTokenTTL is the lifetime of a login session token.
	SessionTokenTTL = 12 * time.Hour
	// APITokenDefaultTTL is used when API token issuance omits expires_at.
	APITokenDefaultTTL = 90 * 24 * time.Hour
	// APITokenMaxTTL bounds explicit API token lifetime.
	APITokenMaxTTL = 366 * 24 * time.Hour
)

// LoginInput is the credential login request.
type LoginInput struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

// CreateUserInput is an instance-admin user creation request.
type CreateUserInput struct {
	Username           string  `json:"username"`
	Email              string  `json:"email"`
	Password           string  `json:"password"`
	IsInstanceAdmin    *bool   `json:"is_instance_admin,omitempty"`
	Role               *string `json:"role,omitempty"`
	MustChangePassword *bool   `json:"must_change_password,omitempty"`
	SendEmail          bool    `json:"send_email,omitempty"`
	ServerAddress      string  `json:"server_address,omitempty"`
}

// CreateAPITokenInput is a self-service API token issue request.
type CreateAPITokenInput struct {
	Name      string `json:"name"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

func wrapAuthStorageError(err error) error {
	if err == nil {
		return nil
	}
	if model.Code(err) != "" {
		return err
	}
	return model.NewError("storage_failed", "authentication storage operation failed")
}

func (s *Service) authTimeNow() time.Time {
	if s.authNow != nil {
		return s.authNow().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) verifyPassword(encoded, password string) (bool, error) {
	if s.verifyPasswordHook != nil {
		return s.verifyPasswordHook(encoded, password)
	}
	return auth.VerifyPassword(encoded, password)
}

func accountThrottleKey(userID int64) string {
	return "user:" + strconv.FormatInt(userID, 10)
}

func unknownNameThrottleKey(identifier string) string {
	normalized := strings.ToLower(strings.TrimSpace(identifier))
	if len(normalized) > 256 {
		normalized = normalized[:256]
	}
	return "name:" + normalized
}

func (s *Service) recordLoginPaused(ctx context.Context, username string, userID *int64, meta RequestMeta, now time.Time) {
	if len(username) > 128 {
		username = username[:128]
	}
	metadata := map[string]any{"username": username}
	if userID != nil {
		metadata["userId"] = *userID
	}
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	_ = s.store.RecordAuditEvent(ctx, audit.Event{
		Action: "auth.login_paused", ScopeType: audit.ScopeSystem,
		Origin: origin, IPAddress: meta.IPAddress, Metadata: metadata, CreatedAt: now,
	})
}

func (s *Service) recordLoginFailure(ctx context.Context, username string, userID *int64, reason string, meta RequestMeta, now time.Time) {
	if len(username) > 128 {
		username = username[:128]
	}
	metadata := map[string]any{"username": username}
	if userID != nil {
		metadata["userId"] = *userID
	}
	if reason != "" {
		metadata["reason"] = reason
	}
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	_ = s.store.RecordAuditEvent(ctx, audit.Event{
		Action: "auth.login_failed", ScopeType: audit.ScopeSystem,
		Origin: origin, IPAddress: meta.IPAddress, Metadata: metadata, CreatedAt: now,
	})
}

// EnsureBootstrapCredential seeds the persisted break-glass bootstrap credential
// from server startup configuration only when no state row exists.
func (s *Service) EnsureBootstrapCredential(ctx context.Context, token string, actor model.User) error {
	if strings.TrimSpace(token) == "" {
		return model.NewError("invalid_request", "bootstrap token is required")
	}
	_, err := s.store.EnsureBootstrapCredential(ctx, auth.HashToken(token), actor.ID, audit.OriginAPI, "", time.Now().UTC())
	return wrapAuthStorageError(err)
}

// AuthenticateBootstrapToken checks a bearer token against persisted bootstrap
// credential state. configured=false means no state row exists (legacy/config
// fallback allowed); once a row exists only its non-disabled hash is accepted.
func (s *Service) AuthenticateBootstrapToken(ctx context.Context, token string) (matched bool, configured bool, err error) {
	if strings.TrimSpace(token) == "" {
		return false, false, nil
	}
	credential, found, err := s.store.GetBootstrapCredential(ctx)
	if err != nil {
		return false, false, wrapAuthStorageError(err)
	}
	if !found {
		return false, false, nil
	}
	if credential.DisabledAt != nil || strings.TrimSpace(credential.TokenHash) == "" {
		return false, true, nil
	}
	hash := auth.HashToken(token)
	return subtle.ConstantTimeCompare([]byte(hash), []byte(credential.TokenHash)) == 1, true, nil
}

// AuthenticateBearerToken resolves a non-bootstrap session or API bearer token.
func (s *Service) AuthenticateBearerToken(ctx context.Context, token string) (model.User, bool, error) {
	if strings.TrimSpace(token) == "" {
		return model.User{}, false, nil
	}
	now := time.Now().UTC()
	hash := auth.HashToken(token)
	user, _, err := s.store.AuthenticateSession(ctx, hash, now)
	if err == nil {
		return user, true, nil
	}
	if model.Code(err) != "not_found" {
		return model.User{}, false, wrapAuthStorageError(err)
	}
	user, _, err = s.store.AuthenticateAPIToken(ctx, hash, now)
	if err == nil {
		return user, true, nil
	}
	if model.Code(err) != "not_found" {
		return model.User{}, false, wrapAuthStorageError(err)
	}
	return model.User{}, false, nil
}

// Login verifies username/email and password and issues a short-lived session
// bearer token stored hashed at rest. Failed attempts for one account are
// counted in memory (username and email share a counter; unknown names use the
// typed text case-insensitively) and the fifth failure starts a short wait.
func (s *Service) Login(ctx context.Context, input LoginInput, meta RequestMeta) (model.UserSession, error) {
	identifier := strings.TrimSpace(input.Username)
	if identifier == "" || input.Password == "" {
		return model.UserSession{}, model.NewError("invalid_request", "username and password are required")
	}
	now := s.authTimeNow()
	credentials, lookupErr := s.store.GetUserCredentialsByIdentifier(ctx, identifier)
	if lookupErr != nil && model.Code(lookupErr) != "user_not_found" {
		return model.UserSession{}, wrapAuthStorageError(lookupErr)
	}
	found := lookupErr == nil
	key := unknownNameThrottleKey(identifier)
	var userID *int64
	if found {
		id := credentials.User.ID
		userID = &id
		key = accountThrottleKey(id)
	}
	reservation, blocked, retryAfter := s.loginThrottle.begin(key, now)
	if blocked {
		return model.UserSession{}, tooManySignInsError(retryAfter)
	}
	failure := func(reason string) error {
		s.recordLoginFailure(ctx, identifier, userID, reason, meta, now)
		if reservation.startedWait {
			s.recordLoginPaused(ctx, identifier, userID, meta, now)
			return tooManySignInsError(reservation.wait)
		}
		return model.ErrInvalidCredentials
	}
	if !found {
		auth.DummyVerify(input.Password)
		return model.UserSession{}, failure("unknown_user")
	}
	if credentials.User.Disabled {
		auth.DummyVerify(input.Password)
		return model.UserSession{}, failure("disabled")
	}
	verified, verifyErr := s.verifyPassword(credentials.PasswordHash, input.Password)
	if verifyErr != nil || !verified {
		return model.UserSession{}, failure("invalid_password")
	}
	s.loginThrottle.reset(key)
	token, tokenHash, err := auth.GenerateToken(SessionTokenPrefix)
	if err != nil {
		return model.UserSession{}, model.NewError("storage_failed", "session token generation failed")
	}
	expiresAt := now.Add(s.sessionTTL())
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	if _, err := s.store.CreateSession(ctx, store.CreateSessionParams{
		UserID: credentials.User.ID, Username: credentials.User.Username,
		ExpectedPasswordHash: credentials.PasswordHash,
		TokenHash:            tokenHash, ExpiresAt: expiresAt, UserAgent: meta.UserAgent,
		IPAddress: meta.IPAddress, Origin: origin, Now: now,
	}); err != nil {
		return model.UserSession{}, wrapAuthStorageError(err)
	}
	return model.UserSession{
		Token: token, TokenType: "Bearer", ExpiresAt: formatAuthTime(expiresAt), User: credentials.User,
		MustChangePassword: credentials.User.MustChangePassword,
		MinPasswordLength:  s.defaultMinPasswordLength(),
	}, nil
}

// Logout revokes the bearer session or API token used for the current request.
func (s *Service) Logout(ctx context.Context, actor model.User, rawToken string, meta RequestMeta) (bool, error) {
	if strings.TrimSpace(rawToken) == "" {
		return false, nil
	}
	now := time.Now().UTC()
	hash := auth.HashToken(rawToken)
	revoked, err := s.store.RevokeSessionByTokenHash(ctx, hash, actor.ID, meta.Origin, meta.IPAddress, now)
	if err != nil {
		return false, wrapAuthStorageError(err)
	}
	if revoked {
		return true, nil
	}
	revoked, err = s.store.RevokeAPITokenByHash(ctx, hash, actor.ID, meta.Origin, meta.IPAddress, now)
	if err != nil {
		return false, wrapAuthStorageError(err)
	}
	return revoked, nil
}

// CreateUser creates a login-capable local user account. Requires active
// instance admin authorization; password material is hashed and never returned.
func (s *Service) CreateUser(ctx context.Context, actor model.User, input CreateUserInput, meta RequestMeta) (model.User, error) {
	if !actor.IsInstanceAdmin {
		return model.User{}, model.ErrForbidden
	}
	username := strings.TrimSpace(input.Username)
	email := strings.TrimSpace(input.Email)
	if err := model.ValidateUsername(username); err != nil {
		return model.User{}, err
	}
	if err := model.ValidateEmail(email); err != nil {
		return model.User{}, err
	}
	if err := model.ValidatePasswordWithMinLength(input.Password, s.defaultMinPasswordLength()); err != nil {
		return model.User{}, err
	}
	role := s.defaultUserRole()
	roleProvided := false
	if input.Role != nil {
		parsed, err := model.ParseRole(strings.TrimSpace(*input.Role))
		if err != nil {
			return model.User{}, err
		}
		role = parsed
		roleProvided = true
	}
	if input.IsInstanceAdmin != nil {
		if roleProvided {
			if *input.IsInstanceAdmin != (role == model.RoleAdmin) {
				return model.User{}, model.NewError("invalid_request", "role and is_instance_admin must agree")
			}
		} else if *input.IsInstanceAdmin {
			role = model.RoleAdmin
		}
	}
	isInstanceAdmin := role == model.RoleAdmin
	mustChangePassword := s.defaultChangeTemporaryPassword()
	if input.MustChangePassword != nil {
		mustChangePassword = *input.MustChangePassword
	}
	passwordHash, err := auth.HashPassword(input.Password)
	if err != nil {
		return model.User{}, model.NewError("storage_failed", "password hashing failed")
	}
	now := time.Now().UTC()
	user, err := s.store.CreateUserAccount(ctx, store.CreateUserAccountParams{
		Username: username, Email: email, PasswordHash: passwordHash,
		IsInstanceAdmin: isInstanceAdmin, Role: role, MustChangePassword: mustChangePassword,
		ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		return model.User{}, wrapAuthStorageError(err)
	}
	return user, nil
}

// ListUsers returns bounded user administration records; instance admin only.
func (s *Service) ListUsers(ctx context.Context, actor model.User, limit, offset int) (model.UserList, error) {
	if !actor.IsInstanceAdmin {
		return model.UserList{}, model.ErrForbidden
	}
	if limit < 0 || offset < 0 || limit > 200 {
		return model.UserList{}, model.NewError("invalid_request", "limit must be 0..200 and offset non-negative")
	}
	if limit == 0 {
		limit = 50
	}
	users, total, err := s.store.ListUsers(ctx, limit, offset)
	if err != nil {
		return model.UserList{}, wrapAuthStorageError(err)
	}
	if users == nil {
		users = []model.User{}
	}
	return model.UserList{Users: users, Total: total, Limit: limit, Offset: offset}, nil
}

// GetUser returns one user record to an instance admin or the user themselves.
func (s *Service) GetUser(ctx context.Context, actor model.User, userID int64) (model.User, error) {
	if userID <= 0 {
		return model.User{}, model.ErrUserNotFound
	}
	if !actor.IsInstanceAdmin && actor.ID != userID {
		return model.User{}, model.ErrForbidden
	}
	user, err := s.store.GetUserByID(ctx, userID)
	if err != nil {
		return model.User{}, wrapAuthStorageError(err)
	}
	return user, nil
}

// SetUserDisabled disables or enables a user account (instance admin only).
func (s *Service) SetUserDisabled(ctx context.Context, actor model.User, userID int64, disabled bool, meta RequestMeta) (model.User, error) {
	return s.SetUserDisabledWithReleaseLocks(ctx, actor, userID, disabled, false, meta)
}

// SetUserDisabledWithReleaseLocks disables or enables a user; when disabling
// with releaseLocks, all locks owned by the user are released in the same
// transaction.
func (s *Service) SetUserDisabledWithReleaseLocks(ctx context.Context, actor model.User, userID int64, disabled, releaseLocks bool, meta RequestMeta) (model.User, error) {
	if !actor.IsInstanceAdmin {
		return model.User{}, model.ErrForbidden
	}
	now := time.Now().UTC()
	user, err := s.store.SetUserDisabled(ctx, store.SetUserDisabledParams{
		UserID: userID, Disabled: disabled, ReleaseLocks: releaseLocks, ActorID: actor.ID,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		return model.User{}, wrapAuthStorageError(err)
	}
	return user, nil
}

// ListProjectUsers returns the project owner and concrete team members to
// visible project members/admins for Studio team management lookup.
func (s *Service) ListProjectUsers(ctx context.Context, actor model.User, projectSlug string) (model.ProjectUsers, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return model.ProjectUsers{}, err
	}
	if !access.Visible || !(access.Admin || access.Member) {
		return model.ProjectUsers{}, model.ErrForbidden
	}
	users, err := s.store.ListProjectUsers(ctx, project.ID)
	if err != nil {
		return model.ProjectUsers{}, wrapAuthStorageError(err)
	}
	if users == nil {
		users = []model.User{}
	}
	return model.ProjectUsers{ProjectSlug: project.Slug, Users: users}, nil
}

// IssueAPIToken creates a revocable API token for the authenticated user,
// returning the raw token once and persisting only metadata + token hash.
func (s *Service) IssueAPIToken(ctx context.Context, actor model.User, input CreateAPITokenInput, meta RequestMeta) (model.IssuedAPIToken, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" || len(name) > 128 || strings.ContainsAny(name, "\r\n\t\x00") {
		return model.IssuedAPIToken{}, model.NewError("invalid_request", "API token name must be 1..128 printable characters")
	}
	now := time.Now().UTC()
	expiresAt := now.Add(APITokenDefaultTTL)
	if strings.TrimSpace(input.ExpiresAt) != "" {
		parsed, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(input.ExpiresAt))
		if err != nil {
			parsed, err = time.Parse(time.RFC3339, strings.TrimSpace(input.ExpiresAt))
		}
		if err != nil {
			return model.IssuedAPIToken{}, model.NewError("invalid_request", "expires_at must be an RFC3339 timestamp")
		}
		if !parsed.After(now) {
			return model.IssuedAPIToken{}, model.NewError("invalid_request", "expires_at must be in the future")
		}
		if parsed.After(now.Add(APITokenMaxTTL)) {
			return model.IssuedAPIToken{}, model.NewErrorWithDetails("invalid_request", "expires_at exceeds maximum API token lifetime", map[string]any{"maxDays": 366})
		}
		expiresAt = parsed.UTC()
	}
	token, tokenHash, err := auth.GenerateToken(APITokenPrefix)
	if err != nil {
		return model.IssuedAPIToken{}, model.NewError("storage_failed", "API token generation failed")
	}
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	record, err := s.store.CreateAPIToken(ctx, store.CreateAPITokenParams{
		UserID: actor.ID, Name: name, Prefix: auth.TokenPrefix(token), TokenHash: tokenHash,
		ExpiresAt: &expiresAt, ActorID: actor.ID, Origin: origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		return model.IssuedAPIToken{}, wrapAuthStorageError(err)
	}
	return model.IssuedAPIToken{Token: token, APIToken: record}, nil
}

// ListAPITokens lists the authenticated user's API token metadata.
func (s *Service) ListAPITokens(ctx context.Context, actor model.User) ([]model.APIToken, error) {
	tokens, err := s.store.ListAPITokens(ctx, actor.ID)
	if err != nil {
		return nil, wrapAuthStorageError(err)
	}
	if tokens == nil {
		tokens = []model.APIToken{}
	}
	return tokens, nil
}

// RevokeAPIToken revokes one of the authenticated user's API tokens.
func (s *Service) RevokeAPIToken(ctx context.Context, actor model.User, tokenID int64, meta RequestMeta) (model.APIToken, error) {
	if tokenID <= 0 {
		return model.APIToken{}, model.ErrAPITokenNotFound
	}
	now := time.Now().UTC()
	token, err := s.store.RevokeAPIToken(ctx, actor.ID, tokenID, actor.ID, meta.Origin, meta.IPAddress, now)
	if err != nil {
		if errors.Is(err, model.ErrAPITokenNotFound) {
			return model.APIToken{}, model.ErrAPITokenNotFound
		}
		return model.APIToken{}, wrapAuthStorageError(err)
	}
	return token, nil
}

// RotateBootstrapToken issues a new one-time break-glass bootstrap token and
// clears disabled state. Requires an active instance admin actor.
func (s *Service) RotateBootstrapToken(ctx context.Context, actor model.User, meta RequestMeta) (model.BootstrapTokenResult, error) {
	if !actor.IsInstanceAdmin {
		return model.BootstrapTokenResult{}, model.ErrForbidden
	}
	token, tokenHash, err := auth.GenerateToken(BootstrapTokenPrefix)
	if err != nil {
		return model.BootstrapTokenResult{}, model.NewError("storage_failed", "bootstrap token generation failed")
	}
	now := time.Now().UTC()
	rotatedAt, err := s.store.RotateBootstrapCredential(ctx, tokenHash, actor.ID, meta.Origin, meta.IPAddress, now)
	if err != nil {
		return model.BootstrapTokenResult{}, wrapAuthStorageError(err)
	}
	return model.BootstrapTokenResult{
		BootstrapToken: token, TokenType: "Bearer", RotatedAt: rotatedAt, RotatedBy: actor.ID,
	}, nil
}

// DisableBootstrapToken disables break-glass bootstrap authentication.
func (s *Service) DisableBootstrapToken(ctx context.Context, actor model.User, meta RequestMeta) (model.BootstrapStatus, error) {
	if !actor.IsInstanceAdmin {
		return model.BootstrapStatus{}, model.ErrForbidden
	}
	now := time.Now().UTC()
	disabledAt, err := s.store.DisableBootstrapCredential(ctx, actor.ID, meta.Origin, meta.IPAddress, now)
	if err != nil {
		return model.BootstrapStatus{}, wrapAuthStorageError(err)
	}
	return model.BootstrapStatus{Disabled: true, UpdatedAt: disabledAt}, nil
}

func formatAuthTime(value time.Time) string {
	return value.UTC().Format(time.RFC3339Nano)
}
