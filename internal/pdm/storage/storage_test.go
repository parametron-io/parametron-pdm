package storage

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func migrationPrefixBefore(t *testing.T, versions []string, prefix string) int {
	t.Helper()
	for index, version := range versions {
		if strings.HasPrefix(version, prefix) {
			return index
		}
	}
	t.Fatalf("migration prefix %s not found in %v", prefix, versions)
	return 0
}

func openTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(filepath.Join(t.TempDir(), "pdm.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

func TestMigrateCreatesCoreSchemaAndIsIdempotent(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}

	for _, table := range []string{
		"users", "projects", "repositories", "lfs_objects", "file_locks",
		"checkin_intents", "audit_events", "runners", "jobs", "artifacts", "job_tokens",
		"compiled_policies", "project_team_members", "repo_metadata_values", "repo_dependency_graph",
		"work_items", "work_item_metadata_values", "work_item_relations", "work_item_linked_paths",
		"work_item_comments", "work_item_reviews", "work_item_review_requests", "work_item_review_request_dismissals", "work_item_attachments", "notifications", "notification_outbox", "merge_intents",
		"record_packages", "normalized_records", "normalized_record_inputs",
		"normalized_record_artifact_links", "record_package_raw_evidence", "record_package_artifact_files",
		"storage_quota_reservations", "repo_sync_plans", "webhook_endpoints", "notification_deliveries",
		"user_sessions", "user_api_tokens", "bootstrap_credentials", "runner_credentials", "schema_migrations", "server_setup", "task_runs", "task_schedule_state", "server_webhooks", "server_webhook_events", "server_webhook_deliveries",
	} {
		var name string
		err := db.QueryRowContext(ctx,
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table,
		).Scan(&name)
		if err != nil {
			t.Fatalf("table %s not created: %v", table, err)
		}
	}

	var applied int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatalf("count schema_migrations: %v", err)
	}
	if applied != 32 {
		t.Fatalf("schema_migrations count = %d, want 32", applied)
	}
}

func TestMigration0020UpgradesLegacySchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy DB: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	versions, err := ExpectedMigrationVersions()
	if err != nil || len(versions) < 2 {
		t.Fatalf("ExpectedMigrationVersions = %v err=%v", versions, err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("create legacy schema_migrations: %v", err)
	}
	prefix := migrationPrefixBefore(t, versions, "0020_")
	for _, version := range versions[:prefix] {
		content, readErr := migrationFS.ReadFile("migrations/" + version)
		if readErr != nil {
			t.Fatalf("read migration %s: %v", version, readErr)
		}
		if _, execErr := db.ExecContext(ctx, string(content)); execErr != nil {
			t.Fatalf("apply legacy migration %s: %v", version, execErr)
		}
		if _, insertErr := db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, version, "2026-01-01T00:00:00Z"); insertErr != nil {
			t.Fatalf("record legacy migration %s: %v", version, insertErr)
		}
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, is_instance_admin, created_at)
		 VALUES ('legacy-user', 'legacy-user@example.test', 'hash', 0, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy user: %v", err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate legacy 0019 schema: %v", err)
	}
	var applied int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil || applied != len(versions) {
		t.Fatalf("schema_migrations count=%d want=%d err=%v", applied, len(versions), err)
	}
	for _, table := range []string{"work_item_review_requests", "work_item_review_request_dismissals"} {
		if _, err := db.ExecContext(ctx, `SELECT COUNT(*) FROM `+table); err != nil {
			t.Fatalf("expected migrated table %s: %v", table, err)
		}
	}
	var legacyUsers int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE username = 'legacy-user'`).Scan(&legacyUsers); err != nil || legacyUsers != 1 {
		t.Fatalf("legacy user preserved count=%d err=%v", legacyUsers, err)
	}
}

func TestMigration0021UpgradesLegacySchemaWithMergeIntents(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-0020.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy DB: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	versions, err := ExpectedMigrationVersions()
	if err != nil || len(versions) < 2 {
		t.Fatalf("ExpectedMigrationVersions = %v err=%v", versions, err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("create legacy schema_migrations: %v", err)
	}
	prefix := migrationPrefixBefore(t, versions, "0021_")
	for _, version := range versions[:prefix] {
		content, readErr := migrationFS.ReadFile("migrations/" + version)
		if readErr != nil {
			t.Fatalf("read migration %s: %v", version, readErr)
		}
		if _, execErr := db.ExecContext(ctx, string(content)); execErr != nil {
			t.Fatalf("apply legacy migration %s: %v", version, execErr)
		}
		if _, insertErr := db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, version, "2026-01-01T00:00:00Z"); insertErr != nil {
			t.Fatalf("record legacy migration %s: %v", version, insertErr)
		}
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, is_instance_admin, created_at)
		 VALUES ('legacy-user', 'legacy-user@example.test', 'hash', 0, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy user: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO projects (slug, name, owner_id, visibility, created_at)
		 VALUES ('legacy-proj', 'Legacy', 1, 'private', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy project: %v", err)
	}
	var projectID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM projects WHERE slug = 'legacy-proj'`).Scan(&projectID); err != nil {
		t.Fatalf("load legacy project id: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO repositories (project_id, slug, created_at) VALUES (?, 'legacy-repo', '2026-01-01T00:00:00Z')`, projectID); err != nil {
		t.Fatalf("seed legacy repo: %v", err)
	}
	var repoID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM repositories WHERE slug = 'legacy-repo'`).Scan(&repoID); err != nil {
		t.Fatalf("load legacy repo id: %v", err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate legacy 0020 schema: %v", err)
	}
	var applied int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&applied); err != nil || applied != len(versions) {
		t.Fatalf("schema_migrations count=%d want=%d err=%v", applied, len(versions), err)
	}
	for _, table := range []string{"merge_intents"} {
		if _, err := db.ExecContext(ctx, `SELECT COUNT(*) FROM `+table); err != nil {
			t.Fatalf("expected migrated table %s: %v", table, err)
		}
	}
	var indexes int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name IN ('idx_merge_intents_status','idx_merge_intents_pending_work_item','idx_merge_intents_pending_branch')`).Scan(&indexes); err != nil || indexes != 3 {
		t.Fatalf("merge_intents index count=%d err=%v", indexes, err)
	}
	var legacyUsers int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE username = 'legacy-user'`).Scan(&legacyUsers); err != nil || legacyUsers != 1 {
		t.Fatalf("legacy user preserved count=%d err=%v", legacyUsers, err)
	}
}

func TestMigration0022UpgradesLegacyNotificationDedupKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-0021.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy DB: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	versions, err := ExpectedMigrationVersions()
	if err != nil || len(versions) < 2 {
		t.Fatalf("ExpectedMigrationVersions = %v err=%v", versions, err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("create legacy schema_migrations: %v", err)
	}
	prefix := migrationPrefixBefore(t, versions, "0022_")
	for _, version := range versions[:prefix] {
		content, readErr := migrationFS.ReadFile("migrations/" + version)
		if readErr != nil {
			t.Fatalf("read migration %s: %v", version, readErr)
		}
		if _, execErr := db.ExecContext(ctx, string(content)); execErr != nil {
			t.Fatalf("apply legacy migration %s: %v", version, execErr)
		}
		if _, insertErr := db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, version, "2026-01-01T00:00:00Z"); insertErr != nil {
			t.Fatalf("record legacy migration %s: %v", version, insertErr)
		}
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, is_instance_admin, created_at)
		 VALUES ('legacy-user', 'legacy-user@example.test', 'hash', 0, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy user: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO projects (slug, name, owner_id, visibility, created_at)
		 VALUES ('legacy-proj', 'Legacy', 1, 'private', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy project: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO notification_outbox
			(project_id, event_type, dedup_key, payload_json, debounce_until, status, retry_count, last_error, created_at, updated_at)
		 VALUES
			(1, 'pr.merged', 'project:1:rule:pr-updates:event:pr.merged:actor:1:target:work_item:1',
			 '{"event_type":"pr.merged","project_id":1,"repo_id":7,"actor_id":1,"target_type":"work_item","target_id":"1","rule_name":"pr-updates"}',
			 '2026-01-01T00:00:45Z', 'pending', 0, '', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z'),
			(1, 'project.updated', 'project:1:rule:project-updates:event:project.updated:actor:1:target:project:1',
			 '{"event_type":"project.updated","project_id":1,"actor_id":1,"target_type":"project","target_id":"1","rule_name":"project-updates"}',
			 '2026-01-01T00:00:45Z', 'pending', 0, '', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy outbox rows: %v", err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate legacy 0021 schema: %v", err)
	}
	rows, err := db.QueryContext(ctx, `SELECT dedup_key, status, debounce_until FROM notification_outbox ORDER BY id`)
	if err != nil {
		t.Fatalf("query migrated outbox: %v", err)
	}
	defer rows.Close()
	got := []string{}
	for rows.Next() {
		var key, status, debounce string
		if err := rows.Scan(&key, &status, &debounce); err != nil {
			t.Fatalf("scan migrated outbox: %v", err)
		}
		if status != "pending" || debounce != "2026-01-01T00:00:45Z" {
			t.Fatalf("migrated outbox row changed status/debounce: key=%s status=%s debounce=%s", key, status, debounce)
		}
		got = append(got, key)
	}
	want := []string{
		"project:1:repo:7:rule:pr-updates:event:pr.merged:actor:1:target:work_item:1",
		"project:1:repo:0:rule:project-updates:event:project.updated:actor:1:target:project:1",
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("migrated dedup keys = %v, want %v", got, want)
	}
}

func TestMigration0023BackfillsSetupMarkerForRealAdmin(t *testing.T) {
	seedPrefix := func(t *testing.T) (*DB, context.Context) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "legacy-0022.db")
		db, err := Open(path)
		if err != nil {
			t.Fatalf("Open legacy DB: %v", err)
		}
		ctx := context.Background()
		versions, err := ExpectedMigrationVersions()
		if err != nil {
			t.Fatalf("ExpectedMigrationVersions: %v", err)
		}
		if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
			t.Fatalf("create legacy schema_migrations: %v", err)
		}
		prefix := migrationPrefixBefore(t, versions, "0023_")
		for _, version := range versions[:prefix] {
			content, readErr := migrationFS.ReadFile("migrations/" + version)
			if readErr != nil {
				t.Fatalf("read migration %s: %v", version, readErr)
			}
			if _, execErr := db.ExecContext(ctx, string(content)); execErr != nil {
				t.Fatalf("apply legacy migration %s: %v", version, execErr)
			}
			if _, insertErr := db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, version, "2026-01-01T00:00:00Z"); insertErr != nil {
				t.Fatalf("record legacy migration %s: %v", version, insertErr)
			}
		}
		return db, ctx
	}
	t.Run("active real administrator sets marker", func(t *testing.T) {
		db, ctx := seedPrefix(t)
		defer db.Close()
		if _, err := db.ExecContext(ctx,
			`INSERT INTO users (username, email, password_hash, is_instance_admin, created_at)
			 VALUES ('root', 'root@example.test', 'real-hash', 1, '2026-01-01T00:00:00Z')`); err != nil {
			t.Fatalf("seed real admin: %v", err)
		}
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_setup WHERE id = 1`).Scan(&count); err != nil || count != 1 {
			t.Fatalf("setup marker count=%d err=%v", count, err)
		}
	})
	t.Run("bootstrap empty-hash admin does not set marker", func(t *testing.T) {
		db, ctx := seedPrefix(t)
		defer db.Close()
		if _, err := db.ExecContext(ctx,
			`INSERT INTO users (username, email, password_hash, is_instance_admin, created_at)
			 VALUES ('admin', 'admin@parametron.local', '', 1, '2026-01-01T00:00:00Z')`); err != nil {
			t.Fatalf("seed bootstrap admin: %v", err)
		}
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_setup WHERE id = 1`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("setup marker count=%d err=%v want 0", count, err)
		}
	})
	t.Run("disabled real administrator does not set marker", func(t *testing.T) {
		db, ctx := seedPrefix(t)
		defer db.Close()
		if _, err := db.ExecContext(ctx,
			`INSERT INTO users (username, email, password_hash, is_instance_admin, disabled_at, created_at)
			 VALUES ('root', 'root@example.test', 'real-hash', 1, '2026-01-02T00:00:00Z', '2026-01-01T00:00:00Z')`); err != nil {
			t.Fatalf("seed disabled admin: %v", err)
		}
		if err := db.Migrate(ctx); err != nil {
			t.Fatalf("Migrate: %v", err)
		}
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_setup WHERE id = 1`).Scan(&count); err != nil || count != 0 {
			t.Fatalf("setup marker count=%d err=%v want 0", count, err)
		}
	})
}

func TestForeignKeysAreEnforced(t *testing.T) {
	db := openTestDB(t)
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO repositories (project_id, slug, created_at) VALUES (999, 'orphan', '2026-01-01T00:00:00Z')`,
	)
	if err == nil {
		t.Fatal("expected foreign key rejection for missing project")
	}
}

func TestAuditEventsAreAppendOnly(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	_, err := db.ExecContext(ctx, `INSERT INTO audit_events
		(action, actor_id, scope_type, scope_id, origin, metadata_json, created_at)
		VALUES ('lock_acquired', 1, 'repo', 1, 'studio', '{}', '2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatalf("insert audit event: %v", err)
	}

	if _, err := db.ExecContext(ctx, `UPDATE audit_events SET action = 'tampered'`); err == nil {
		t.Fatal("expected UPDATE on audit_events to be rejected")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM audit_events`); err == nil {
		t.Fatal("expected DELETE on audit_events to be rejected")
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events`).Scan(&count); err != nil {
		t.Fatalf("count audit_events: %v", err)
	}
	if count != 1 {
		t.Fatalf("audit_events count = %d, want 1", count)
	}
}

func TestMigration0032BackfillsJobQueuedAt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy-0031.db")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open legacy DB: %v", err)
	}
	defer db.Close()
	ctx := context.Background()
	versions, err := ExpectedMigrationVersions()
	if err != nil || len(versions) < 2 {
		t.Fatalf("ExpectedMigrationVersions = %v err=%v", versions, err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version TEXT PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("create legacy schema_migrations: %v", err)
	}
	prefix := migrationPrefixBefore(t, versions, "0032_")
	for _, version := range versions[:prefix] {
		content, readErr := migrationFS.ReadFile("migrations/" + version)
		if readErr != nil {
			t.Fatalf("read migration %s: %v", version, readErr)
		}
		if _, execErr := db.ExecContext(ctx, string(content)); execErr != nil {
			t.Fatalf("apply legacy migration %s: %v", version, execErr)
		}
		if _, insertErr := db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, version, "2026-01-01T00:00:00Z"); insertErr != nil {
			t.Fatalf("record legacy migration %s: %v", version, insertErr)
		}
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, is_instance_admin, created_at)
		 VALUES ('legacy-user', 'legacy-user@example.test', 'hash', 0, '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy user: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO projects (slug, name, owner_id, visibility, created_at)
		 VALUES ('legacy-proj', 'Legacy', 1, 'private', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy project: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO repositories (project_id, slug, default_branch, visibility, created_at)
		 VALUES (1, 'legacy-repo', 'main', 'private', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy repo: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO jobs (repo_id, commit_sha, trigger_event, workflow_name, executor, required_engine_version,
		 required_adapters_json, job_definition_json, required_capabilities_json, status, created_at)
		 VALUES (1, 'legacy-sha', 'checkin', 'ci', 'engine', '', '[]', '{}', '[]', 'queued', '2026-12-01T12:00:00Z')`); err != nil {
		t.Fatalf("seed legacy job: %v", err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate legacy 0031 schema: %v", err)
	}
	var queuedAt string
	if err := db.QueryRowContext(ctx, `SELECT queued_at FROM jobs WHERE id = 1`).Scan(&queuedAt); err != nil {
		t.Fatalf("read backfilled queued_at: %v", err)
	}
	if queuedAt != "2026-12-01T12:00:00Z" {
		t.Fatalf("backfilled queued_at = %q, want created_at", queuedAt)
	}
}
