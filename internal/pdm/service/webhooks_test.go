package service_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

type fakeWebhookTransport struct {
	mu        sync.Mutex
	requests  []service.WebhookDeliveryRequest
	failCount int
	status    int
	err       error
}

func (f *fakeWebhookTransport) Deliver(ctx context.Context, request service.WebhookDeliveryRequest) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	copied := request
	copied.Body = append([]byte(nil), request.Body...)
	copied.Headers = map[string]string{}
	for k, v := range request.Headers {
		copied.Headers[k] = v
	}
	f.requests = append(f.requests, copied)
	if f.failCount > 0 {
		f.failCount--
		status := f.status
		if status == 0 {
			status = 500
		}
		if f.err != nil {
			return status, f.err
		}
		return status, errors.New("fake webhook failure")
	}
	return 204, nil
}

func (f *fakeWebhookTransport) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func (f *fakeWebhookTransport) last() service.WebhookDeliveryRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests[len(f.requests)-1]
}

type fakeEmailTransport struct {
	mu        sync.Mutex
	attempts  []service.EmailMessage
	delivered []service.EmailMessage
	failCount int
	err       error
}

func (f *fakeEmailTransport) Send(ctx context.Context, message service.EmailMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts = append(f.attempts, message)
	if f.failCount > 0 {
		f.failCount--
		if f.err != nil {
			return f.err
		}
		return errors.New("fake email failure")
	}
	f.delivered = append(f.delivered, message)
	return nil
}

func (f *fakeEmailTransport) attemptCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.attempts)
}
func (f *fakeEmailTransport) deliveredMessages() []service.EmailMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]service.EmailMessage(nil), f.delivered...)
}

func externalEndpointFixture(t *testing.T) (fixture, model.User, model.User, model.User, model.User, model.User, model.Project, model.Repository) {
	t.Helper()
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	carol := rbacUser(t, fx, "carol")
	dave := rbacUser(t, fx, "dave")
	project := ownedProject(t, fx, owner, "notify", "private")
	repo, err := fx.service.CreateRepository(context.Background(), owner, "notify", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	assignTeamMembers(t, fx, owner, "notify", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, "notify", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	assignTeamMembers(t, fx, owner, "notify", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}})
	_ = seedRepoFiles(t, fx, repo.ID, "notify-endpoint-seed", map[string][]byte{"docs/a.txt": []byte("a\n")})
	return fx, owner, alice, bob, carol, dave, project, repo
}

func clearNotificationTables(t *testing.T, fx fixture) {
	t.Helper()
	ctx := context.Background()
	for _, table := range []string{"notification_deliveries", "notification_outbox", "notifications"} {
		if _, err := fx.db.ExecContext(ctx, "DELETE FROM "+table); err != nil {
			t.Fatalf("clear %s: %v", table, err)
		}
	}
}

func TestWebhookEndpointCRUDValidationEncryptionRBACAndRedaction(t *testing.T) {
	fx, owner, alice, _, _, dave, project, _ := externalEndpointFixture(t)
	ctx := context.Background()
	webhookURL := "https://hooks.example.test/parametron?token=url-secret-value"
	webhookSecret := "super-secret-token-123"
	created, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "primary-hook", TargetType: "webhook", Secret: webhookSecret,
		Config: map[string]any{"url": webhookURL, "timeout_seconds": 15},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateWebhookEndpoint: %v", err)
	}
	if created.Slug != "primary-hook" || created.TargetType != "webhook" || !created.Enabled || !created.HasSecret ||
		created.Config["url"] != webhookURL || created.Config["timeout_seconds"] != float64(15) {
		t.Fatalf("unexpected created endpoint: %+v", created)
	}
	responseJSON, _ := json.Marshal(created)
	if strings.Contains(string(responseJSON), webhookSecret) || strings.Contains(string(responseJSON), `"secret"`) {
		t.Fatalf("secret leaked in endpoint response: %s", responseJSON)
	}
	// Config and secret are encrypted at rest in DB columns and absent from audit.
	var configEncrypted, secretEncrypted string
	if err := fx.db.QueryRowContext(ctx, `SELECT url_or_config_encrypted, secret_encrypted FROM webhook_endpoints WHERE slug = 'primary-hook'`).
		Scan(&configEncrypted, &secretEncrypted); err != nil {
		t.Fatalf("load encrypted endpoint columns: %v", err)
	}
	if !strings.HasPrefix(configEncrypted, "v1:") || strings.Contains(configEncrypted, webhookURL) ||
		!strings.HasPrefix(secretEncrypted, "v1:") || strings.Contains(secretEncrypted, webhookSecret) {
		t.Fatalf("endpoint values not encrypted at rest: config=%q secret=%q", configEncrypted, secretEncrypted)
	}
	var auditJSON string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'webhook_endpoint.created' AND scope_id = ? ORDER BY id DESC LIMIT 1`, project.ID).Scan(&auditJSON); err != nil {
		t.Fatalf("load endpoint audit: %v", err)
	}
	if strings.Contains(auditJSON, webhookSecret) || strings.Contains(auditJSON, "url-secret-value") || strings.Contains(auditJSON, "hooks.example") {
		t.Fatalf("endpoint secret/url leaked in audit: %s", auditJSON)
	}

	// Email endpoint creation + validation failures.
	emailEndpoint, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "mailer", TargetType: "email", Secret: "smtp-secret",
		Config: map[string]any{"host": "smtp.example.test", "port": 2525, "from": "pdm@example.test", "username": "pdm", "use_tls": true},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateWebhookEndpoint email: %v", err)
	}
	if emailEndpoint.TargetType != "email" || !emailEndpoint.HasSecret || emailEndpoint.Config["host"] != "smtp.example.test" || emailEndpoint.Config["port"] != float64(2525) {
		t.Fatalf("unexpected email endpoint: %+v", emailEndpoint)
	}
	for _, tc := range []struct {
		input service.CreateWebhookEndpointInput
		code  string
	}{
		{service.CreateWebhookEndpointInput{Slug: "primary-hook", TargetType: "webhook", Config: map[string]any{"url": "https://x.test"}}, "webhook_endpoint_exists"},
		{service.CreateWebhookEndpointInput{Slug: "bad", TargetType: "webhook", Config: map[string]any{"url": "ftp://x"}}, "invalid_webhook_endpoint"},
		{service.CreateWebhookEndpointInput{Slug: "bad", TargetType: "webhook", Config: map[string]any{"url": "https://x.test", "extra": 1}}, "invalid_webhook_endpoint"},
		{service.CreateWebhookEndpointInput{Slug: "bad", TargetType: "email", Config: map[string]any{"host": "smtp.test"}}, "invalid_webhook_endpoint"},
		{service.CreateWebhookEndpointInput{Slug: "bad", TargetType: "email", Config: map[string]any{"host": "smtp.test", "from": "x@y", "port": 70000}}, "invalid_webhook_endpoint"},
		{service.CreateWebhookEndpointInput{Slug: "Bad Slug", TargetType: "webhook", Config: map[string]any{"url": "https://x.test"}}, "invalid_webhook_endpoint"},
		{service.CreateWebhookEndpointInput{Slug: "bad", TargetType: "sms", Config: map[string]any{"url": "https://x.test"}}, "invalid_webhook_endpoint"},
	} {
		if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", tc.input, apiMeta()); model.Code(err) != tc.code {
			t.Fatalf("create endpoint %+v code = %q, want %q (err=%v)", tc.input, model.Code(err), tc.code, err)
		}
	}

	// RBAC: notifications:manage required; outsider forbidden.
	if _, err := fx.service.CreateWebhookEndpoint(ctx, alice, "notify", service.CreateWebhookEndpointInput{
		Slug: "alice-hook", TargetType: "webhook", Config: map[string]any{"url": "https://x.test"},
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice create endpoint code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ListWebhookEndpoints(ctx, alice, "notify", 0, 0); model.Code(err) != "forbidden" {
		t.Fatalf("alice list endpoints code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateWebhookEndpoint(ctx, dave, "notify", "primary-hook", service.UpdateWebhookEndpointInput{Enabled: boolPtr(false)}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("dave update endpoint code = %q", model.Code(err))
	}
	if _, err := fx.service.DeleteWebhookEndpoint(ctx, dave, "notify", "primary-hook", apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("dave delete endpoint code = %q", model.Code(err))
	}

	// List bounded/paginated, get, merge-patch config, secret rotation and clear, disable, delete.
	list, err := fx.service.ListWebhookEndpoints(ctx, owner, "notify", 1, 0)
	if err != nil || list.Total != 2 || len(list.Endpoints) != 1 || list.Endpoints[0].Slug != "primary-hook" || list.Limit != 1 {
		t.Fatalf("endpoint list = %+v err=%v", list, err)
	}
	got, err := fx.service.GetWebhookEndpoint(ctx, owner, "notify", "mailer")
	if err != nil || got.Slug != "mailer" || !got.HasSecret {
		t.Fatalf("get endpoint = %+v err=%v", got, err)
	}
	if _, err := fx.service.GetWebhookEndpoint(ctx, owner, "notify", "missing"); model.Code(err) != "webhook_endpoint_not_found" {
		t.Fatalf("missing endpoint code = %q", model.Code(err))
	}
	patched, err := fx.service.UpdateWebhookEndpoint(ctx, owner, "notify", "primary-hook", service.UpdateWebhookEndpointInput{
		Config: map[string]any{"timeout_seconds": 30},
	}, apiMeta())
	if err != nil || patched.Config["url"] != webhookURL || patched.Config["timeout_seconds"] != float64(30) || !patched.Enabled {
		t.Fatalf("patched endpoint config merge = %+v err=%v", patched, err)
	}
	// A second patch that changes config must not expose prior secret or plaintext in audit.
	rotated, err := fx.service.UpdateWebhookEndpoint(ctx, owner, "notify", "primary-hook", service.UpdateWebhookEndpointInput{
		Secret: strPtr("new-secret-value"), Enabled: boolPtr(false),
	}, apiMeta())
	if err != nil || rotated.Enabled || !rotated.HasSecret {
		t.Fatalf("rotated endpoint = %+v err=%v", rotated, err)
	}
	rotatedJSON, _ := json.Marshal(rotated)
	if strings.Contains(string(rotatedJSON), "new-secret-value") {
		t.Fatalf("rotated secret leaked in response: %s", rotatedJSON)
	}
	var updateAudit string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'webhook_endpoint.updated' AND scope_id = ? ORDER BY id DESC LIMIT 1`, project.ID).Scan(&updateAudit); err != nil {
		t.Fatalf("load update audit: %v", err)
	}
	if strings.Contains(updateAudit, "new-secret-value") || strings.Contains(updateAudit, webhookURL) {
		t.Fatalf("update audit leaked secret/url: %s", updateAudit)
	}
	cleared, err := fx.service.UpdateWebhookEndpoint(ctx, owner, "notify", "primary-hook", service.UpdateWebhookEndpointInput{Secret: strPtr("")}, apiMeta())
	if err != nil || cleared.HasSecret {
		t.Fatalf("clear endpoint secret = %+v err=%v", cleared, err)
	}
	if _, err := fx.service.UpdateWebhookEndpoint(ctx, owner, "notify", "primary-hook", service.UpdateWebhookEndpointInput{}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("empty patch code = %q", model.Code(err))
	}
	if _, err := fx.service.DeleteWebhookEndpoint(ctx, owner, "notify", "primary-hook", apiMeta()); err != nil {
		t.Fatalf("DeleteWebhookEndpoint: %v", err)
	}
	if _, err := fx.service.GetWebhookEndpoint(ctx, owner, "notify", "primary-hook"); model.Code(err) != "webhook_endpoint_not_found" {
		t.Fatalf("deleted endpoint code = %q", model.Code(err))
	}
	if _, err := fx.service.DeleteWebhookEndpoint(ctx, owner, "notify", "primary-hook", apiMeta()); model.Code(err) != "webhook_endpoint_not_found" {
		t.Fatalf("double delete endpoint code = %q", model.Code(err))
	}
}

func boolPtr(value bool) *bool    { return &value }
func strPtr(value string) *string { return &value }

func TestWebhookEmailDeliveryCoalescingVisibilityAndAudit(t *testing.T) {
	fx, owner, alice, _, carol, _, project, repo := externalEndpointFixture(t)
	ctx := context.Background()
	_, _ = alice, carol
	webhookSecret := "webhook-delivery-secret"
	webhookURL := "https://hooks.example.test/notify"
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "hook", TargetType: "webhook", Secret: webhookSecret,
		Config: map[string]any{"url": webhookURL},
	}, apiMeta()); err != nil {
		t.Fatalf("create webhook endpoint: %v", err)
	}
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "email", TargetType: "email", Secret: "email-delivery-secret",
		Config: map[string]any{"host": "smtp.example.test", "port": 2525, "from": "pdm@example.test", "username": "pdm"},
	}, apiMeta()); err != nil {
		t.Fatalf("create email endpoint: %v", err)
	}
	webhook := &fakeWebhookTransport{}
	email := &fakeEmailTransport{}
	fx.service.SetNotificationWebhookTransport(webhook)
	fx.service.SetNotificationEmailTransport(email)
	clearNotificationTables(t, fx)

	t0 := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "1", WorkItemNumber: 1,
		Summary: "opened issue #1: Demo", Diff: map[string]any{"state": "open", "title": "Demo"},
	}, t0); err != nil {
		t.Fatalf("enqueue issue.opened: %v", err)
	}
	result, err := fx.service.DispatchNotifications(ctx, t0.Add(44*time.Second), 100)
	if err != nil || result.Due != 0 || webhook.count() != 0 || email.attemptCount() != 0 {
		t.Fatalf("pre-debounce dispatch = %+v err=%v webhook=%d email=%d", result, err, webhook.count(), email.attemptCount())
	}
	result, err = fx.service.DispatchNotifications(ctx, t0.Add(50*time.Second), 100)
	if err != nil || result.Due != 1 || result.Dispatched != 1 || result.Notifications != 2 {
		t.Fatalf("debounced dispatch = %+v err=%v", result, err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if webhook.count() != 1 || email.attemptCount() != 2 || len(email.deliveredMessages()) != 2 {
		t.Fatalf("transport calls webhook=%d emailAttempts=%d emailDelivered=%d", webhook.count(), email.attemptCount(), len(email.deliveredMessages()))
	}
	request := webhook.last()
	if request.URL != webhookURL || request.Headers["Content-Type"] != "application/json" || request.Headers["User-Agent"] != "parametron-pdm" ||
		request.Headers["X-Parametron-Event"] != "issue.opened" || request.Headers["X-Parametron-Delivery"] == "" {
		t.Fatalf("unexpected webhook request headers/url: %+v", request)
	}
	sentTimestamp, parseErr := strconv.ParseInt(request.Headers["X-Parametron-Timestamp"], 10, 64)
	if parseErr != nil || time.Since(time.Unix(sentTimestamp, 0).UTC()) > time.Minute || time.Until(time.Unix(sentTimestamp, 0).UTC()) > time.Minute {
		t.Fatalf("webhook timestamp is not fresh: %q err=%v", request.Headers["X-Parametron-Timestamp"], parseErr)
	}
	mac := hmac.New(sha256.New, []byte(webhookSecret))
	_, _ = mac.Write([]byte(request.Headers["X-Parametron-Timestamp"] + "." + string(request.Body)))
	expectedSignature := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	if request.Headers["X-Parametron-Signature"] != expectedSignature {
		t.Fatalf("webhook signature = %q, want %q", request.Headers["X-Parametron-Signature"], expectedSignature)
	}
	var webhookPayload map[string]any
	if err := json.Unmarshal(request.Body, &webhookPayload); err != nil {
		t.Fatalf("decode webhook body: %v", err)
	}
	if webhookPayload["event_type"] != "issue.opened" || webhookPayload["rule"] != "issue-updates" ||
		webhookPayload["repo_slug"] != "part-x" || webhookPayload["project_slug"] != "notify" ||
		webhookPayload["target_type"] != "work_item" || webhookPayload["target_id"] != "1" ||
		!strings.Contains(webhookPayload["summary"].(string), "issue.opened on part-x#1") ||
		webhookPayload["coalesced_count"] != float64(1) {
		t.Fatalf("unexpected webhook payload: %+v", webhookPayload)
	}
	recipients, _ := webhookPayload["recipients"].([]any)
	if len(recipients) != 2 || recipients[0] != "alice" || recipients[1] != "carol" {
		t.Fatalf("webhook payload recipients = %+v", webhookPayload["recipients"])
	}
	if strings.Contains(string(request.Body), webhookSecret) || strings.Contains(string(request.Body), "email-delivery-secret") {
		t.Fatalf("secret leaked into webhook payload: %s", string(request.Body))
	}
	deliveredEmails := email.deliveredMessages()
	if deliveredEmails[0].To != "alice@example.test" || deliveredEmails[1].To != "carol@example.test" ||
		deliveredEmails[0].Password != "email-delivery-secret" || deliveredEmails[0].Host != "smtp.example.test" ||
		deliveredEmails[0].Port != 2525 || deliveredEmails[0].From != "pdm@example.test" ||
		!strings.Contains(deliveredEmails[0].Subject, "issue.opened") || !strings.Contains(deliveredEmails[0].Body, "issue.opened on part-x#1") {
		t.Fatalf("unexpected delivered emails: %+v", deliveredEmails)
	}
	var deliveredCount, deliveredAuditCount int
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_deliveries WHERE project_id = ? AND status = 'delivered' AND attempt_count = 1`, project.ID).Scan(&deliveredCount)
	if deliveredCount != 3 {
		t.Fatalf("delivered delivery rows = %d, want 3", deliveredCount)
	}
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action IN ('notification.webhook_delivered','notification.email_delivered') AND scope_id = ?`, project.ID).Scan(&deliveredAuditCount)
	if deliveredAuditCount != 3 {
		t.Fatalf("delivery delivered audit count = %d, want 3", deliveredAuditCount)
	}
	var deliveryAudit string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'notification.webhook_delivered' AND scope_id = ? LIMIT 1`, project.ID).Scan(&deliveryAudit); err != nil {
		t.Fatalf("load delivery audit: %v", err)
	}
	if strings.Contains(deliveryAudit, webhookSecret) || strings.Contains(deliveryAudit, webhookURL) || strings.Contains(deliveryAudit, "hooks.example") {
		t.Fatalf("delivery audit leaked secret/url: %s", deliveryAudit)
	}

	// Repeated field-change event coalesces into one diff-only external summary.
	t1 := t0.Add(2 * time.Minute)
	_ = fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.field_changed",
		TargetType: "work_item", TargetID: "2", WorkItemNumber: 2,
		Summary: "issue #2 fields changed: priority", Diff: map[string]any{"fields": map[string]any{"priority": "high"}},
	}, t1)
	_ = fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.field_changed",
		TargetType: "work_item", TargetID: "2", WorkItemNumber: 2,
		Summary: "issue #2 fields changed: priority", Diff: map[string]any{"fields": map[string]any{"priority": "urgent"}},
	}, t1.Add(5*time.Second))
	result, err = fx.service.DispatchNotifications(ctx, t1.Add(50*time.Second), 100)
	if err != nil || result.Due != 1 || result.Notifications != 2 {
		t.Fatalf("coalesced dispatch = %+v err=%v", result, err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	coalescedRequest := webhook.last()
	var coalescedPayload map[string]any
	_ = json.Unmarshal(coalescedRequest.Body, &coalescedPayload)
	if coalescedPayload["event_type"] != "issue.field_changed" || coalescedPayload["coalesced_count"] != float64(2) ||
		!strings.Contains(coalescedPayload["summary"].(string), "2 updates") {
		t.Fatalf("coalesced webhook payload = %+v", coalescedPayload)
	}
	coalescedDiff, _ := coalescedPayload["diff"].(map[string]any)
	if coalescedDiff["update_count"] != float64(2) {
		t.Fatalf("coalesced diff update_count = %+v", coalescedDiff)
	}

	// Visibility filtering: custom product-team-only rule; hidden in-revision repo yields no recipients/deliveries.
	customRules := []byte(`apiVersion: parametron.pdm/v1
kind: NotificationRules
debounce_seconds: 0
rules:
  - name: hidden-team-rule
    events:
      - issue.opened
    recipients:
      - team: product-team
`)
	_ = updateConfigFile(t, fx, owner, project.ConfigRepoID, "notifications/rules.yaml", customRules, "external-rules-visibility")
	clearNotificationTables(t, fx)
	if err := fx.store.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
		RepoID: repo.ID, FieldKey: "status", ValueJSON: `"in-revision"`, UpdatedBy: owner.ID,
		Origin: "api", IPAddress: "127.0.0.1", Now: t1,
	}); err != nil {
		t.Fatalf("set in-revision: %v", err)
	}
	webhookCallsBefore, emailCallsBefore := webhook.count(), email.attemptCount()
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "3", WorkItemNumber: 3, Summary: "hidden issue", Diff: map[string]any{"state": "open"},
	}, t1.Add(3*time.Minute)); err != nil {
		t.Fatalf("enqueue hidden event: %v", err)
	}
	result, err = fx.service.DispatchNotifications(ctx, t1.Add(3*time.Minute+time.Second), 100)
	if err != nil {
		t.Fatalf("hidden visibility dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if result.Notifications != 0 || webhook.count() != webhookCallsBefore || email.attemptCount() != emailCallsBefore {
		t.Fatalf("hidden visibility dispatch = %+v err=%v webhook=%d email=%d", result, err, webhook.count(), email.attemptCount())
	}
	if err := fx.store.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
		RepoID: repo.ID, FieldKey: "status", ValueJSON: `"in-progress"`, UpdatedBy: owner.ID,
		Origin: "api", IPAddress: "127.0.0.1", Now: t1,
	}); err != nil {
		t.Fatalf("set in-progress: %v", err)
	}
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "4", WorkItemNumber: 4, Summary: "visible issue", Diff: map[string]any{"state": "open"},
	}, t1.Add(4*time.Minute)); err != nil {
		t.Fatalf("enqueue visible event: %v", err)
	}
	result, err = fx.service.DispatchNotifications(ctx, t1.Add(4*time.Minute+time.Second), 100)
	if err != nil || result.Notifications != 1 {
		t.Fatalf("visible product-team dispatch = %+v err=%v", result, err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	visibleRequest := webhook.last()
	var visiblePayload map[string]any
	_ = json.Unmarshal(visibleRequest.Body, &visiblePayload)
	visibleRecipients, _ := visiblePayload["recipients"].([]any)
	if len(visibleRecipients) != 1 || visibleRecipients[0] != "bob" {
		t.Fatalf("visible recipients = %+v", visiblePayload["recipients"])
	}
	visibleEmails := email.deliveredMessages()
	if visibleEmails[len(visibleEmails)-1].To != "bob@example.test" {
		t.Fatalf("visible email recipient = %q", visibleEmails[len(visibleEmails)-1].To)
	}
}

func TestExternalNotificationRetriesTerminalFailureAndDisabledEndpoint(t *testing.T) {
	fx, owner, _, _, _, _, project, repo := externalEndpointFixture(t)
	ctx := context.Background()
	webhookSecret := "retry-secret-token"
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "retry-hook", TargetType: "webhook", Secret: webhookSecret,
		Config: map[string]any{"url": "https://hooks.example.test/retry"},
	}, apiMeta()); err != nil {
		t.Fatalf("create retry webhook: %v", err)
	}
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "retry-mail", TargetType: "email", Secret: "retry-mail-secret",
		Config: map[string]any{"host": "smtp.example.test", "from": "pdm@example.test"},
	}, apiMeta()); err != nil {
		t.Fatalf("create retry email: %v", err)
	}
	webhook := &fakeWebhookTransport{failCount: 10, status: 503, err: errors.New("upstream failed with " + webhookSecret)}
	email := &fakeEmailTransport{failCount: 2, err: errors.New("smtp failed with retry-mail-secret")}
	fx.service.SetNotificationWebhookTransport(webhook)
	fx.service.SetNotificationEmailTransport(email)
	clearNotificationTables(t, fx)
	t0 := time.Date(2026, 12, 27, 13, 0, 0, 0, time.UTC)
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "1", WorkItemNumber: 1, Summary: "retry issue", Diff: map[string]any{"state": "open"},
	}, t0); err != nil {
		t.Fatalf("enqueue retry event: %v", err)
	}
	firstTime := time.Now().UTC()
	result, err := fx.service.DispatchNotifications(ctx, firstTime, 100)
	if err != nil || result.Due != 1 || result.Dispatched != 1 || result.Notifications != 2 {
		t.Fatalf("first retry dispatch = %+v err=%v", result, err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if webhook.count() != 1 || email.attemptCount() != 2 {
		t.Fatalf("first attempts webhook=%d email=%d", webhook.count(), email.attemptCount())
	}
	var lastError string
	var attempt int
	var nextAttempt string
	var status string
	if err := fx.db.QueryRowContext(ctx, `SELECT status, attempt_count, next_attempt_at, last_error FROM notification_deliveries WHERE endpoint_id IN (SELECT id FROM webhook_endpoints WHERE slug = 'retry-hook')`).
		Scan(&status, &attempt, &nextAttempt, &lastError); err != nil {
		t.Fatalf("load retry webhook delivery: %v", err)
	}
	if status != "pending" || attempt != 1 || strings.Contains(lastError, webhookSecret) || !strings.Contains(lastError, "[REDACTED]") {
		t.Fatalf("webhook retry delivery status=%s attempt=%d last_error=%q next=%s", status, attempt, lastError, nextAttempt)
	}
	var failureAudit string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'notification.webhook_failed' AND scope_id = ? ORDER BY id DESC LIMIT 1`, project.ID).Scan(&failureAudit); err != nil {
		t.Fatalf("load webhook failure audit: %v", err)
	}
	if strings.Contains(failureAudit, webhookSecret) || strings.Contains(failureAudit, "hooks.example") || !strings.Contains(failureAudit, `"terminal":false`) {
		t.Fatalf("unexpected webhook failure audit: %s", failureAudit)
	}
	// Before retry delay no attempt is made.
	webhookNextAfterFirst := notificationDeliveryNextAttempt(t, fx, "retry-hook")
	mailNextAfterFirst := notificationDeliveryNextAttempt(t, fx, "retry-mail")
	prematureTime := webhookNextAfterFirst
	if mailNextAfterFirst.Before(prematureTime) {
		prematureTime = mailNextAfterFirst
	}
	prematureTime = prematureTime.Add(-time.Second)
	if prematureTime.Before(firstTime) {
		prematureTime = firstTime
	}
	result, err = fx.service.DispatchNotifications(ctx, prematureTime, 100)
	if err != nil {
		t.Fatalf("premature retry dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if webhook.count() != 1 {
		t.Fatalf("premature retry dispatch = %+v err=%v calls=%d", result, err, webhook.count())
	}
	// Attempt 2 at +31s: webhook still fails; email succeeds on its second attempt.
	secondTime := webhookNextAfterFirst
	if mailNextAfterFirst.After(secondTime) {
		secondTime = mailNextAfterFirst
	}
	result, err = fx.service.DispatchNotifications(ctx, secondTime, 100)
	if err != nil {
		t.Fatalf("second retry dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if webhook.count() != 2 || email.attemptCount() != 4 || len(email.deliveredMessages()) != 2 {
		t.Fatalf("second attempts webhook=%d email=%d delivered=%d", webhook.count(), email.attemptCount(), len(email.deliveredMessages()))
	}
	// Attempt 3 at +91s (30 + 60 backoff) reaches terminal failure for webhook.
	thirdTime := notificationDeliveryNextAttempt(t, fx, "retry-hook")
	result, err = fx.service.DispatchNotifications(ctx, thirdTime, 100)
	if err != nil {
		t.Fatalf("third retry dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if webhook.count() != 3 {
		t.Fatalf("terminal webhook attempts = %d, want 3", webhook.count())
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT status, attempt_count FROM notification_deliveries WHERE endpoint_id IN (SELECT id FROM webhook_endpoints WHERE slug = 'retry-hook')`).
		Scan(&status, &attempt); err != nil || status != "failed" || attempt != 3 {
		t.Fatalf("terminal webhook delivery status=%s attempt=%d err=%v", status, attempt, err)
	}
	var terminalAudit string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'notification.webhook_failed' AND scope_id = ? ORDER BY id DESC LIMIT 1`, project.ID).Scan(&terminalAudit); err != nil {
		t.Fatalf("load terminal audit: %v", err)
	}
	if !strings.Contains(terminalAudit, `"terminal":true`) || !strings.Contains(terminalAudit, `"attemptCount":3`) || strings.Contains(terminalAudit, webhookSecret) {
		t.Fatalf("unexpected terminal webhook audit: %s", terminalAudit)
	}
	var emailDeliveryStatus string
	_ = fx.db.QueryRowContext(ctx, `SELECT status FROM notification_deliveries WHERE endpoint_id IN (SELECT id FROM webhook_endpoints WHERE slug = 'retry-mail') LIMIT 1`).Scan(&emailDeliveryStatus)
	if emailDeliveryStatus != "delivered" {
		t.Fatalf("email retry delivery status = %q, want delivered", emailDeliveryStatus)
	}
	// Later dispatch does not retry terminal deliveries.
	result, err = fx.service.DispatchNotifications(ctx, thirdTime.Add(time.Hour), 100)
	if err != nil {
		t.Fatalf("post-terminal dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if webhook.count() != 3 {
		t.Fatalf("post-terminal dispatch = %+v err=%v calls=%d", result, err, webhook.count())
	}

	// Disabled endpoints receive no queued deliveries.
	if _, err := fx.service.UpdateWebhookEndpoint(ctx, owner, "notify", "retry-hook", service.UpdateWebhookEndpointInput{Enabled: boolPtr(false)}, apiMeta()); err != nil {
		t.Fatalf("disable webhook: %v", err)
	}
	if _, err := fx.service.UpdateWebhookEndpoint(ctx, owner, "notify", "retry-mail", service.UpdateWebhookEndpointInput{Enabled: boolPtr(false)}, apiMeta()); err != nil {
		t.Fatalf("disable email: %v", err)
	}
	webhookCalls, emailCalls := webhook.count(), email.attemptCount()
	t1 := thirdTime.Add(2 * time.Hour)
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "2", WorkItemNumber: 2, Summary: "disabled endpoint issue", Diff: map[string]any{"state": "open"},
	}, t1); err != nil {
		t.Fatalf("enqueue disabled event: %v", err)
	}
	result, err = fx.service.DispatchNotifications(ctx, t1.Add(50*time.Second), 100)
	if err != nil {
		t.Fatalf("disabled endpoint dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if result.Notifications != 2 || webhook.count() != webhookCalls || email.attemptCount() != emailCalls {
		t.Fatalf("disabled endpoint dispatch = %+v err=%v", result, err)
	}
}

func notificationDeliveryNextAttempt(t *testing.T, fx fixture, slug string) time.Time {
	t.Helper()
	var value string
	if err := fx.db.QueryRowContext(context.Background(),
		`SELECT nd.next_attempt_at FROM notification_deliveries nd
		 JOIN webhook_endpoints we ON we.id = nd.endpoint_id
		 WHERE we.slug = ? ORDER BY nd.attempt_count DESC, nd.id DESC LIMIT 1`, slug,
	).Scan(&value); err != nil {
		t.Fatalf("load next attempt for %s: %v", slug, err)
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		t.Fatalf("parse next attempt %q: %v", value, err)
	}
	return parsed
}

func TestProjectWebhookQueuedMessagesUseFreshTimeAndNextTryAfterAnswer(t *testing.T) {
	fx, owner, _, _, _, _, project, repo := externalEndpointFixture(t)
	ctx := context.Background()
	url := "https://hooks.example.test/project-fresh-time"
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "fresh-hook", TargetType: "webhook", Config: map[string]any{"url": url},
	}, apiMeta()); err != nil {
		t.Fatal(err)
	}
	clearNotificationTables(t, fx)
	t0 := time.Now().UTC()
	for i := 0; i < 2; i++ {
		if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
			ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
			TargetType: "work_item", TargetID: strconv.Itoa(i + 1), WorkItemNumber: i + 1,
			Summary: fmt.Sprintf("fresh issue #%d", i+1), Diff: map[string]any{"state": "open"},
		}, t0); err != nil {
			t.Fatalf("enqueue %d: %v", i, err)
		}
	}
	release := make(chan struct{})
	var releaseUnix int64
	transport := newRoutingWebhookTransport()
	started := 0
	transport.handlers[url] = func(callCtx context.Context, request service.WebhookDeliveryRequest) (int, error) {
		transport.mu.Lock()
		started++
		call := started
		transport.mu.Unlock()
		if call == 1 {
			select {
			case <-callCtx.Done():
				return 0, callCtx.Err()
			case <-release:
			}
		}
		return 0, errors.New("temporary project webhook failure")
	}
	fx.service.SetNotificationWebhookTransport(transport)
	firstDispatch := t0.Add(50 * time.Second)
	if _, err := fx.service.DispatchNotifications(ctx, firstDispatch, 100); err != nil {
		t.Fatal(err)
	}
	waitForCondition(t, 4*time.Second, "first project webhook send blocked", func() bool {
		return transport.count(url) == 1
	})
	firstTimestamp, _ := strconv.ParseInt(transport.payloads(url)[0].Headers["X-Parametron-Timestamp"], 10, 64)
	time.Sleep(1200 * time.Millisecond)
	releaseUnix = time.Now().UTC().Unix()
	close(release)
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if transport.count(url) != 2 {
		t.Fatalf("project webhook calls=%d want 2", transport.count(url))
	}
	secondTimestamp, _ := strconv.ParseInt(transport.payloads(url)[1].Headers["X-Parametron-Timestamp"], 10, 64)
	if secondTimestamp <= firstTimestamp || secondTimestamp < releaseUnix-1 {
		t.Fatalf("second project webhook timestamp=%d first=%d release=%d, want fresh time", secondTimestamp, firstTimestamp, releaseUnix)
	}
	rows, err := fx.db.QueryContext(ctx,
		`SELECT updated_at, next_attempt_at FROM notification_deliveries WHERE endpoint_id IN (SELECT id FROM webhook_endpoints WHERE slug = 'fresh-hook') ORDER BY id ASC`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		count++
		var updatedAt, nextAttemptAt string
		if err := rows.Scan(&updatedAt, &nextAttemptAt); err != nil {
			t.Fatal(err)
		}
		updated, err1 := time.Parse(time.RFC3339Nano, updatedAt)
		next, err2 := time.Parse(time.RFC3339Nano, nextAttemptAt)
		if err1 != nil || err2 != nil {
			t.Fatalf("parse updated=%q next=%q", updatedAt, nextAttemptAt)
		}
		if next.Sub(updated) < 29*time.Second {
			t.Fatalf("project webhook next_attempt_at %v is not 30s after failed completion %v", next, updated)
		}
		if updated.Unix() < releaseUnix-1 {
			t.Fatalf("project webhook updated_at %v predates answer release %d", updated, releaseUnix)
		}
	}
	if count != 2 {
		t.Fatalf("project webhook delivery rows=%d want 2", count)
	}
}
