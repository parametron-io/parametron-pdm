package store_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

func newSetupStore(t *testing.T) (*store.Store, *storage.DB) {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "pdm.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return store.New(db), db
}

func TestStoreCompleteInitialSetupAtomicAndMarker(t *testing.T) {
	ctx := context.Background()
	st, db := newSetupStore(t)
	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	params := store.CompleteInitialSetupParams{
		Username: "elif.kaya", Email: "elif@acme.example",
		PasswordHash: "hash-value", TokenHash: "token-hash", ExpiresAt: now.Add(12 * time.Hour),
		UserAgent: "test-agent", IPAddress: "127.0.0.1", Origin: audit.OriginAPI,
		CompanyName: "Acme Machinery", Now: now,
	}
	user, err := st.CompleteInitialSetup(ctx, params)
	if err != nil {
		t.Fatalf("CompleteInitialSetup: %v", err)
	}
	if user.ID <= 0 || user.Username != "elif.kaya" || !user.IsInstanceAdmin || user.Disabled {
		t.Fatalf("setup user = %+v", user)
	}
	completed, err := st.SetupCompleted(ctx)
	if err != nil || !completed {
		t.Fatalf("SetupCompleted=%v err=%v", completed, err)
	}
	var userCount, sessionCount, markerCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&userCount); err != nil || userCount != 1 {
		t.Fatalf("users=%d err=%v", userCount, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM user_sessions WHERE token_hash = ?`, "token-hash").Scan(&sessionCount); err != nil || sessionCount != 1 {
		t.Fatalf("session=%d err=%v", sessionCount, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_setup WHERE id = 1`).Scan(&markerCount); err != nil || markerCount != 1 {
		t.Fatalf("marker=%d err=%v", markerCount, err)
	}
	for _, action := range []string{"setup.completed", "auth.user_created", "auth.login_succeeded"} {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(&count); err != nil || count != 1 {
			t.Fatalf("audit %s count=%d err=%v", action, count, err)
		}
	}
	var metadata string
	if err := db.QueryRowContext(ctx, `SELECT group_concat(metadata_json, ' ') FROM audit_events`).Scan(&metadata); err != nil {
		t.Fatalf("read audit metadata: %v", err)
	}
	for _, secret := range []string{"hash-value", "token-hash"} {
		if strings.Contains(metadata, secret) {
			t.Fatalf("audit metadata leaked secret %q: %s", secret, metadata)
		}
	}
	if _, err := st.CompleteInitialSetup(ctx, store.CompleteInitialSetupParams{
		Username: "other.admin", Email: "other@example.com", PasswordHash: "h", TokenHash: "t",
		ExpiresAt: now.Add(time.Hour), Now: now,
	}); model.Code(err) != "setup_already_done" {
		t.Fatalf("second CompleteInitialSetup code=%q err=%v", model.Code(err), err)
	}
}

func TestStoreSetupConflictsAndExistingAdminMarker(t *testing.T) {
	ctx := context.Background()
	st, db := newSetupStore(t)
	if completed, err := st.SetupCompleted(ctx); err != nil || completed {
		t.Fatalf("fresh marker completed=%v err=%v", completed, err)
	}
	normal, err := st.CreateUserAccount(ctx, store.CreateUserAccountParams{
		Username: "alice", Email: "alice@example.com", PasswordHash: "hash", IsInstanceAdmin: false,
		Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("CreateUserAccount normal: %v", err)
	}
	if completed, _ := st.SetupCompleted(ctx); completed {
		t.Fatal("normal user creation must not set setup marker")
	}
	if _, err := st.CreateUserAccount(ctx, store.CreateUserAccountParams{
		Username: "root", Email: "root@example.com", PasswordHash: "hash", IsInstanceAdmin: true,
		Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("CreateUserAccount admin: %v", err)
	}
	if completed, _ := st.SetupCompleted(ctx); !completed {
		t.Fatal("instance admin creation must set setup marker in the same transaction")
	}
	// Marker is never cleared, even when administrators are blocked.
	if _, err := db.ExecContext(ctx, `UPDATE users SET disabled_at = '2026-12-30T00:00:00Z' WHERE username = 'root'`); err != nil {
		t.Fatalf("disable root: %v", err)
	}
	if completed, _ := st.SetupCompleted(ctx); !completed {
		t.Fatal("setup marker must never be cleared")
	}
	if field, err := st.UserConflictField(ctx, "alice", "new@example.com"); err != nil || field != "administrator.username" {
		t.Fatalf("conflict username field=%q err=%v", field, err)
	}
	if field, err := st.UserConflictField(ctx, normal.Username+"x", normal.Email); err != nil || field != "administrator.email" {
		t.Fatalf("conflict email field=%q err=%v", field, err)
	}
	if field, err := st.UserConflictField(ctx, "fresh", "fresh@example.com"); err != nil || field != "" {
		t.Fatalf("no conflict field=%q err=%v", field, err)
	}
}

func TestStoreMarkSetupCompletedIfAdminExistsAtStart(t *testing.T) {
	ctx := context.Background()
	st, db := newSetupStore(t)
	now := time.Date(2026, 12, 30, 15, 0, 0, 0, time.UTC)
	if _, err := db.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, is_instance_admin, created_at)
		 VALUES ('legacy-admin', 'legacy@example.com', 'real-hash', 1, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed real admin: %v", err)
	}
	set, err := st.MarkSetupCompletedIfAdminExists(ctx, now)
	if err != nil || !set {
		t.Fatalf("MarkSetupCompletedIfAdminExists set=%v err=%v", set, err)
	}
	if completed, err := st.SetupCompleted(ctx); err != nil || !completed {
		t.Fatalf("SetupCompleted=%v err=%v", completed, err)
	}
	again, err := st.MarkSetupCompletedIfAdminExists(ctx, now)
	if err != nil || again {
		t.Fatalf("second MarkSetupCompletedIfAdminExists set=%v err=%v", again, err)
	}
}
