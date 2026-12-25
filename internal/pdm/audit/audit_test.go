package audit_test

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/storage"
)

func openTestDB(t *testing.T) *storage.DB {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "pdm.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return db
}

func TestRecordInsertsAppendOnlyEvent(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	err := audit.Record(ctx, db, audit.Event{
		Action:    "project.created",
		ActorID:   audit.Ptr(7),
		ScopeType: audit.ScopeProject,
		ScopeID:   audit.Ptr(11),
		Origin:    audit.OriginAPI,
		IPAddress: "127.0.0.1",
		Metadata:  map[string]any{"slug": "demo", "visibility": "private"},
	})
	if err != nil {
		t.Fatalf("Record: %v", err)
	}

	var action, scopeType, origin, ip, metadataJSON, createdAt string
	var actorID, scopeID int64
	err = db.QueryRowContext(ctx, `SELECT action, actor_id, scope_type, scope_id, origin, ip_address, metadata_json, created_at
		FROM audit_events`).Scan(&action, &actorID, &scopeType, &scopeID, &origin, &ip, &metadataJSON, &createdAt)
	if err != nil {
		t.Fatalf("load audit event: %v", err)
	}
	if action != "project.created" || actorID != 7 || scopeType != "project" || scopeID != 11 ||
		origin != "api" || ip != "127.0.0.1" || createdAt == "" {
		t.Fatalf("unexpected audit row: action=%q actor=%d scopeType=%q scopeID=%d origin=%q ip=%q createdAt=%q",
			action, actorID, scopeType, scopeID, origin, ip, createdAt)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataJSON), &metadata); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if metadata["slug"] != "demo" || metadata["visibility"] != "private" {
		t.Fatalf("unexpected metadata: %+v", metadata)
	}

	// The audit helper has no update/delete surface, and the database rejects them.
	if _, err := db.ExecContext(ctx, `UPDATE audit_events SET action = 'changed'`); err == nil {
		t.Fatal("expected UPDATE on audit_events to be rejected")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM audit_events`); err == nil {
		t.Fatal("expected DELETE on audit_events to be rejected")
	}
}

func TestRecordDefaultsMetadataToEmptyObject(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	if err := audit.Record(ctx, db, audit.Event{
		Action:    "system.started",
		ScopeType: audit.ScopeSystem,
		Origin:    audit.OriginAPI,
	}); err != nil {
		t.Fatalf("Record: %v", err)
	}
	var metadataJSON string
	if err := db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events`).Scan(&metadataJSON); err != nil {
		t.Fatalf("load metadata: %v", err)
	}
	if metadataJSON != "{}" {
		t.Fatalf("metadata_json = %q, want {}", metadataJSON)
	}
}

func TestRecordRejectsInvalidEvents(t *testing.T) {
	db := openTestDB(t)
	ctx := context.Background()

	cases := []audit.Event{
		{ScopeType: audit.ScopeSystem, Origin: audit.OriginAPI},
		{Action: "x", ScopeType: "unknown", Origin: audit.OriginAPI},
		{Action: "x", ScopeType: audit.ScopeProject, Origin: audit.OriginAPI},
		{Action: "x", ScopeType: audit.ScopeSystem, Origin: "cli"},
	}
	for _, event := range cases {
		if err := audit.Record(ctx, db, event); err == nil {
			t.Fatalf("expected error for invalid event %+v", event)
		}
	}
}
