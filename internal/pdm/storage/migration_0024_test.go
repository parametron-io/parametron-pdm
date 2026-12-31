package storage

import (
	"context"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestMigration0024UpgradesExistingRunnerDatabase(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "upgrade.db")
	db, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	// Apply all migrations strictly prior to 0024.
	if _, err := db.ExecContext(ctx, migrationTable); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") && entry.Name() < "0024_" {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, name := range names {
		content, err := migrationFS.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if _, err := db.ExecContext(ctx, string(content)); err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, name, now); err != nil {
			t.Fatalf("record %s: %v", name, err)
		}
	}

	// Seed an existing user, project, repo, runner, credential, and job.
	if _, err := db.ExecContext(ctx, `INSERT INTO users (id, username, email, password_hash, is_instance_admin, created_at) VALUES (1, 'admin', 'admin@example.com', 'hash', 1, ?)`, now); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO projects (id, slug, name, owner_id, visibility, created_at) VALUES (1, 'p', 'Project', 1, 'private', ?)`, now); err != nil {
		t.Fatalf("seed project: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO repositories (id, project_id, slug, visibility, default_branch, created_at) VALUES (1, 1, 'r', 'private', 'main', ?)`, now); err != nil {
		t.Fatalf("seed repo: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO runners (id, project_id, name, token_hash, os, engine_version, adapters_json, capabilities_json, license_slots_json, status, state, state_changed_at, last_heartbeat_at, created_at)
		VALUES (10, 1, 'legacy-runner', 'oldhash', 'linux', '0.1.0', '["freecad"]', '["engine"]', '{"limit":1}', 'online', 'online', ?, ?, ?)`, now, now, now); err != nil {
		t.Fatalf("seed runner: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO runner_credentials (id, runner_id, token_hash, token_prefix, label, created_at)
		VALUES (1, 10, 'credhash', 'pdp_runner_1234', 'init', ?)`, now); err != nil {
		t.Fatalf("seed credential: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO jobs (id, repo_id, commit_sha, trigger_event, workflow_name, status, runner_id, created_at)
		VALUES (5, 1, 'abc', 'manual', 'ci', 'passed', 10, ?)`, now); err != nil {
		t.Fatalf("seed job: %v", err)
	}

	// Upgrade via Migrate (applies 0024).
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate upgrade: %v", err)
	}

	// Existing runner, credential, and job history must all be preserved.
	var name, state, credHash string
	var jobRunnerID int64
	if err := db.QueryRowContext(ctx, `SELECT name, state FROM runners WHERE id = 10`).Scan(&name, &state); err != nil || name != "legacy-runner" || state != "online" {
		t.Fatalf("runner after upgrade = %q/%q err=%v", name, state, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT token_hash FROM runner_credentials WHERE id = 1 AND runner_id = 10`).Scan(&credHash); err != nil || credHash != "credhash" {
		t.Fatalf("credential lost after upgrade: %q err=%v", credHash, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT runner_id FROM jobs WHERE id = 5`).Scan(&jobRunnerID); err != nil || jobRunnerID != 10 {
		t.Fatalf("job history lost after upgrade: %d err=%v", jobRunnerID, err)
	}

	// Revoking the legacy runner allows reusing its name.
	if _, err := db.ExecContext(ctx, `UPDATE runners SET status = 'offline', state = 'revoked', revoked_at = ? WHERE id = 10`, now); err != nil {
		t.Fatalf("revoke runner: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO runners (project_id, name, token_hash, os, engine_version, adapters_json, capabilities_json, license_slots_json, status, state, created_at)
		VALUES (1, 'legacy-runner', '', 'linux', '0.2.0', '[]', '["engine"]', '{"limit":1}', 'offline', 'offline', ?)`, now); err != nil {
		t.Fatalf("reuse revoked runner name failed: %v", err)
	}
}

func TestApplyMigrationRollsBackOnForeignKeyViolation(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "fk_rollback.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()

	if _, err := db.ExecContext(ctx, migrationTable); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE parent (id INTEGER PRIMARY KEY);
		CREATE TABLE child (id INTEGER PRIMARY KEY, parent_id INTEGER NOT NULL REFERENCES parent(id));
		INSERT INTO parent (id) VALUES (1);
		INSERT INTO child (id, parent_id) VALUES (10, 1);
	`); err != nil {
		t.Fatalf("seed fk tables: %v", err)
	}

	err = db.applyMigration(ctx, "9999_broken.sql", "-- pragma: foreign_keys=off\nDELETE FROM parent WHERE id = 1;")
	if err == nil || !strings.Contains(err.Error(), "foreign key violation") {
		t.Fatalf("applyMigration error = %v, want foreign key violation", err)
	}

	var applied int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = '9999_broken.sql'`).Scan(&applied); err != nil || applied != 0 {
		t.Fatalf("broken migration recorded in schema_migrations: count=%d err=%v", applied, err)
	}
	var parentCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM parent WHERE id = 1`).Scan(&parentCount); err != nil || parentCount != 1 {
		t.Fatalf("parent deletion was not rolled back: count=%d err=%v", parentCount, err)
	}
	var fkEnabled int
	if err := db.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fkEnabled); err != nil || fkEnabled != 1 {
		t.Fatalf("PRAGMA foreign_keys after rollback = %d err=%v, want 1", fkEnabled, err)
	}
}
