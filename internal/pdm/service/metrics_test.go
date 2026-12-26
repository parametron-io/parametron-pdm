package service_test

import (
	"context"
	"testing"
	"time"

	"parametron/internal/pdm/service"
)

func TestOperationalMetricsCountsLocksJobsNotificationsStorageAndBackup(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	project := ownedProject(t, fx, fx.user, "metrics-project", "private")
	repo, err := fx.service.CreateRepository(ctx, fx.user, "metrics-project", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	now := time.Now().UTC()
	timestamp := now.Format(time.RFC3339Nano)
	activeExpiry := now.Add(time.Hour).Format(time.RFC3339Nano)
	expiredExpiry := now.Add(-time.Hour).Format(time.RFC3339Nano)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := fx.db.ExecContext(ctx, query, args...); err != nil {
			t.Fatalf("seed metrics fixture: %v\n%s", err, query)
		}
	}
	// One active and one expired lock.
	exec(`INSERT INTO file_locks (repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at) VALUES (?, ?, 'active-group', 'file', 'a.prm', ?, ?)`,
		repo.ID, fx.user.ID, activeExpiry, timestamp)
	exec(`INSERT INTO file_locks (repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at) VALUES (?, ?, 'expired-group', 'file', 'b.prm', ?, ?)`,
		repo.ID, fx.user.ID, expiredExpiry, timestamp)
	// Jobs in representative queued/running/passed/failed/canceled states.
	for _, status := range []string{"queued", "running", "passed", "failed", "canceled"} {
		exec(`INSERT INTO jobs (repo_id, commit_sha, trigger_event, workflow_name, status, created_at) VALUES (?, '0000000000000000000000000000000000000000', 'checkin', 'ci', ?, ?)`,
			repo.ID, status, timestamp)
	}
	// Notification outbox states.
	for i, status := range []string{"pending", "dispatched", "failed"} {
		exec(`INSERT INTO notification_outbox (project_id, event_type, dedup_key, payload_json, debounce_until, status, created_at, updated_at) VALUES (?, 'repo.checkin', ?, '{}', ?, ?, ?, ?)`,
			project.ID, "dedup-"+status, timestamp, status, timestamp, timestamp)
		_ = i
	}
	// One webhook endpoint and deliveries for each status, referencing pending outbox.
	var outboxID int64
	if err := fx.db.QueryRowContext(ctx, `SELECT id FROM notification_outbox WHERE dedup_key = 'dedup-pending'`).Scan(&outboxID); err != nil {
		t.Fatalf("load outbox id: %v", err)
	}
	exec(`INSERT INTO webhook_endpoints (project_id, slug, target_type, url_or_config_encrypted, secret_encrypted, is_enabled, created_at, updated_at) VALUES (?, 'hook', 'webhook', 'encrypted-config', '', 1, ?, ?)`,
		project.ID, timestamp, timestamp)
	var endpointID int64
	if err := fx.db.QueryRowContext(ctx, `SELECT id FROM webhook_endpoints WHERE project_id = ? AND slug = 'hook'`, project.ID).Scan(&endpointID); err != nil {
		t.Fatalf("load endpoint id: %v", err)
	}
	for _, status := range []string{"pending", "delivered", "failed"} {
		exec(`INSERT INTO notification_deliveries (project_id, outbox_id, endpoint_id, event_type, payload_json, status, next_attempt_at, created_at, updated_at) VALUES (?, ?, ?, 'repo.checkin', '{}', ?, ?, ?, ?)`,
			project.ID, outboxID, endpointID, status, timestamp, timestamp, timestamp)
	}
	// Prepared check-in intent, active quota reservation, and restore audit.
	exec(`INSERT INTO checkin_intents (idempotency_key, repo_id, request_hash, base_commit_sha, changes_json, status, created_at, updated_at) VALUES ('prepared-key', ?, 'hash', '0000000000000000000000000000000000000000', '[]', 'prepared', ?, ?)`,
		repo.ID, timestamp, timestamp)
	exec(`INSERT INTO storage_quota_reservations (project_id, repo_id, sha256, size_bytes, owner_kind, owner_key, expires_at, created_at) VALUES (?, ?, ?, 128, 'upload', 'upload:1', ?, ?)`,
		project.ID, repo.ID, "abc123", activeExpiry, timestamp)
	exec(`INSERT INTO audit_events (action, scope_type, origin, metadata_json, created_at) VALUES ('restore.completed', 'system', 'api', '{}', ?)`, timestamp)

	metrics, err := fx.service.GetOperationalMetrics(ctx)
	if err != nil {
		t.Fatalf("GetOperationalMetrics: %v", err)
	}
	if !metrics.DatabaseReady || metrics.Projects != 1 || metrics.Repositories != 2 ||
		metrics.LocksActive != 1 || metrics.LocksExpired != 1 ||
		metrics.JobsQueued != 1 || metrics.JobsRunning != 1 || metrics.JobsPassed != 1 || metrics.JobsFailed != 1 || metrics.JobsCanceled != 1 ||
		metrics.NotificationOutboxPending != 1 || metrics.NotificationOutboxDispatched != 1 || metrics.NotificationOutboxFailed != 1 ||
		metrics.NotificationDeliveriesPending != 1 || metrics.NotificationDeliveriesDelivered != 1 || metrics.NotificationDeliveriesFailed != 1 ||
		metrics.PreparedCheckinIntents != 1 || metrics.StorageQuotaReservations != 1 ||
		metrics.LastRestoreCompletedAt == nil || *metrics.LastRestoreCompletedAt != timestamp {
		t.Fatalf("unexpected operational metrics: %+v", metrics)
	}
}
