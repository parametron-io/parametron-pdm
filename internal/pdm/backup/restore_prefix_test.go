package backup

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

func TestVerifyAndRestoreAcceptExactMigrationPrefixAndNextStartMigrates(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "pdm.db")
	db, err := storage.Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DROP TABLE server_setup`); err != nil {
		t.Fatalf("drop server_setup: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version LIKE '0023_%' OR version LIKE '0024_%' OR version LIKE '0025_%' OR version LIKE '0026_%' OR version LIKE '0027_%' OR version LIKE '0028_%' OR version LIKE '0029_%' OR version LIKE '0030_%' OR version LIKE '0031_%' OR version LIKE '0032_%'`); err != nil {
		t.Fatalf("delete 0023-0029 migrations: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DROP INDEX idx_jobs_status_id; DROP INDEX idx_audit_events_action_id;`); err != nil {
		t.Fatalf("drop 0029 indexes: %v", err)
	}
	if _, err := db.ExecContext(ctx, `DROP TABLE server_webhook_deliveries; DROP TABLE server_webhook_events; DROP TABLE server_webhooks; DROP TABLE task_runs; DROP TABLE task_schedule_state;`); err != nil {
		t.Fatalf("drop 0030/0031 task and webhook tables: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		ALTER TABLE projects DROP COLUMN last_change_at;
		ALTER TABLE repositories DROP COLUMN last_change_at;
		ALTER TABLE repositories DROP COLUMN size_measure_mark;
		ALTER TABLE repositories DROP COLUMN git_size_bytes;
		ALTER TABLE users DROP COLUMN last_sign_in_at;
		ALTER TABLE users DROP COLUMN must_change_password;
		ALTER TABLE users DROP COLUMN project_limit_own;
		ALTER TABLE users DROP COLUMN project_limit;
		ALTER TABLE users DROP COLUMN role;
		ALTER TABLE projects DROP COLUMN max_repositories;
		ALTER TABLE repositories DROP COLUMN delete_merged_branch;
		ALTER TABLE repositories DROP COLUMN max_file_bytes;
		ALTER TABLE repositories DROP COLUMN visibility_follows_project;
		ALTER TABLE jobs DROP COLUMN queued_at;
	`); err != nil {
		t.Fatalf("roll back 0025-0027 schema: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, is_instance_admin, created_at)
		 VALUES ('legacy-admin', 'legacy@example.com', 'real-hash', 1, '2026-06-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed real admin: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("close old db: %v", err)
	}

	backupDir := t.TempDir()
	dbCopy := filepath.Join(backupDir, filepath.FromSlash(defaultDatabasePath))
	if err := os.MkdirAll(filepath.Dir(dbCopy), 0o755); err != nil {
		t.Fatalf("mkdir database dir: %v", err)
	}
	data, err := os.ReadFile(dbPath)
	if err != nil {
		t.Fatalf("read old db: %v", err)
	}
	if err := os.WriteFile(dbCopy, data, 0o644); err != nil {
		t.Fatalf("write backup db: %v", err)
	}
	inventory, repos, references, err := inventoryDatabase(ctx, dbCopy, defaultDatabasePath, true)
	if err != nil {
		t.Fatalf("inventory old db: %v", err)
	}
	if len(repos) != 0 || len(references) != 0 {
		t.Fatalf("old db fixture unexpectedly has repos=%d references=%d", len(repos), len(references))
	}
	if len(inventory.SchemaMigrations) != 22 {
		t.Fatalf("old db migrations = %d, want 22", len(inventory.SchemaMigrations))
	}
	if err := WriteManifest(filepath.Join(backupDir, ManifestFile), Manifest{
		Format: FormatName, FormatVersion: FormatVersion,
		Database: inventory, Objects: []ObjectInventory{}, Repositories: []RepositoryInventory{}, Keys: []KeyInventory{},
	}); err != nil {
		t.Fatalf("WriteManifest: %v", err)
	}
	if _, err := Verify(ctx, VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("Verify old prefix backup: %v", err)
	}
	restoreDir := filepath.Join(t.TempDir(), "restored")
	if _, err := Restore(ctx, RestoreOptions{BackupDir: backupDir, DataDir: restoreDir}); err != nil {
		t.Fatalf("Restore old prefix backup: %v", err)
	}
	restoredDB, err := storage.Open(filepath.Join(restoreDir, "pdm.db"))
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer restoredDB.Close()
	if err := restoredDB.Migrate(ctx); err != nil {
		t.Fatalf("migrate restored db: %v", err)
	}
	completed, err := store.New(restoredDB).SetupCompleted(ctx)
	if err != nil || !completed {
		t.Fatalf("setup marker after migrate restored old backup: completed=%v err=%v", completed, err)
	}
	// Creating a backup still requires the exact current schema.
	if _, err := Create(ctx, CreateOptions{
		DataDir:   filepath.Dir(dbPath),
		BackupDir: filepath.Join(t.TempDir(), "should-fail"),
	}); err == nil {
		t.Fatal("Create must still refuse a non-current schema")
	}
}
