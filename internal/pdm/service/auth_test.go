package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/auth"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func authJSON(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(data)
}

func TestUserAdministrationLoginSessionsAndAPITokens(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	alice, err := fx.service.CreateUser(ctx, fx.user, service.CreateUserInput{
		Username: "alice", Email: "alice@example.test", Password: "correct-horse-battery",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if alice.ID == 0 || alice.Username != "alice" || alice.Email != "alice@example.test" ||
		alice.IsInstanceAdmin || alice.Disabled {
		t.Fatalf("unexpected created user: %+v", alice)
	}
	if strings.Contains(authJSON(t, alice), "password") || strings.Contains(authJSON(t, alice), "correct-horse") {
		t.Fatalf("user response leaked password material: %s", authJSON(t, alice))
	}
	var storedHash, createdAudit string
	if err := fx.db.QueryRowContext(ctx, `SELECT password_hash FROM users WHERE id = ?`, alice.ID).Scan(&storedHash); err != nil {
		t.Fatalf("load password hash: %v", err)
	}
	if storedHash == "correct-horse-battery" || !strings.HasPrefix(storedHash, "pbkdf2-sha256$") {
		t.Fatalf("password is not hashed: %q", storedHash)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'auth.user_created' ORDER BY id DESC LIMIT 1`).Scan(&createdAudit); err != nil {
		t.Fatalf("load user created audit: %v", err)
	}
	if strings.Contains(createdAudit, "correct-horse") || strings.Contains(createdAudit, "pbkdf2-sha256") || strings.Contains(createdAudit, storedHash) {
		t.Fatalf("user audit leaked password material: %s", createdAudit)
	}
	// Validation and duplicate errors.
	for _, tc := range []struct {
		input service.CreateUserInput
		code  string
	}{
		{service.CreateUserInput{Username: "alice", Email: "other@example.test", Password: "password-123"}, "user_exists"},
		{service.CreateUserInput{Username: "Bad Name", Email: "x@example.test", Password: "password-123"}, "invalid_username"},
		{service.CreateUserInput{Username: "bob", Email: "not-an-email", Password: "password-123"}, "invalid_email"},
		{service.CreateUserInput{Username: "bob", Email: "bob@example.test", Password: "short"}, "invalid_password"},
	} {
		if _, err := fx.service.CreateUser(ctx, fx.user, tc.input, apiMeta()); model.Code(err) != tc.code {
			t.Fatalf("CreateUser(%+v) code = %q want %q", tc.input, model.Code(err), tc.code)
		}
	}

	// Login, session authentication, invalid credentials, logout.
	session, err := fx.service.Login(ctx, service.LoginInput{Username: "alice", Password: "correct-horse-battery"}, apiMeta())
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	if !strings.HasPrefix(session.Token, service.SessionTokenPrefix) || session.TokenType != "Bearer" ||
		session.User.ID != alice.ID || session.ExpiresAt == "" {
		t.Fatalf("unexpected session: %+v", session)
	}
	if strings.Contains(authJSON(t, session), "correct-horse") || strings.Contains(authJSON(t, session), storedHash) {
		t.Fatalf("session response leaked password material: %s", authJSON(t, session))
	}
	// Login also accepts email as identifier.
	byEmail, err := fx.service.Login(ctx, service.LoginInput{Username: "alice@example.test", Password: "correct-horse-battery"}, apiMeta())
	if err != nil || byEmail.User.ID != alice.ID || byEmail.Token == session.Token {
		t.Fatalf("email login = %+v err=%v", byEmail, err)
	}
	authenticated, ok, err := fx.service.AuthenticateBearerToken(ctx, session.Token)
	if err != nil || !ok || authenticated.ID != alice.ID {
		t.Fatalf("AuthenticateBearerToken(session) = %+v ok=%v err=%v", authenticated, ok, err)
	}
	if _, ok, err := fx.service.AuthenticateBearerToken(ctx, "pdp_sess_invalid"); err != nil || ok {
		t.Fatalf("invalid session authenticated: ok=%v err=%v", ok, err)
	}
	if _, err := fx.service.Login(ctx, service.LoginInput{Username: "alice", Password: "wrong-password"}, apiMeta()); model.Code(err) != "invalid_credentials" {
		t.Fatalf("wrong password code = %q", model.Code(err))
	}
	if _, err := fx.service.Login(ctx, service.LoginInput{Username: "missing-user", Password: "wrong-password"}, apiMeta()); model.Code(err) != "invalid_credentials" {
		t.Fatalf("unknown user code = %q", model.Code(err))
	}
	var sessionHash string
	if err := fx.db.QueryRowContext(ctx, `SELECT token_hash FROM user_sessions WHERE user_id = ? AND token_hash = ?`, alice.ID, auth.HashToken(session.Token)).Scan(&sessionHash); err != nil {
		t.Fatalf("load session row: %v", err)
	}
	if sessionHash == session.Token || sessionHash != auth.HashToken(session.Token) {
		t.Fatalf("session token not stored hashed")
	}
	revoked, err := fx.service.Logout(ctx, authenticated, session.Token, apiMeta())
	if err != nil || !revoked {
		t.Fatalf("Logout = %v err=%v", revoked, err)
	}
	if _, ok, err := fx.service.AuthenticateBearerToken(ctx, session.Token); err != nil || ok {
		t.Fatalf("revoked session authenticated: ok=%v err=%v", ok, err)
	}
	if revokedAgain, err := fx.service.Logout(ctx, authenticated, session.Token, apiMeta()); err != nil || revokedAgain {
		t.Fatalf("second Logout = %v err=%v", revokedAgain, err)
	}

	// API token issue/list/revoke/expiry.
	apiToken, err := fx.service.IssueAPIToken(ctx, alice, service.CreateAPITokenInput{Name: "studio-local"}, apiMeta())
	if err != nil {
		t.Fatalf("IssueAPIToken: %v", err)
	}
	if !strings.HasPrefix(apiToken.Token, service.APITokenPrefix) || apiToken.ID == 0 ||
		apiToken.UserID != alice.ID || apiToken.Name != "studio-local" || apiToken.Prefix == "" ||
		apiToken.ExpiresAt == nil || apiToken.RevokedAt != nil {
		t.Fatalf("unexpected API token: %+v", apiToken)
	}
	if apiToken.Prefix == apiToken.Token || strings.Contains(authJSON(t, apiToken.APIToken), apiToken.Token) {
		t.Fatalf("API token list metadata leaked raw token: %s", authJSON(t, apiToken))
	}
	authenticated, ok, err = fx.service.AuthenticateBearerToken(ctx, apiToken.Token)
	if err != nil || !ok || authenticated.ID != alice.ID {
		t.Fatalf("AuthenticateBearerToken(api) = %+v ok=%v err=%v", authenticated, ok, err)
	}
	listed, err := fx.service.ListAPITokens(ctx, alice)
	if err != nil || len(listed) != 1 || listed[0].ID != apiToken.ID || listed[0].Prefix != apiToken.Prefix {
		t.Fatalf("ListAPITokens = %+v err=%v", listed, err)
	}
	if _, err := fx.service.IssueAPIToken(ctx, alice, service.CreateAPITokenInput{Name: "bad", ExpiresAt: time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("past expiry code = %q", model.Code(err))
	}
	if _, err := fx.service.IssueAPIToken(ctx, alice, service.CreateAPITokenInput{Name: "bad", ExpiresAt: time.Now().UTC().Add(400 * 24 * time.Hour).Format(time.RFC3339)}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("overlong expiry code = %q", model.Code(err))
	}
	// Expired token rejection.
	if _, err := fx.db.ExecContext(ctx, `UPDATE user_api_tokens SET expires_at = ? WHERE id = ?`, time.Now().UTC().Add(-time.Minute).Format(time.RFC3339Nano), apiToken.ID); err != nil {
		t.Fatalf("expire api token: %v", err)
	}
	if _, ok, err := fx.service.AuthenticateBearerToken(ctx, apiToken.Token); err != nil || ok {
		t.Fatalf("expired API token authenticated: ok=%v err=%v", ok, err)
	}
	revokedToken, err := fx.service.RevokeAPIToken(ctx, alice, apiToken.ID, apiMeta())
	if err != nil || revokedToken.RevokedAt == nil {
		t.Fatalf("RevokeAPIToken = %+v err=%v", revokedToken, err)
	}
	if _, err := fx.service.RevokeAPIToken(ctx, alice, 99999, apiMeta()); model.Code(err) != "api_token_not_found" {
		t.Fatalf("missing API token code = %q", model.Code(err))
	}
	apiToken2, err := fx.service.IssueAPIToken(ctx, alice, service.CreateAPITokenInput{Name: "logout-token"}, apiMeta())
	if err != nil {
		t.Fatalf("IssueAPIToken 2: %v", err)
	}
	if revoked, err := fx.service.Logout(ctx, alice, apiToken2.Token, apiMeta()); err != nil || !revoked {
		t.Fatalf("Logout api token = %v err=%v", revoked, err)
	}
	if _, ok, err := fx.service.AuthenticateBearerToken(ctx, apiToken2.Token); err != nil || ok {
		t.Fatalf("logged-out API token authenticated: ok=%v err=%v", ok, err)
	}

	// Disable/enable, self-lockout, token revocation on disable.
	activeSession, err := fx.service.Login(ctx, service.LoginInput{Username: "alice", Password: "correct-horse-battery"}, apiMeta())
	if err != nil {
		t.Fatalf("Login before disable: %v", err)
	}
	activeAPIToken, err := fx.service.IssueAPIToken(ctx, alice, service.CreateAPITokenInput{Name: "before-disable"}, apiMeta())
	if err != nil {
		t.Fatalf("IssueAPIToken before disable: %v", err)
	}
	disabled, err := fx.service.SetUserDisabled(ctx, fx.user, alice.ID, true, apiMeta())
	if err != nil || !disabled.Disabled {
		t.Fatalf("SetUserDisabled = %+v err=%v", disabled, err)
	}
	for name, token := range map[string]string{"session": activeSession.Token, "api": activeAPIToken.Token} {
		if _, ok, err := fx.service.AuthenticateBearerToken(ctx, token); err != nil || ok {
			t.Fatalf("disabled user %s token authenticated: ok=%v err=%v", name, ok, err)
		}
	}
	if _, err := fx.service.Login(ctx, service.LoginInput{Username: "alice", Password: "correct-horse-battery"}, apiMeta()); model.Code(err) != "invalid_credentials" {
		t.Fatalf("disabled login code = %q", model.Code(err))
	}
	enabled, err := fx.service.SetUserDisabled(ctx, fx.user, alice.ID, false, apiMeta())
	if err != nil || enabled.Disabled {
		t.Fatalf("enable user = %+v err=%v", enabled, err)
	}
	// Disabling an already disabled/enabled user is idempotent.
	if again, err := fx.service.SetUserDisabled(ctx, fx.user, alice.ID, false, apiMeta()); err != nil || again.Disabled {
		t.Fatalf("idempotent enable = %+v err=%v", again, err)
	}
	if _, ok, err := fx.service.AuthenticateBearerToken(ctx, activeSession.Token); err != nil || ok {
		t.Fatalf("old session resurrected after re-enable: ok=%v err=%v", ok, err)
	}
	if _, err := fx.service.SetUserDisabled(ctx, fx.user, fx.user.ID, true, apiMeta()); model.Code(err) != "server_account" {
		t.Fatalf("server account disable code = %q", model.Code(err))
	}

	// User listing/get/discovery RBAC.
	users, err := fx.service.ListUsers(ctx, fx.user, 0, 0)
	if err != nil || users.Total != 2 || len(users.Users) != 2 || users.Users[0].ID != fx.user.ID || users.Users[1].ID != alice.ID {
		t.Fatalf("ListUsers = %+v err=%v", users, err)
	}
	if _, err := fx.service.ListUsers(ctx, alice, 0, 0); model.Code(err) != "forbidden" {
		t.Fatalf("non-admin ListUsers code = %q", model.Code(err))
	}
	if _, err := fx.service.GetUser(ctx, fx.user, 99999); model.Code(err) != "user_not_found" {
		t.Fatalf("missing GetUser code = %q", model.Code(err))
	}
	if _, err := fx.service.GetUser(ctx, fx.user, alice.ID); err != nil {
		t.Fatalf("admin GetUser: %v", err)
	}
	if _, err := fx.service.GetUser(ctx, alice, fx.user.ID); model.Code(err) != "forbidden" {
		t.Fatalf("self-other GetUser code = %q", model.Code(err))
	}
	if _, err := fx.service.GetUser(ctx, alice, alice.ID); err != nil {
		t.Fatalf("self GetUser: %v", err)
	}
	project := ownedProject(t, fx, fx.user, "auth-project", "private")
	if _, err := fx.service.ReplaceTeamMembers(ctx, fx.user, "auth-project", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}}, apiMeta()); err != nil {
		t.Fatalf("ReplaceTeamMembers: %v", err)
	}
	projectUsers, err := fx.service.ListProjectUsers(ctx, alice, "auth-project")
	if err != nil || projectUsers.ProjectSlug != "auth-project" || len(projectUsers.Users) != 2 ||
		projectUsers.Users[0].ID != fx.user.ID || projectUsers.Users[1].ID != alice.ID {
		t.Fatalf("ListProjectUsers = %+v err=%v", projectUsers, err)
	}
	dave := rbacUser(t, fx, "dave")
	if _, err := fx.service.ListProjectUsers(ctx, dave, "auth-project"); model.Code(err) != "forbidden" {
		t.Fatalf("outsider ListProjectUsers code = %q", model.Code(err))
	}
	_ = project
}

func TestBootstrapCredentialLifecycleAndSecretAuditRedaction(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	initialToken := "initial-bootstrap-secret-token"
	if err := fx.service.EnsureBootstrapCredential(ctx, initialToken, fx.user); err != nil {
		t.Fatalf("EnsureBootstrapCredential: %v", err)
	}
	// Re-ensuring with another token never overwrites persisted state.
	if err := fx.service.EnsureBootstrapCredential(ctx, "different-token", fx.user); err != nil {
		t.Fatalf("second EnsureBootstrapCredential: %v", err)
	}
	matched, configured, err := fx.service.AuthenticateBootstrapToken(ctx, initialToken)
	if err != nil || !matched || !configured {
		t.Fatalf("initial bootstrap auth = matched=%v configured=%v err=%v", matched, configured, err)
	}
	matched, configured, err = fx.service.AuthenticateBootstrapToken(ctx, "different-token")
	if err != nil || matched || !configured {
		t.Fatalf("replacement bootstrap auth = matched=%v configured=%v err=%v", matched, configured, err)
	}
	rotated, err := fx.service.RotateBootstrapToken(ctx, fx.user, apiMeta())
	if err != nil || !strings.HasPrefix(rotated.BootstrapToken, service.BootstrapTokenPrefix) ||
		rotated.TokenType != "Bearer" || rotated.RotatedBy != fx.user.ID || rotated.RotatedAt == "" {
		t.Fatalf("RotateBootstrapToken = %+v err=%v", rotated, err)
	}
	if matched, configured, err := fx.service.AuthenticateBootstrapToken(ctx, initialToken); err != nil || matched || !configured {
		t.Fatalf("old bootstrap token accepted after rotation: matched=%v configured=%v err=%v", matched, configured, err)
	}
	if matched, configured, err := fx.service.AuthenticateBootstrapToken(ctx, rotated.BootstrapToken); err != nil || !matched || !configured {
		t.Fatalf("rotated bootstrap token rejected: matched=%v configured=%v err=%v", matched, configured, err)
	}
	status, err := fx.service.DisableBootstrapToken(ctx, fx.user, apiMeta())
	if err != nil || !status.Disabled || status.UpdatedAt == "" {
		t.Fatalf("DisableBootstrapToken = %+v err=%v", status, err)
	}
	if matched, configured, err := fx.service.AuthenticateBootstrapToken(ctx, rotated.BootstrapToken); err != nil || matched || !configured {
		t.Fatalf("disabled bootstrap token accepted: matched=%v configured=%v err=%v", matched, configured, err)
	}
	// Another disable is idempotent; rotate clears disabled state.
	if again, err := fx.service.DisableBootstrapToken(ctx, fx.user, apiMeta()); err != nil || !again.Disabled || again.UpdatedAt != status.UpdatedAt {
		t.Fatalf("idempotent disable bootstrap = %+v err=%v", again, err)
	}
	rotated2, err := fx.service.RotateBootstrapToken(ctx, fx.user, apiMeta())
	if err != nil {
		t.Fatalf("RotateBootstrapToken after disable: %v", err)
	}
	if matched, configured, err := fx.service.AuthenticateBootstrapToken(ctx, rotated2.BootstrapToken); err != nil || !matched || !configured {
		t.Fatalf("rotated2 bootstrap token rejected: matched=%v configured=%v err=%v", matched, configured, err)
	}
	// Non-admin cannot manage bootstrap credentials.
	alice, err := fx.service.CreateUser(ctx, fx.user, service.CreateUserInput{Username: "alice", Email: "alice@example.test", Password: "correct-horse-battery"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	if _, err := fx.service.RotateBootstrapToken(ctx, alice, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("non-admin rotate bootstrap code = %q", model.Code(err))
	}
	if _, err := fx.service.DisableBootstrapToken(ctx, alice, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("non-admin disable bootstrap code = %q", model.Code(err))
	}

	// Full secret-redaction check across audit events from this test flow.
	session, err := fx.service.Login(ctx, service.LoginInput{Username: "alice", Password: "correct-horse-battery"}, apiMeta())
	if err != nil {
		t.Fatalf("Login: %v", err)
	}
	apiToken, err := fx.service.IssueAPIToken(ctx, alice, service.CreateAPITokenInput{Name: "audit-check"}, apiMeta())
	if err != nil {
		t.Fatalf("IssueAPIToken: %v", err)
	}
	rows, err := fx.db.QueryContext(ctx, `SELECT action, COALESCE(metadata_json, '') FROM audit_events ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("query audit events: %v", err)
	}
	defer rows.Close()
	secrets := []string{
		initialToken, rotated.BootstrapToken, rotated2.BootstrapToken, session.Token, apiToken.Token,
		"different-token", "correct-horse-battery", auth.HashToken(session.Token), auth.HashToken(apiToken.Token),
	}
	for rows.Next() {
		var action, metadata string
		if err := rows.Scan(&action, &metadata); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		for _, secret := range secrets {
			if strings.Contains(metadata, secret) {
				t.Fatalf("audit action %s leaked secret material: %s", action, metadata)
			}
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate audit events: %v", err)
	}
	var actionCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action IN
		('auth.user_created','auth.login_succeeded','auth.login_failed','auth.logout',
		 'auth.api_token_created','auth.api_token_revoked','auth.user_disabled','auth.user_enabled',
		 'auth.bootstrap_initialized','auth.bootstrap_rotated','auth.bootstrap_disabled')`).Scan(&actionCount); err != nil || actionCount == 0 {
		t.Fatalf("auth audit events missing: count=%d err=%v", actionCount, err)
	}
}
