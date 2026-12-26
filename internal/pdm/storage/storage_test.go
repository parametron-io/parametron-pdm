package storage

import (
	"context"
	"path/filepath"
	"testing"
)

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
		"work_item_comments", "work_item_reviews", "work_item_attachments", "notifications", "notification_outbox",
		"record_packages", "normalized_records", "normalized_record_inputs",
		"normalized_record_artifact_links", "record_package_raw_evidence", "record_package_artifact_files",
		"storage_quota_reservations", "repo_sync_plans", "webhook_endpoints", "notification_deliveries",
		"user_sessions", "user_api_tokens", "bootstrap_credentials", "runner_credentials", "schema_migrations",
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
	if applied != 19 {
		t.Fatalf("schema_migrations count = %d, want 19", applied)
	}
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
