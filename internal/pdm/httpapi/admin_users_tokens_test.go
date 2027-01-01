package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func adminUserAccessTokenCount(t *testing.T, env testEnv, userID int64) (detailCount, listCount int64) {
	t.Helper()
	rec := env.request(t, http.MethodGet, "/api/v1/admin/users/"+intString(userID), env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin user detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	var detail model.AdminUserDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode admin user detail: %v", err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/admin/users?limit=200", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin user list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list model.AdminUserList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode admin user list: %v", err)
	}
	for _, user := range list.Users {
		if user.ID == userID {
			return detail.AccessTokens, user.AccessTokens
		}
	}
	t.Fatalf("user %d missing from admin list", userID)
	return 0, 0
}

func TestAdminUsersHTTPAccessTokenCounts(t *testing.T) {
	env := newTestEnv(t)
	targetID := adminCreateUserID(t, adminCreateUserHTTP(t, env, map[string]any{
		"username": "tokenuser", "email": "tokenuser@example.test", "password": "TokenPass1!",
		"role": "member", "must_change_password": false,
	}))
	targetSession := loginWithPassword(t, env, "tokenuser", "TokenPass1!")
	detailCount, listCount := adminUserAccessTokenCount(t, env, targetID)
	if detailCount != 0 || listCount != 0 {
		t.Fatalf("initial access_tokens detail=%d list=%d, want 0/0", detailCount, listCount)
	}

	// One working token plus one expired and one revoked token: only the working
	// token counts, in both list and detail.
	rec := env.request(t, http.MethodPost, "/api/v1/auth/tokens", targetSession.Token, map[string]any{"name": "working-token"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("issue token status=%d body=%s", rec.Code, rec.Body.String())
	}
	nowText := time.Now().UTC().Format(time.RFC3339Nano)
	expiredText := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	if _, err := env.db.ExecContext(context.Background(),
		`INSERT INTO user_api_tokens (user_id, name, token_prefix, token_hash, expires_at, created_at) VALUES (?, 'expired', 'exp', 'expired-token-hash', ?, ?)`,
		targetID, expiredText, nowText); err != nil {
		t.Fatalf("insert expired token: %v", err)
	}
	if _, err := env.db.ExecContext(context.Background(),
		`INSERT INTO user_api_tokens (user_id, name, token_prefix, token_hash, expires_at, revoked_at, created_at) VALUES (?, 'revoked', 'rev', 'revoked-token-hash', NULL, ?, ?)`,
		targetID, nowText, nowText); err != nil {
		t.Fatalf("insert revoked token: %v", err)
	}
	detailCount, listCount = adminUserAccessTokenCount(t, env, targetID)
	if detailCount != 1 || listCount != 1 {
		t.Fatalf("access_tokens detail=%d list=%d, want 1/1 (working only)", detailCount, listCount)
	}

	// sign-out reports the same working count and leaves zero.
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(targetID)+"/sign-out", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("sign-out status=%d body=%s", rec.Code, rec.Body.String())
	}
	var signOut service.AdminSignOutResult
	if err := json.Unmarshal(rec.Body.Bytes(), &signOut); err != nil || signOut.Tokens != 1 {
		t.Fatalf("sign-out result=%+v err=%v body=%s", signOut, err, rec.Body.String())
	}
	detailCount, listCount = adminUserAccessTokenCount(t, env, targetID)
	if detailCount != 0 || listCount != 0 {
		t.Fatalf("access_tokens after sign-out detail=%d list=%d, want 0/0", detailCount, listCount)
	}

	// Temporary password reset leaves zero active tokens.
	if _, err := env.db.ExecContext(context.Background(),
		`INSERT INTO user_api_tokens (user_id, name, token_prefix, token_hash, expires_at, created_at) VALUES (?, 'pre-reset', 'pre', 'pre-reset-token-hash', NULL, ?)`,
		targetID, nowText); err != nil {
		t.Fatalf("insert pre-reset token: %v", err)
	}
	if detailCount, _ = adminUserAccessTokenCount(t, env, targetID); detailCount != 1 {
		t.Fatalf("pre-reset access_tokens=%d, want 1", detailCount)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(targetID)+"/password", env.token, map[string]any{
		"password": "ResetTempPass1!",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("reset password status=%d body=%s", rec.Code, rec.Body.String())
	}
	detailCount, listCount = adminUserAccessTokenCount(t, env, targetID)
	if detailCount != 0 || listCount != 0 {
		t.Fatalf("access_tokens after reset detail=%d list=%d, want 0/0", detailCount, listCount)
	}

	// Deactivation leaves zero active tokens.
	if _, err := env.db.ExecContext(context.Background(),
		`INSERT INTO user_api_tokens (user_id, name, token_prefix, token_hash, expires_at, created_at) VALUES (?, 'pre-disable', 'dis', 'pre-disable-token-hash', NULL, ?)`,
		targetID, nowText); err != nil {
		t.Fatalf("insert pre-disable token: %v", err)
	}
	if detailCount, _ = adminUserAccessTokenCount(t, env, targetID); detailCount != 1 {
		t.Fatalf("pre-disable access_tokens=%d, want 1", detailCount)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/users/"+intString(targetID)+"/disable", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	detailCount, listCount = adminUserAccessTokenCount(t, env, targetID)
	if detailCount != 0 || listCount != 0 {
		t.Fatalf("access_tokens after disable detail=%d list=%d, want 0/0", detailCount, listCount)
	}
}
