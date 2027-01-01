package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

func TestAuditEventsJSONLExportFiltersAuthorizationAndHeaders(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	owner, err := env.st.CreateUserWithRole(ctx, "owner", "owner@example.test", model.RoleManager)
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	alice, err := env.st.CreateUser(ctx, "alice", "alice@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	dave, err := env.st.CreateUser(ctx, "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["owner-token"] = owner
	tokens["alice-token"] = alice
	tokens["dave-token"] = dave
	rec := env.request(t, http.MethodPost, "/api/v1/projects", "owner-token", map[string]any{"slug": "work", "name": "Work"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	var project model.Project
	_ = json.Unmarshal(rec.Body.Bytes(), &project)
	rec = env.request(t, http.MethodPost, "/api/v1/projects/work/repos", "owner-token", map[string]any{"slug": "part-x"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	var repo model.Repository
	_ = json.Unmarshal(rec.Body.Bytes(), &repo)
	rec = env.request(t, http.MethodPut, "/api/v1/projects/work/teams/mechanical/members", "owner-token", map[string]any{"user_ids": []int64{alice.ID}})
	if rec.Code != http.StatusOK {
		t.Fatalf("assign mechanical status=%d body=%s", rec.Code, rec.Body.String())
	}
	base := time.Date(2026, 12, 27, 21, 0, 0, 0, time.UTC)
	for i, event := range []audit.Event{
		{Action: "test.export_project", ScopeType: audit.ScopeProject, ScopeID: audit.Ptr(project.ID), Origin: audit.OriginAPI, Metadata: map[string]any{"i": 0}, CreatedAt: base.Add(time.Second)},
		{Action: "test.export_repo", ScopeType: audit.ScopeRepo, ScopeID: audit.Ptr(repo.ID), Origin: audit.OriginAPI, Metadata: map[string]any{"i": 1}, CreatedAt: base.Add(2 * time.Second)},
	} {
		if err := env.st.RecordAuditEvent(ctx, event); err != nil {
			t.Fatalf("record audit %d: %v", i, err)
		}
	}

	// JSON response remains compatible and adds total/limit/offset pagination metadata.
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/audit-events", "owner-token", nil)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("audit JSON status=%d headers=%v body=%s", rec.Code, rec.Header(), rec.Body.String())
	}
	var jsonResult auditEventsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &jsonResult); err != nil || len(jsonResult.Events) == 0 ||
		jsonResult.Total != len(jsonResult.Events) || jsonResult.Limit != 0 || jsonResult.Offset != 0 {
		t.Fatalf("audit JSON result = %+v err=%v", jsonResult, err)
	}
	for i := 1; i < len(jsonResult.Events); i++ {
		if jsonResult.Events[i-1].ID >= jsonResult.Events[i].ID {
			t.Fatalf("JSON audit events not ascending: %d >= %d", jsonResult.Events[i-1].ID, jsonResult.Events[i].ID)
		}
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/audit-events?action=test.export_project&limit=1&offset=0&scope=project&scope_id="+strconv.FormatInt(project.ID, 10), "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered audit JSON status=%d body=%s", rec.Code, rec.Body.String())
	}
	var filteredJSON auditEventsResponse
	_ = json.Unmarshal(rec.Body.Bytes(), &filteredJSON)
	if filteredJSON.Total != 1 || len(filteredJSON.Events) != 1 || filteredJSON.Events[0].Action != "test.export_project" ||
		filteredJSON.Limit != 1 || filteredJSON.Offset != 0 {
		t.Fatalf("filtered audit JSON = %+v", filteredJSON)
	}

	// JSONL streaming export headers and deterministic line format/order.
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/audit-events?format=jsonl", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("audit JSONL status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "application/x-ndjson; charset=utf-8" ||
		rec.Header().Get("Content-Disposition") != `attachment; filename="parametron-pdm-audit-work.jsonl"` ||
		rec.Header().Get("Cache-Control") != "no-store" || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected JSONL headers: %v", rec.Header())
	}
	body := rec.Body.String()
	if !strings.HasSuffix(body, "\n") {
		t.Fatal("JSONL body must end with newline")
	}
	lines := strings.Split(strings.TrimSuffix(body, "\n"), "\n")
	if len(lines) != jsonResult.Total {
		t.Fatalf("JSONL line count=%d, want total=%d", len(lines), jsonResult.Total)
	}
	previousID := int64(0)
	for _, line := range lines {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "[") {
			t.Fatalf("invalid JSONL line: %q", line)
		}
		var event model.AuditEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatalf("JSONL line is not a valid audit event object: %v line=%q", err, line)
		}
		if event.ID <= previousID || event.Action == "" || event.ScopeType == "" || len(event.Metadata) == 0 {
			t.Fatalf("unexpected JSONL event: %+v previous=%d", event, previousID)
		}
		previousID = event.ID
	}
	// Filtered/paginated export and export alias.
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/audit-events?format=jsonl&action=test.export_repo&scope=repo&scope_id="+strconv.FormatInt(repo.ID, 10)+"&limit=1&offset=0", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered JSONL status=%d body=%s", rec.Code, rec.Body.String())
	}
	filteredLines := strings.Split(strings.TrimSpace(rec.Body.String()), "\n")
	if len(filteredLines) != 1 {
		t.Fatalf("filtered JSONL lines = %d, want 1", len(filteredLines))
	}
	var filteredEvent model.AuditEvent
	_ = json.Unmarshal([]byte(filteredLines[0]), &filteredEvent)
	if filteredEvent.Action != "test.export_repo" || filteredEvent.ScopeType != "repo" {
		t.Fatalf("filtered JSONL event = %+v", filteredEvent)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/audit-events/export?action=project.created", "owner-token", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/x-ndjson; charset=utf-8" ||
		!strings.Contains(rec.Body.String(), `"action":"project.created"`) {
		t.Fatalf("export alias status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Accept negotiation selects JSONL on the existing endpoint.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/projects/work/audit-events?limit=1", nil)
	req.Header.Set("Authorization", "Bearer owner-token")
	req.Header.Set("Accept", "application/x-ndjson")
	negotiated := httptest.NewRecorder()
	env.handler.ServeHTTP(negotiated, req)
	if negotiated.Code != http.StatusOK || negotiated.Header().Get("Content-Type") != "application/x-ndjson; charset=utf-8" {
		t.Fatalf("Accept negotiation status=%d headers=%v", negotiated.Code, negotiated.Header())
	}
	// Authorization: non-admin/outsider/unauthorized reject with JSON error (no JSONL headers).
	for _, tc := range []struct {
		token string
		code  int
	}{{"", http.StatusUnauthorized}, {"alice-token", http.StatusForbidden}, {"dave-token", http.StatusForbidden}} {
		rec = env.request(t, http.MethodGet, "/api/v1/projects/work/audit-events?format=jsonl", tc.token, nil)
		if rec.Code != tc.code || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
			t.Fatalf("audit auth token=%q status=%d headers=%v body=%s", tc.token, rec.Code, rec.Header(), rec.Body.String())
		}
	}
	// Invalid audit query/filter values fail deterministically.
	for _, query := range []string{
		"bogus=1", "format=xml", "scope=system", "scope=project&scope_type=repo", "scope_id=0", "limit=0", "limit=1001", "offset=-1",
	} {
		rec = env.request(t, http.MethodGet, "/api/v1/projects/work/audit-events?"+query, "owner-token", nil)
		if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
			t.Fatalf("invalid audit query %q status=%d body=%s", query, rec.Code, rec.Body.String())
		}
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/audit-events/export?format=json", "owner-token", nil)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("export json format status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestNotificationObservabilityHTTPFiltersPaginationRedactionAndRBAC(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	owner, err := env.st.CreateUserWithRole(ctx, "owner", "owner@example.test", model.RoleManager)
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	alice, err := env.st.CreateUser(ctx, "alice", "alice@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	dave, err := env.st.CreateUser(ctx, "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["owner-token"] = owner
	tokens["alice-token"] = alice
	tokens["dave-token"] = dave
	rec := env.request(t, http.MethodPost, "/api/v1/projects", "owner-token", map[string]any{"slug": "work", "name": "Work"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	var project model.Project
	_ = json.Unmarshal(rec.Body.Bytes(), &project)
	rec = env.request(t, http.MethodPut, "/api/v1/projects/work/teams/mechanical/members", "owner-token", map[string]any{"user_ids": []int64{alice.ID}})
	if rec.Code != http.StatusOK {
		t.Fatalf("assign mechanical status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/work/webhooks", "owner-token", map[string]any{
		"slug": "obs-hook", "target_type": "webhook", "secret": "endpoint-secret-value",
		"config": map[string]any{"url": "https://hooks.example.test/obs?token=url-secret-value"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create webhook status=%d body=%s", rec.Code, rec.Body.String())
	}
	var endpoint model.WebhookEndpoint
	_ = json.Unmarshal(rec.Body.Bytes(), &endpoint)
	now := time.Date(2026, 12, 27, 22, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	payload1 := `{"event_type":"issue.opened","rule":"issue-updates","secret":"payload-secret-value","url":"https://hooks.example.test/obs?token=url-secret-value","safe":"kept"}`
	payload2 := `{"event_type":"issue.closed","rule":"issue-updates","config":{"password":"nested-secret"},"safe":"second"}`
	var outbox1, outbox2, delivery1, delivery2 int64
	if err := env.db.QueryRowContext(ctx, `INSERT INTO notification_outbox
		(project_id, event_type, dedup_key, payload_json, debounce_until, status, retry_count, last_error, created_at, updated_at, dispatched_at)
		VALUES (?, 'issue.opened', 'dedup-obs-1', ?, ?, 'dispatched', 0, '', ?, ?, ?) RETURNING id`,
		project.ID, payload1, now, now, now, now).Scan(&outbox1); err != nil {
		t.Fatalf("insert outbox1: %v", err)
	}
	if err := env.db.QueryRowContext(ctx, `INSERT INTO notification_outbox
		(project_id, event_type, dedup_key, payload_json, debounce_until, status, retry_count, last_error, created_at, updated_at, dispatched_at)
		VALUES (?, 'issue.closed', 'dedup-obs-2', ?, ?, 'dispatched', 0, '', ?, ?, ?) RETURNING id`,
		project.ID, payload2, now, now, now, now).Scan(&outbox2); err != nil {
		t.Fatalf("insert outbox2: %v", err)
	}
	if err := env.db.QueryRowContext(ctx, `INSERT INTO notification_deliveries
		(project_id, outbox_id, endpoint_id, event_type, rule_name, payload_json, status, attempt_count, next_attempt_at, last_error, delivered_at, created_at, updated_at)
		VALUES (?, ?, ?, 'issue.opened', 'issue-updates', ?, 'failed', 3, ?, 'webhook_target_denied: https://hooks.example.test/obs?token=url-secret-value', ?, ?, ?) RETURNING id`,
		project.ID, outbox1, endpoint.ID, payload1, now, now, now, now).Scan(&delivery1); err != nil {
		t.Fatalf("insert delivery1: %v", err)
	}
	if err := env.db.QueryRowContext(ctx, `INSERT INTO notification_deliveries
		(project_id, outbox_id, endpoint_id, event_type, rule_name, payload_json, status, attempt_count, next_attempt_at, last_error, delivered_at, created_at, updated_at)
		VALUES (?, ?, ?, 'issue.closed', 'issue-updates', ?, 'delivered', 1, ?, '', ?, ?, ?) RETURNING id`,
		project.ID, outbox2, endpoint.ID, payload2, now, now, now, now).Scan(&delivery2); err != nil {
		t.Fatalf("insert delivery2: %v", err)
	}
	var outboxAuditID, deliveryAuditID int64
	if err := env.db.QueryRowContext(ctx, `INSERT INTO audit_events (action, scope_type, scope_id, origin, metadata_json, created_at)
		VALUES ('notification.dispatched', 'project', ?, 'api', ?, ?) RETURNING id`,
		project.ID, `{"outboxId":`+strconv.FormatInt(outbox1, 10)+`,"eventType":"issue.opened"}`, now).Scan(&outboxAuditID); err != nil {
		t.Fatalf("insert outbox audit: %v", err)
	}
	if err := env.db.QueryRowContext(ctx, `INSERT INTO audit_events (action, scope_type, scope_id, origin, metadata_json, created_at)
		VALUES ('notification.webhook_failed', 'project', ?, 'api', ?, ?) RETURNING id`,
		project.ID, `{"deliveryId":`+strconv.FormatInt(delivery1, 10)+`,"error":"[REDACTED]"}`, now).Scan(&deliveryAuditID); err != nil {
		t.Fatalf("insert delivery audit: %v", err)
	}

	// Outbox bounded pagination/order/filter and redaction.
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/notification-outbox?limit=1&offset=0", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("outbox status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, secret := range []string{"payload-secret-value", "url-secret-value", "nested-secret", "endpoint-secret-value", "hooks.example.test"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("outbox response leaked %q: %s", secret, rec.Body.String())
		}
	}
	var outboxPage model.NotificationOutboxObservationList
	if err := json.Unmarshal(rec.Body.Bytes(), &outboxPage); err != nil || outboxPage.Total != 2 || outboxPage.Limit != 1 ||
		outboxPage.Offset != 0 || len(outboxPage.Outbox) != 1 || outboxPage.Outbox[0].ID != outbox1 {
		t.Fatalf("outbox page1 = %+v err=%v", outboxPage, err)
	}
	if outboxPage.Outbox[0].Payload["secret"] != "[REDACTED]" || outboxPage.Outbox[0].Payload["url"] != "[REDACTED]" ||
		outboxPage.Outbox[0].Payload["safe"] != "kept" || outboxPage.Outbox[0].AuditEventID == nil ||
		*outboxPage.Outbox[0].AuditEventID != outboxAuditID || outboxPage.Outbox[0].AuditAction != "notification.dispatched" {
		t.Fatalf("outbox observation = %+v", outboxPage.Outbox[0])
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/notification-outbox?limit=1&offset=0&event_type=issue.closed&status=dispatched&endpoint_id="+strconv.FormatInt(endpoint.ID, 10), "owner-token", nil)
	var outboxPage2 model.NotificationOutboxObservationList
	_ = json.Unmarshal(rec.Body.Bytes(), &outboxPage2)
	if rec.Code != http.StatusOK || outboxPage2.Total != 1 || len(outboxPage2.Outbox) != 1 || outboxPage2.Outbox[0].ID != outbox2 ||
		outboxPage2.Outbox[0].Payload["config"] != "[REDACTED]" || outboxPage2.Outbox[0].Payload["safe"] != "second" {
		t.Fatalf("outbox filtered page = %+v status=%d body=%s", outboxPage2, rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/notifications/outbox", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("outbox alias status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Deliveries filters/pagination, terminal/retry/attempt metadata, audit link, redaction.
	rec = env.request(t, http.MethodGet,
		"/api/v1/projects/work/notification-deliveries?status=failed&event_type=issue.opened&endpoint=obs-hook&endpoint_id="+
			strconv.FormatInt(endpoint.ID, 10)+"&outbox_id="+strconv.FormatInt(outbox1, 10)+"&limit=10&offset=0", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("deliveries status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, secret := range []string{"payload-secret-value", "url-secret-value", "nested-secret", "endpoint-secret-value", "hooks.example.test"} {
		if strings.Contains(rec.Body.String(), secret) {
			t.Fatalf("deliveries response leaked %q: %s", secret, rec.Body.String())
		}
	}
	var deliveries model.NotificationDeliveryObservationList
	if err := json.Unmarshal(rec.Body.Bytes(), &deliveries); err != nil || deliveries.Total != 1 || len(deliveries.Deliveries) != 1 {
		t.Fatalf("deliveries = %+v err=%v", deliveries, err)
	}
	delivery := deliveries.Deliveries[0]
	if delivery.ID != delivery1 || delivery.EndpointSlug != "obs-hook" || delivery.EndpointTargetType != "webhook" ||
		delivery.Status != "failed" || !delivery.Terminal || delivery.AttemptCount != 3 || delivery.MaxAttempts != 3 ||
		delivery.FailureCode != "webhook_target_denied" || delivery.LastError != "webhook_target_denied" ||
		delivery.AuditEventID == nil || *delivery.AuditEventID != deliveryAuditID || delivery.AuditAction != "notification.webhook_failed" ||
		delivery.Payload["secret"] != "[REDACTED]" || delivery.Payload["safe"] != "kept" {
		t.Fatalf("delivery observation = %+v", delivery)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/notification-deliveries?limit=1&offset=1", "owner-token", nil)
	var deliveryPage2 model.NotificationDeliveryObservationList
	_ = json.Unmarshal(rec.Body.Bytes(), &deliveryPage2)
	if rec.Code != http.StatusOK || deliveryPage2.Total != 2 || len(deliveryPage2.Deliveries) != 1 ||
		deliveryPage2.Deliveries[0].ID != delivery2 || !deliveryPage2.Deliveries[0].Terminal ||
		deliveryPage2.Deliveries[0].Status != "delivered" {
		t.Fatalf("delivery page2 = %+v status=%d body=%s", deliveryPage2, rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/notifications/deliveries?status=delivered&endpoint_slug=obs-hook", "owner-token", nil)
	var deliveredList model.NotificationDeliveryObservationList
	_ = json.Unmarshal(rec.Body.Bytes(), &deliveredList)
	if rec.Code != http.StatusOK || deliveredList.Total != 1 || deliveredList.Deliveries[0].ID != delivery2 {
		t.Fatalf("delivered filtered list = %+v status=%d body=%s", deliveredList, rec.Code, rec.Body.String())
	}
	// RBAC/visibility and unauthenticated requests.
	for _, tc := range []struct {
		token string
		code  int
	}{{"", http.StatusUnauthorized}, {"alice-token", http.StatusForbidden}, {"dave-token", http.StatusForbidden}} {
		for _, path := range []string{"/api/v1/projects/work/notification-outbox", "/api/v1/projects/work/notification-deliveries"} {
			rec = env.request(t, http.MethodGet, path, tc.token, nil)
			if rec.Code != tc.code {
				t.Fatalf("observability %s token=%q status=%d body=%s", path, tc.token, rec.Code, rec.Body.String())
			}
		}
	}
	// Invalid filters/query/pagination/endpoint errors.
	for _, suffix := range []string{
		"?bogus=1", "?status=bogus", "?limit=0", "?limit=201", "?offset=-1", "?endpoint_id=abc", "?endpoint=Bad%20Slug", "?outbox_id=0",
	} {
		rec = env.request(t, http.MethodGet, "/api/v1/projects/work/notification-deliveries"+suffix, "owner-token", nil)
		if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
			t.Fatalf("invalid delivery query %q status=%d body=%s", suffix, rec.Code, rec.Body.String())
		}
	}
	for _, suffix := range []string{"?bogus=1", "?status=bogus", "?limit=0", "?limit=201", "?offset=-1", "?endpoint_id=x"} {
		rec = env.request(t, http.MethodGet, "/api/v1/projects/work/notification-outbox"+suffix, "owner-token", nil)
		if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
			t.Fatalf("invalid outbox query %q status=%d body=%s", suffix, rec.Code, rec.Body.String())
		}
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/notification-deliveries?endpoint=obs-hook&endpoint_slug=other-hook", "owner-token", nil)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("conflicting endpoint alias status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Audit link points to a real project audit event (owner can export it).
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/audit-events?format=jsonl&action=notification.webhook_failed", "owner-token", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), strconv.FormatInt(deliveryAuditID, 10)) {
		t.Fatalf("audit link not exportable: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
