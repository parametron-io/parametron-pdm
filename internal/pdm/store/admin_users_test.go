package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

func createStoreUser(t *testing.T, st *store.Store, passwordHash string) model.User {
	t.Helper()
	user, err := st.CreateUserAccount(context.Background(), store.CreateUserAccountParams{
		Username: "target", Email: "target@example.test", PasswordHash: passwordHash,
		Role: model.RoleMember, MustChangePassword: true, ActorID: 1,
		Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("CreateUserAccount: %v", err)
	}
	return user
}

func TestChangeOwnPasswordRejectsStaleCheckedHash(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := createStoreUser(t, st, "current-hash")
	_, _, err := st.ChangeOwnPassword(ctx, store.ChangeOwnPasswordParams{
		UserID: user.ID, PasswordHash: "chosen-new-hash", ExpectedPasswordHash: "stale-old-hash",
		Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: time.Now().UTC(),
	})
	if model.Code(err) != "wrong_password" {
		t.Fatalf("stale hash code=%q err=%v, want wrong_password", model.Code(err), err)
	}
	var storedHash string
	var mustChange int
	if err := db.QueryRowContext(ctx, `SELECT password_hash, must_change_password FROM users WHERE id = ?`, user.ID).Scan(&storedHash, &mustChange); err != nil {
		t.Fatalf("query user: %v", err)
	}
	if storedHash != "current-hash" || mustChange != 1 {
		t.Fatalf("stale change modified user: hash=%q must_change=%d", storedHash, mustChange)
	}
	var auditCount int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'auth.password_changed'`).Scan(&auditCount)
	if auditCount != 0 {
		t.Fatalf("stale change wrote %d audit events", auditCount)
	}
	if _, _, err := st.ChangeOwnPassword(ctx, store.ChangeOwnPasswordParams{
		UserID: user.ID, PasswordHash: "chosen-new-hash", ExpectedPasswordHash: "current-hash",
		Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("current hash change: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT password_hash, must_change_password FROM users WHERE id = ?`, user.ID).Scan(&storedHash, &mustChange); err != nil {
		t.Fatalf("query user after change: %v", err)
	}
	if storedHash != "chosen-new-hash" || mustChange != 0 {
		t.Fatalf("current change user: hash=%q must_change=%d", storedHash, mustChange)
	}
}

func TestCreateSessionRejectsStaleHashOrDisabledAccount(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := createStoreUser(t, st, "current-hash")
	now := time.Now().UTC()
	expiresAt := now.Add(time.Hour)
	_, err := st.CreateSession(ctx, store.CreateSessionParams{
		UserID: user.ID, Username: user.Username, ExpectedPasswordHash: "stale-old-hash",
		TokenHash: "session-stale", ExpiresAt: expiresAt, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	})
	if model.Code(err) != "invalid_credentials" {
		t.Fatalf("stale session hash code=%q err=%v, want invalid_credentials", model.Code(err), err)
	}
	var sessions, auditCount int
	var lastSignIn *string
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_sessions WHERE user_id = ?`, user.ID).Scan(&sessions); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'auth.login_succeeded'`).Scan(&auditCount); err != nil {
		t.Fatalf("count login audit: %v", err)
	}
	_ = db.QueryRowContext(ctx, `SELECT last_sign_in_at FROM users WHERE id = ?`, user.ID).Scan(&lastSignIn)
	if sessions != 0 || auditCount != 0 || lastSignIn != nil {
		t.Fatalf("stale session created rows sessions=%d audit=%d lastSignIn=%v", sessions, auditCount, lastSignIn)
	}

	if _, err := db.ExecContext(ctx, `UPDATE users SET disabled_at = ? WHERE id = ?`, now.Format(time.RFC3339Nano), user.ID); err != nil {
		t.Fatalf("disable user: %v", err)
	}
	_, err = st.CreateSession(ctx, store.CreateSessionParams{
		UserID: user.ID, Username: user.Username, ExpectedPasswordHash: "current-hash",
		TokenHash: "session-disabled", ExpiresAt: expiresAt, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	})
	if model.Code(err) != "invalid_credentials" {
		t.Fatalf("disabled session code=%q err=%v, want invalid_credentials", model.Code(err), err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_sessions WHERE user_id = ?`, user.ID).Scan(&sessions); err != nil || sessions != 0 {
		t.Fatalf("disabled session rows=%d err=%v", sessions, err)
	}
}

func TestRevokeUserSessionsCountsOnlyStillValid(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := createStoreUser(t, st, "current-hash")
	actor := bootstrapUser(t, st)
	now := time.Now().UTC()
	nowText := now.Format(time.RFC3339Nano)
	future := now.Add(time.Hour).Format(time.RFC3339Nano)
	past := now.Add(-time.Hour).Format(time.RFC3339Nano)
	sessionInsert := `INSERT INTO user_sessions (user_id, token_hash, expires_at, created_at) VALUES (?, ?, ?, ?)`
	for _, row := range []struct{ hash, expires string }{
		{"valid-1", future}, {"expired-1", past}, {"expired-2", past}, {"expired-3", past},
	} {
		if _, err := db.ExecContext(ctx, sessionInsert, user.ID, row.hash, row.expires, nowText); err != nil {
			t.Fatalf("seed session %s: %v", row.hash, err)
		}
	}
	tokenInsert := `INSERT INTO user_api_tokens (user_id, name, token_prefix, token_hash, expires_at, created_at) VALUES (?, ?, ?, ?, ?, ?)`
	if _, err := db.ExecContext(ctx, tokenInsert, user.ID, "valid", "pdp_api_val", "token-valid", future, nowText); err != nil {
		t.Fatalf("seed valid token: %v", err)
	}
	if _, err := db.ExecContext(ctx, tokenInsert, user.ID, "forever", "pdp_api_inf", "token-never", nil, nowText); err != nil {
		t.Fatalf("seed never-expiring token: %v", err)
	}
	if _, err := db.ExecContext(ctx, tokenInsert, user.ID, "expired", "pdp_api_exp", "token-expired", past, nowText); err != nil {
		t.Fatalf("seed expired token: %v", err)
	}
	sessions, tokens, err := st.RevokeUserSessionsAndTokens(ctx, store.RevokeUserSessionsParams{
		UserID: user.ID, ActorID: actor.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	})
	if err != nil || sessions != 1 || tokens != 2 {
		t.Fatalf("revoke counts sessions=%d tokens=%d err=%v, want 1 and 2", sessions, tokens, err)
	}
	var metadata string
	if err := db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'auth.user_signed_out' ORDER BY id DESC LIMIT 1`).Scan(&metadata); err != nil {
		t.Fatalf("load audit: %v", err)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(metadata), &meta); err != nil {
		t.Fatalf("decode audit metadata: %v", err)
	}
	if meta["revokedSessions"] != float64(1) || meta["revokedApiTokens"] != float64(2) {
		t.Fatalf("audit metadata = %s", metadata)
	}
	var unrevoked int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_sessions WHERE user_id = ? AND revoked_at IS NULL`, user.ID).Scan(&unrevoked)
	if unrevoked != 0 {
		t.Fatalf("sign-out left %d sessions unrevoked", unrevoked)
	}
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_api_tokens WHERE user_id = ? AND revoked_at IS NULL`, user.ID).Scan(&unrevoked)
	if unrevoked != 0 {
		t.Fatalf("sign-out left %d tokens unrevoked", unrevoked)
	}
}
