package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func TestAuthHTTPLoginUsersAPITokensBootstrapAndRBAC(t *testing.T) {
	env := newTestEnvWithAuthenticator(t, nil)

	// Bootstrap static token creates normal users through production handler.
	rec := env.request(t, http.MethodPost, "/api/v1/users", env.token, map[string]any{
		"username": "alice", "email": "alice@example.test", "password": "correct-horse-battery",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create user status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "correct-horse-battery") || strings.Contains(rec.Body.String(), "password") {
		t.Fatalf("create user response leaked password material: %s", rec.Body.String())
	}
	var alice model.User
	if err := json.Unmarshal(rec.Body.Bytes(), &alice); err != nil || alice.ID == 0 || alice.Username != "alice" || alice.Disabled {
		t.Fatalf("created user = %+v err=%v", alice, err)
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/users/"+strconv.FormatInt(alice.ID, 10) {
		t.Fatalf("user Location = %q", loc)
	}
	// Create a second normal instance admin for post-bootstrap-disable operations.
	rec = env.request(t, http.MethodPost, "/api/v1/users", env.token, map[string]any{
		"username": "root2", "email": "root2@example.test", "password": "another-secure-password", "is_instance_admin": true,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create admin status=%d body=%s", rec.Code, rec.Body.String())
	}
	var root2 model.User
	_ = json.Unmarshal(rec.Body.Bytes(), &root2)
	if !root2.IsInstanceAdmin {
		t.Fatalf("root2 not instance admin: %+v", root2)
	}
	for _, tc := range []struct {
		body map[string]any
		code string
		http int
	}{
		{map[string]any{"username": "alice", "email": "other@example.test", "password": "password-123"}, "user_exists", http.StatusConflict},
		{map[string]any{"username": "bad name", "email": "x@example.test", "password": "password-123"}, "invalid_username", http.StatusBadRequest},
		{map[string]any{"username": "bob", "email": "bad", "password": "password-123"}, "invalid_email", http.StatusBadRequest},
		{map[string]any{"username": "bob", "email": "bob@example.test", "password": "short"}, "invalid_password", http.StatusBadRequest},
	} {
		rec = env.request(t, http.MethodPost, "/api/v1/users", env.token, tc.body)
		if rec.Code != tc.http || decodeErrorCode(t, rec) != tc.code {
			t.Fatalf("create user invalid body=%v status=%d body=%s", tc.body, rec.Code, rec.Body.String())
		}
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/users", "", map[string]any{"username": "x", "email": "x@example.test", "password": "password-123"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated create user status=%d", rec.Code)
	}

	// Login invalid/success, session auth, me, and non-admin RBAC.
	if rec = env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{"username": "alice", "password": "wrong"}); rec.Code != http.StatusUnauthorized || decodeErrorCode(t, rec) != "invalid_credentials" {
		t.Fatalf("wrong login status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{"username": "alice", "password": "correct-horse-battery"})
	if rec.Code != http.StatusOK {
		t.Fatalf("login status=%d body=%s", rec.Code, rec.Body.String())
	}
	var session model.UserSession
	if err := json.Unmarshal(rec.Body.Bytes(), &session); err != nil || session.Token == "" || session.User.ID != alice.ID ||
		session.TokenType != "Bearer" || session.ExpiresAt == "" || !strings.HasPrefix(session.Token, service.SessionTokenPrefix) {
		t.Fatalf("login session = %+v err=%v", session, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/auth/me", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("me status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects", session.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("session-auth projects status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/users", session.Token, map[string]any{
		"username": "other", "email": "other@example.test", "password": "password-123",
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin create user status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/users", session.Token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin list users status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/auth/bootstrap/rotate", session.Token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin rotate bootstrap status=%d", rec.Code)
	}

	// Admin user list/get and self access.
	rec = env.request(t, http.MethodGet, "/api/v1/users?limit=1&offset=0", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list users status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list model.UserList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || list.Total != 3 || len(list.Users) != 1 || list.Limit != 1 {
		t.Fatalf("list users = %+v err=%v", list, err)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/users?bogus=1", env.token, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown user list query status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/users/"+strconv.FormatInt(alice.ID, 10), session.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("self get user status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/users/99999", env.token, nil); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "user_not_found" {
		t.Fatalf("missing get user status=%d body=%s", rec.Code, rec.Body.String())
	}

	// API token issue/list/use/revoke/logout.
	rec = env.request(t, http.MethodPost, "/api/v1/auth/tokens", session.Token, map[string]any{"name": "studio-local"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("issue API token status=%d body=%s", rec.Code, rec.Body.String())
	}
	var issued model.IssuedAPIToken
	if err := json.Unmarshal(rec.Body.Bytes(), &issued); err != nil || issued.ID == 0 || issued.Token == "" ||
		!strings.HasPrefix(issued.Token, service.APITokenPrefix) || issued.Name != "studio-local" || issued.UserID != alice.ID {
		t.Fatalf("issued API token = %+v err=%v", issued, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/auth/tokens", session.Token, nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), issued.Token) {
		t.Fatalf("list API tokens status=%d body=%s", rec.Code, rec.Body.String())
	}
	var tokens apiTokensResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &tokens); err != nil || len(tokens.Tokens) != 1 || tokens.Tokens[0].ID != issued.ID || tokens.Tokens[0].Prefix != issued.Prefix {
		t.Fatalf("API token list = %+v err=%v", tokens, err)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/auth/me", issued.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("API token auth me status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodDelete, "/api/v1/auth/tokens/"+strconv.FormatInt(issued.ID, 10), session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke API token status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/auth/me", issued.Token, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked API token status=%d, want 401", rec.Code)
	}
	if rec = env.request(t, http.MethodDelete, "/api/v1/auth/tokens/99999", session.Token, nil); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "api_token_not_found" {
		t.Fatalf("missing API token status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/auth/logout", session.Token, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"revoked":true`) {
		t.Fatalf("logout status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/auth/me", session.Token, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("logged-out session status=%d, want 401", rec.Code)
	}

	// Disable/enable revokes tokens and blocks login; self-disable is rejected.
	loginAgain := env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{"username": "alice", "password": "correct-horse-battery"})
	var session2 model.UserSession
	_ = json.Unmarshal(loginAgain.Body.Bytes(), &session2)
	rec = env.request(t, http.MethodPost, "/api/v1/users/"+strconv.FormatInt(alice.ID, 10)+"/disable", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable user status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/auth/me", session2.Token, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled user session status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{"username": "alice", "password": "correct-horse-battery"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled user login status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/users/"+strconv.FormatInt(alice.ID, 10)+"/enable", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("enable user status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{"username": "alice", "password": "correct-horse-battery"}); rec.Code != http.StatusOK {
		t.Fatalf("re-enabled user login status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Bootstrap admin cannot disable itself.
	bootstrapUser := env.user
	if rec = env.request(t, http.MethodPost, "/api/v1/users/"+strconv.FormatInt(bootstrapUser.ID, 10)+"/disable", env.token, nil); rec.Code != http.StatusConflict {
		t.Fatalf("self disable status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Project-user lookup uses project visibility/membership.
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "work", "name": "Work"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPut, "/api/v1/projects/work/teams/mechanical/members", env.token, map[string]any{"user_ids": []int64{alice.ID}})
	if rec.Code != http.StatusOK {
		t.Fatalf("replace team members status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/users", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("project users status=%d body=%s", rec.Code, rec.Body.String())
	}
	var projectUsers model.ProjectUsers
	if err := json.Unmarshal(rec.Body.Bytes(), &projectUsers); err != nil || projectUsers.ProjectSlug != "work" || len(projectUsers.Users) != 2 ||
		projectUsers.Users[0].ID != bootstrapUser.ID || projectUsers.Users[1].ID != alice.ID {
		t.Fatalf("project users = %+v err=%v", projectUsers, err)
	}

	// Bootstrap rotation/disable/rotate-by-regular-admin boundaries.
	rec = env.request(t, http.MethodPost, "/api/v1/auth/bootstrap/rotate", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("rotate bootstrap status=%d body=%s", rec.Code, rec.Body.String())
	}
	var rotated model.BootstrapTokenResult
	if err := json.Unmarshal(rec.Body.Bytes(), &rotated); err != nil || !strings.HasPrefix(rotated.BootstrapToken, service.BootstrapTokenPrefix) || rotated.RotatedBy != env.user.ID {
		t.Fatalf("rotate bootstrap = %+v err=%v", rotated, err)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/auth/me", env.token, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old bootstrap token status=%d, want 401", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/auth/me", rotated.BootstrapToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("rotated bootstrap token status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/auth/bootstrap/disable", rotated.BootstrapToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("disable bootstrap status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/auth/me", rotated.BootstrapToken, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("disabled bootstrap token status=%d, want 401", rec.Code)
	}
	// A normal instance-admin session can rotate bootstrap again after disable.
	rootLogin := env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{"username": "root2", "password": "another-secure-password"})
	if rootLogin.Code != http.StatusOK {
		t.Fatalf("root2 login status=%d body=%s", rootLogin.Code, rootLogin.Body.String())
	}
	var rootSession model.UserSession
	_ = json.Unmarshal(rootLogin.Body.Bytes(), &rootSession)
	rec = env.request(t, http.MethodPost, "/api/v1/auth/bootstrap/rotate", rootSession.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("regular admin rotate bootstrap status=%d body=%s", rec.Code, rec.Body.String())
	}
	var rotated2 model.BootstrapTokenResult
	_ = json.Unmarshal(rec.Body.Bytes(), &rotated2)
	if rec = env.request(t, http.MethodGet, "/api/v1/auth/me", rotated2.BootstrapToken, nil); rec.Code != http.StatusOK {
		t.Fatalf("second rotated bootstrap token status=%d", rec.Code)
	}
}
