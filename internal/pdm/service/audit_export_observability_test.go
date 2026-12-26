package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func TestAuditEventQueryFiltersPaginationAndStreaming(t *testing.T) {
	fx, owner, alice, _, _, _, project, repo := externalEndpointFixture(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 27, 19, 0, 0, 0, time.UTC)
	// Add deterministic scoped actions for filter assertions.
	for i, event := range []audit.Event{
		{Action: "test.project_event", ScopeType: audit.ScopeProject, ScopeID: audit.Ptr(project.ID), Origin: audit.OriginAPI,
			Metadata: map[string]any{"n": 1}, CreatedAt: base.Add(time.Second)},
		{Action: "test.repo_event", ScopeType: audit.ScopeRepo, ScopeID: audit.Ptr(repo.ID), Origin: audit.OriginAPI,
			Metadata: map[string]any{"n": 2}, CreatedAt: base.Add(2 * time.Second)},
		{Action: "test.project_second", ScopeType: audit.ScopeProject, ScopeID: audit.Ptr(project.ID), Origin: audit.OriginAPI,
			Metadata: map[string]any{"n": 3}, CreatedAt: base.Add(3 * time.Second)},
		{Action: "test.system_event", ScopeType: audit.ScopeSystem, Origin: audit.OriginAPI,
			Metadata: map[string]any{"n": 4}, CreatedAt: base.Add(4 * time.Second)},
	} {
		if err := fx.store.RecordAuditEvent(ctx, event); err != nil {
			t.Fatalf("record audit %d: %v", i, err)
		}
	}
	all, total, err := fx.service.QueryProjectAuditEvents(ctx, owner, "notify", service.AuditEventQuery{})
	if err != nil || total < 4 || len(all) != total {
		t.Fatalf("QueryProjectAuditEvents all len=%d total=%d err=%v", len(all), total, err)
	}
	for i := 1; i < len(all); i++ {
		if all[i-1].ID >= all[i].ID {
			t.Fatalf("audit events not strictly ascending: %d >= %d", all[i-1].ID, all[i].ID)
		}
	}
	// System events are never visible through the project audit surface.
	for _, event := range all {
		if event.Action == "test.system_event" {
			t.Fatal("system-scoped event leaked into project audit query")
		}
	}
	filtered, total, err := fx.service.QueryProjectAuditEvents(ctx, owner, "notify", service.AuditEventQuery{Action: "test.project_event"})
	if err != nil || total != 1 || len(filtered) != 1 || filtered[0].Action != "test.project_event" {
		t.Fatalf("action filter = %+v total=%d err=%v", filtered, total, err)
	}
	projectOnly, total, err := fx.service.QueryProjectAuditEvents(ctx, owner, "notify", service.AuditEventQuery{ScopeType: "project", ScopeID: &project.ID})
	if err != nil || total < 2 || len(projectOnly) != total {
		t.Fatalf("project scope filter = %+v total=%d err=%v", projectOnly, total, err)
	}
	seenProjectActions := map[string]bool{}
	for _, event := range projectOnly {
		if event.ScopeType != "project" || event.ScopeID == nil || *event.ScopeID != project.ID {
			t.Fatalf("unexpected project-scoped event: %+v", event)
		}
		seenProjectActions[event.Action] = true
	}
	if !seenProjectActions["test.project_event"] || !seenProjectActions["test.project_second"] {
		t.Fatalf("project filter missing custom actions: %+v", seenProjectActions)
	}
	scopeID := repo.ID
	repoOnly, total, err := fx.service.QueryProjectAuditEvents(ctx, owner, "notify", service.AuditEventQuery{ScopeType: "repo", ScopeID: &scopeID})
	if err != nil || total < 1 {
		t.Fatalf("repo scope filter total=%d err=%v", total, err)
	}
	for _, event := range repoOnly {
		if event.ScopeType != "repo" || event.ScopeID == nil || *event.ScopeID != repo.ID {
			t.Fatalf("unexpected repo event: %+v", event)
		}
	}
	page, total, err := fx.service.QueryProjectAuditEvents(ctx, owner, "notify", service.AuditEventQuery{Limit: 2, Offset: 1})
	if err != nil || len(page) != 2 || total != len(all) || page[0].ID != all[1].ID || page[1].ID != all[2].ID {
		t.Fatalf("pagination = %+v total=%d err=%v", page, total, err)
	}
	// Streaming honors filters/limits and calls start only after authorization.
	started := false
	streamed := make([]model.AuditEvent, 0)
	err = fx.service.StreamProjectAuditEvents(ctx, owner, "notify", service.AuditEventQuery{Action: "test.project_", Limit: 10}, func() error {
		started = true
		return nil
	}, func(event model.AuditEvent) error {
		streamed = append(streamed, event)
		return nil
	})
	if err != nil || !started || len(streamed) != 0 {
		// action is exact equality, not prefix, so no rows match.
		if err != nil || !started || len(streamed) != 0 {
			t.Fatalf("prefix action stream = %+v started=%v err=%v", streamed, started, err)
		}
	}
	started = false
	streamed = streamed[:0]
	err = fx.service.StreamProjectAuditEvents(ctx, owner, "notify", service.AuditEventQuery{ScopeType: "project", Limit: 1, Offset: 1}, func() error {
		started = true
		return nil
	}, func(event model.AuditEvent) error {
		streamed = append(streamed, event)
		return nil
	})
	if err != nil || !started || len(streamed) != 1 || streamed[0].ID != projectOnly[1].ID {
		t.Fatalf("filtered stream = %+v started=%v err=%v", streamed, started, err)
	}
	// Validation and authorization failures.
	for _, query := range []service.AuditEventQuery{
		{ScopeType: "system"}, {Limit: -1}, {Limit: 1001}, {Offset: -1}, {ScopeID: int64Ptr(0)},
	} {
		if _, _, err := fx.service.QueryProjectAuditEvents(ctx, owner, "notify", query); model.Code(err) != "invalid_request" {
			t.Fatalf("invalid query %+v code = %q", query, model.Code(err))
		}
	}
	if _, _, err := fx.service.QueryProjectAuditEvents(ctx, alice, "notify", service.AuditEventQuery{}); model.Code(err) != "forbidden" {
		t.Fatalf("non-admin audit query code = %q", model.Code(err))
	}
	started = false
	err = fx.service.StreamProjectAuditEvents(ctx, alice, "notify", service.AuditEventQuery{}, func() error {
		started = true
		return nil
	}, func(model.AuditEvent) error { return nil })
	if model.Code(err) != "forbidden" || started {
		t.Fatalf("non-admin stream code=%q started=%v", model.Code(err), started)
	}
	streamErr := errors.New("writer failed")
	err = fx.service.StreamProjectAuditEvents(ctx, owner, "notify", service.AuditEventQuery{}, func() error { return nil }, func(model.AuditEvent) error {
		return streamErr
	})
	if !errors.Is(err, streamErr) {
		t.Fatalf("stream callback error = %v, want writer failure", err)
	}
}

func TestNotificationObservabilityRedactionFiltersAuditLinksAndRBAC(t *testing.T) {
	fx, owner, alice, _, _, dave, project, _ := externalEndpointFixture(t)
	ctx := context.Background()
	clearNotificationTables(t, fx)
	endpoint, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "obs-hook", TargetType: "webhook", Secret: "obs-secret-value",
		Config: map[string]any{"url": "https://hooks.example.test/obs?token=url-secret-value"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("create endpoint: %v", err)
	}
	now := time.Date(2026, 12, 27, 20, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	secretPayload := `{"event_type":"issue.opened","rule":"issue-updates","project_slug":"notify","repo_slug":"part-x","summary":"opened issue","secret":"payload-secret-value","url":"https://hooks.example.test/obs?token=url-secret-value","config":{"token":"config-token"},"nested":{"password":"nested-password","safe":"nested-kept"},"recipients":["alice"],"safe":"kept"}`
	deliveryPayload := `{"event_type":"issue.opened","url":"https://hooks.example.test/obs?token=url-secret-value","secret":"delivery-secret-value","safe":"visible"}`
	// Seed one pending/dispatched outbox and one failed delivery plus matching audit events.
	var outboxID int64
	if err := fx.db.QueryRowContext(ctx, `INSERT INTO notification_outbox
		(project_id, event_type, dedup_key, payload_json, debounce_until, status, retry_count, last_error, created_at, updated_at, dispatched_at)
		VALUES (?, 'issue.opened', 'dedup-obs-1', ?, ?, 'dispatched', 1, 'outbox-error-sensitive', ?, ?, ?) RETURNING id`,
		project.ID, secretPayload, now, now, now, now).Scan(&outboxID); err != nil {
		t.Fatalf("insert outbox: %v", err)
	}
	var deliveryID int64
	if err := fx.db.QueryRowContext(ctx, `INSERT INTO notification_deliveries
		(project_id, outbox_id, endpoint_id, event_type, rule_name, payload_json, status, attempt_count, next_attempt_at, last_error, delivered_at, created_at, updated_at)
		VALUES (?, ?, ?, 'issue.opened', 'issue-updates', ?, 'failed', 3, ?, 'webhook_target_denied: secret endpoint url https://hooks.example.test/obs', ?, ?, ?) RETURNING id`,
		project.ID, outboxID, endpoint.ID, deliveryPayload, now, now, now, now).Scan(&deliveryID); err != nil {
		t.Fatalf("insert delivery: %v", err)
	}
	if err := fx.store.RecordAuditEvent(ctx, audit.Event{
		Action: "notification.dispatched", ScopeType: audit.ScopeProject, ScopeID: audit.Ptr(project.ID), Origin: audit.OriginAPI,
		Metadata: map[string]any{"outboxId": outboxID, "eventType": "issue.opened"}, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("record outbox audit: %v", err)
	}
	if err := fx.store.RecordAuditEvent(ctx, audit.Event{
		Action: "notification.webhook_failed", ScopeType: audit.ScopeProject, ScopeID: audit.Ptr(project.ID), Origin: audit.OriginAPI,
		Metadata: map[string]any{"deliveryId": deliveryID, "error": "[REDACTED]"}, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("record delivery audit: %v", err)
	}
	var expectedOutboxAudit, expectedDeliveryAudit int64
	if err := fx.db.QueryRowContext(ctx, `SELECT id FROM audit_events WHERE action = 'notification.dispatched' ORDER BY id DESC LIMIT 1`).Scan(&expectedOutboxAudit); err != nil {
		t.Fatalf("load outbox audit: %v", err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT id FROM audit_events WHERE action = 'notification.webhook_failed' ORDER BY id DESC LIMIT 1`).Scan(&expectedDeliveryAudit); err != nil {
		t.Fatalf("load delivery audit: %v", err)
	}

	outboxList, err := fx.service.ListNotificationOutboxObservations(ctx, owner, "notify", service.NotificationOutboxQuery{Limit: 10})
	if err != nil || outboxList.Total != 1 || len(outboxList.Outbox) != 1 {
		t.Fatalf("outbox observations = %+v err=%v", outboxList, err)
	}
	outbox := outboxList.Outbox[0]
	if outbox.ID != outboxID || outbox.Status != "dispatched" || outbox.RetryCount != 1 || outbox.DeliveryCount != 1 ||
		outbox.FailureCode != "delivery_failed" || outbox.LastError != "delivery failed" ||
		outbox.AuditEventID == nil || *outbox.AuditEventID != expectedOutboxAudit || outbox.AuditAction != "notification.dispatched" {
		t.Fatalf("outbox observation = %+v", outbox)
	}
	outboxJSON, _ := json.Marshal(outboxList)
	for _, secret := range []string{"payload-secret-value", "url-secret-value", "config-token", "nested-password", "outbox-error-sensitive", "obs-secret-value", "hooks.example.test"} {
		if strings.Contains(string(outboxJSON), secret) {
			t.Fatalf("outbox observation leaked %q: %s", secret, outboxJSON)
		}
	}
	if outbox.Payload["event_type"] != "issue.opened" || outbox.Payload["rule"] != "issue-updates" || outbox.Payload["safe"] != "kept" ||
		outbox.Payload["secret"] != "[REDACTED]" || outbox.Payload["url"] != "[REDACTED]" || outbox.Payload["recipients"] != "[REDACTED]" {
		t.Fatalf("outbox redacted payload = %+v", outbox.Payload)
	}
	nested, _ := outbox.Payload["nested"].(map[string]any)
	if nested["password"] != "[REDACTED]" || nested["safe"] != "nested-kept" {
		t.Fatalf("nested payload redaction = %+v", nested)
	}

	deliveries, err := fx.service.ListNotificationDeliveriesObservations(ctx, owner, "notify", service.NotificationDeliveryQuery{Limit: 10})
	if err != nil || deliveries.Total != 1 || len(deliveries.Deliveries) != 1 {
		t.Fatalf("delivery observations = %+v err=%v", deliveries, err)
	}
	delivery := deliveries.Deliveries[0]
	if delivery.ID != deliveryID || delivery.EndpointSlug != "obs-hook" || delivery.EndpointTargetType != "webhook" ||
		delivery.Status != "failed" || !delivery.Terminal || delivery.AttemptCount != 3 || delivery.MaxAttempts != 3 ||
		delivery.NextAttemptAt != now || delivery.FailureCode != "webhook_target_denied" || delivery.LastError != "webhook_target_denied" ||
		delivery.AuditEventID == nil || *delivery.AuditEventID != expectedDeliveryAudit || delivery.AuditAction != "notification.webhook_failed" {
		t.Fatalf("delivery observation = %+v", delivery)
	}
	deliveryJSON, _ := json.Marshal(deliveries)
	for _, secret := range []string{"delivery-secret-value", "url-secret-value", "hooks.example.test", "obs-secret-value"} {
		if strings.Contains(string(deliveryJSON), secret) {
			t.Fatalf("delivery observation leaked %q: %s", secret, deliveryJSON)
		}
	}
	if delivery.Payload["safe"] != "visible" || delivery.Payload["secret"] != "[REDACTED]" || delivery.Payload["url"] != "[REDACTED]" {
		t.Fatalf("delivery redacted payload = %+v", delivery.Payload)
	}

	// Filters and bounded pagination.
	if filtered, err := fx.service.ListNotificationDeliveriesObservations(ctx, owner, "notify", service.NotificationDeliveryQuery{
		Status: "failed", EventType: "issue.opened", EndpointID: endpoint.ID, EndpointSlug: "obs-hook", OutboxID: outboxID,
	}); err != nil || filtered.Total != 1 || len(filtered.Deliveries) != 1 {
		t.Fatalf("delivery filters = %+v err=%v", filtered, err)
	}
	if filtered, err := fx.service.ListNotificationDeliveriesObservations(ctx, owner, "notify", service.NotificationDeliveryQuery{Status: "delivered"}); err != nil || filtered.Total != 0 || len(filtered.Deliveries) != 0 {
		t.Fatalf("delivery status mismatch = %+v err=%v", filtered, err)
	}
	if filtered, err := fx.service.ListNotificationOutboxObservations(ctx, owner, "notify", service.NotificationOutboxQuery{
		Status: "dispatched", EventType: "issue.opened", EndpointID: endpoint.ID,
	}); err != nil || filtered.Total != 1 || len(filtered.Outbox) != 1 {
		t.Fatalf("outbox filters = %+v err=%v", filtered, err)
	}
	if filtered, err := fx.service.ListNotificationOutboxObservations(ctx, owner, "notify", service.NotificationOutboxQuery{Status: "pending"}); err != nil || filtered.Total != 0 {
		t.Fatalf("outbox pending filter = %+v err=%v", filtered, err)
	}
	// Stored/transitional classification through service lists for invalid filters.
	for _, query := range []service.NotificationOutboxQuery{{Status: "bogus"}, {Limit: 201}, {Offset: -1}, {EndpointID: -1}} {
		if _, err := fx.service.ListNotificationOutboxObservations(ctx, owner, "notify", query); model.Code(err) != "invalid_request" {
			t.Fatalf("invalid outbox query %+v code = %q", query, model.Code(err))
		}
	}
	for _, query := range []service.NotificationDeliveryQuery{{Status: "bogus"}, {Limit: 201}, {EndpointSlug: "Bad Slug"}, {OutboxID: -1}} {
		if _, err := fx.service.ListNotificationDeliveriesObservations(ctx, owner, "notify", query); model.Code(err) != "invalid_request" {
			t.Fatalf("invalid delivery query %+v code = %q", query, model.Code(err))
		}
	}
	// RBAC: mechanical/read-only and outsiders are forbidden.
	if _, err := fx.service.ListNotificationOutboxObservations(ctx, alice, "notify", service.NotificationOutboxQuery{}); model.Code(err) != "forbidden" {
		t.Fatalf("alice outbox code = %q", model.Code(err))
	}
	if _, err := fx.service.ListNotificationDeliveriesObservations(ctx, alice, "notify", service.NotificationDeliveryQuery{}); model.Code(err) != "forbidden" {
		t.Fatalf("alice deliveries code = %q", model.Code(err))
	}
	if _, err := fx.service.ListNotificationDeliveriesObservations(ctx, dave, "notify", service.NotificationDeliveryQuery{}); model.Code(err) != "forbidden" {
		t.Fatalf("dave deliveries code = %q", model.Code(err))
	}
}
