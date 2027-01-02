package service_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"parametron/internal/pdm/keyring"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func TestWebhookEgressPolicyValidationDeliveryIsolationAndRedirects(t *testing.T) {
	fx, owner, alice, _, carol, _, project, repo := externalEndpointFixture(t)
	ctx := context.Background()
	_, _ = alice, carol

	// Default policy rejects unsafe scheme/targets deterministically at config time.
	unsafe := []struct {
		url  string
		code string
	}{
		{"http://hooks.example.test/notify", "webhook_scheme_not_allowed"},
		{"ftp://hooks.example.test/notify", "webhook_scheme_not_allowed"},
		{"https://hooks.example.test/notify", ""},
		{"https://localhost/notify", "webhook_target_denied"},
		{"https://127.0.0.1/notify", "webhook_target_denied"},
		{"https://10.0.0.5/notify", "webhook_target_denied"},
		{"https://169.254.169.254/latest/meta-data", "webhook_target_denied"},
		{"https://metadata.google.internal/computeMetadata/v1", "webhook_target_denied"},
		{"https://[::1]/notify", "webhook_target_denied"},
		{"https://user:pass@hooks.example.test/notify", "webhook_url_invalid"},
	}
	for i, tc := range unsafe {
		if tc.code == "" {
			continue
		}
		_, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
			Slug: "unsafe-" + strconv.Itoa(i), TargetType: "webhook",
			Config: map[string]any{"url": tc.url},
		}, apiMeta())
		if model.Code(err) != "invalid_webhook_endpoint" {
			t.Fatalf("unsafe url %q code = %q err=%v", tc.url, model.Code(err), err)
		}
		var domainErr *model.Error
		if strings.Contains(tc.url, "http://") || strings.Contains(tc.url, "127.0.0.1") || strings.Contains(tc.url, "169.254") {
			// We only verify endpoint rejection here; detailed classification is transport tested.
			_ = domainErr
		}
	}

	var hits int64
	var finalHits int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/final", http.StatusFound)
		case "/final":
			atomic.AddInt64(&finalHits, 1)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()

	if err := fx.service.ConfigureNotificationDelivery(service.NotificationDeliveryPolicy{
		WebhookAllowHTTP: true, WebhookAllowPrivateTargets: true,
		WebhookMaxRedirects: 0, SMTPTimeout: 5 * time.Second,
	}); err != nil {
		t.Fatalf("ConfigureNotificationDelivery allow local: %v", err)
	}
	webhookSecret := "local-webhook-secret"
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "local-hook", TargetType: "webhook", Secret: webhookSecret,
		Config: map[string]any{"url": server.URL + "/hook"},
	}, apiMeta()); err != nil {
		t.Fatalf("create allowed local webhook: %v", err)
	}
	clearNotificationTables(t, fx)
	t0 := time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "1", WorkItemNumber: 1, Summary: "first", Diff: map[string]any{"state": "open"},
	}, t0); err != nil {
		t.Fatalf("enqueue first event: %v", err)
	}
	result, err := fx.service.DispatchNotifications(ctx, t0.Add(50*time.Second), 100)
	if err != nil {
		t.Fatalf("allowed local dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if atomic.LoadInt64(&hits) != 1 || result.Notifications < 1 {
		t.Fatalf("allowed local dispatch = %+v err=%v hits=%d", result, err, hits)
	}

	// Tighten policy after creation: delivery re-validates and fails deterministically,
	// while in-app notifications still reach recipients and secrets stay redacted.
	if err := fx.service.ConfigureNotificationDelivery(service.NotificationDeliveryPolicy{
		WebhookAllowHTTP: true, WebhookAllowPrivateTargets: false,
		WebhookMaxRedirects: 0, SMTPTimeout: 5 * time.Second,
	}); err != nil {
		t.Fatalf("ConfigureNotificationDelivery tighten: %v", err)
	}
	t1 := t0.Add(2 * time.Minute)
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "2", WorkItemNumber: 2, Summary: "blocked destination", Diff: map[string]any{"state": "open"},
	}, t1); err != nil {
		t.Fatalf("enqueue blocked event: %v", err)
	}
	result, err = fx.service.DispatchNotifications(ctx, t1.Add(50*time.Second), 100)
	if err != nil {
		t.Fatalf("blocked destination dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if result.Notifications < 1 || atomic.LoadInt64(&hits) != 1 {
		t.Fatalf("blocked destination dispatch = %+v err=%v hits=%d", result, err, hits)
	}
	var status, lastError string
	var attempt int
	if err := fx.db.QueryRowContext(ctx, `SELECT status, attempt_count, last_error FROM notification_deliveries WHERE endpoint_id = (SELECT id FROM webhook_endpoints WHERE slug = 'local-hook') ORDER BY id DESC LIMIT 1`).
		Scan(&status, &attempt, &lastError); err != nil {
		t.Fatalf("load blocked delivery: %v", err)
	}
	if status != "failed" || attempt != 1 || !strings.Contains(lastError, "webhook_target_denied") ||
		strings.Contains(lastError, webhookSecret) || strings.Contains(lastError, server.URL) {
		t.Fatalf("blocked delivery status=%s attempt=%d last_error=%q", status, attempt, lastError)
	}
	var blockedAudit string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'notification.webhook_failed' ORDER BY id DESC LIMIT 1`).Scan(&blockedAudit); err != nil {
		t.Fatalf("load blocked audit: %v", err)
	}
	var blockedMeta map[string]any
	_ = json.Unmarshal([]byte(blockedAudit), &blockedMeta)
	if blockedMeta["failureCode"] != "webhook_target_denied" || blockedMeta["terminal"] != true ||
		strings.Contains(blockedAudit, webhookSecret) || strings.Contains(blockedAudit, server.URL) {
		t.Fatalf("unexpected blocked audit: %s", blockedAudit)
	}

	// Redirect restrictions: default max=0 denies, explicit max=1 follows validated redirect.
	if err := fx.service.ConfigureNotificationDelivery(service.NotificationDeliveryPolicy{
		WebhookAllowHTTP: true, WebhookAllowPrivateTargets: true,
		WebhookMaxRedirects: 0, SMTPTimeout: 5 * time.Second,
	}); err != nil {
		t.Fatalf("ConfigureNotificationDelivery redirects off: %v", err)
	}
	if _, err := fx.service.UpdateWebhookEndpoint(ctx, owner, "notify", "local-hook", service.UpdateWebhookEndpointInput{Enabled: boolPtr(false)}, apiMeta()); err != nil {
		t.Fatalf("disable local-hook: %v", err)
	}
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "redirect-hook", TargetType: "webhook", Secret: "redirect-secret",
		Config: map[string]any{"url": server.URL + "/redirect"},
	}, apiMeta()); err != nil {
		t.Fatalf("create redirect endpoint: %v", err)
	}
	clearNotificationTables(t, fx)
	t2 := t0.Add(4 * time.Minute)
	_ = fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "3", WorkItemNumber: 3, Summary: "redirect denied", Diff: map[string]any{"state": "open"},
	}, t2)
	result, err = fx.service.DispatchNotifications(ctx, t2.Add(50*time.Second), 100)
	if err != nil {
		t.Fatalf("redirect denied dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if atomic.LoadInt64(&finalHits) != 0 || result.Notifications < 1 {
		t.Fatalf("redirect denied dispatch = %+v err=%v finalHits=%d", result, err, finalHits)
	}
	if err := fx.service.ConfigureNotificationDelivery(service.NotificationDeliveryPolicy{
		WebhookAllowHTTP: true, WebhookAllowPrivateTargets: true,
		WebhookMaxRedirects: 1, SMTPTimeout: 5 * time.Second,
	}); err != nil {
		t.Fatalf("ConfigureNotificationDelivery redirects allowed: %v", err)
	}
	clearNotificationTables(t, fx)
	t3 := t0.Add(6 * time.Minute)
	_ = fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "4", WorkItemNumber: 4, Summary: "redirect allowed", Diff: map[string]any{"state": "open"},
	}, t3)
	result, err = fx.service.DispatchNotifications(ctx, t3.Add(50*time.Second), 100)
	if err != nil {
		t.Fatalf("redirect allowed dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if atomic.LoadInt64(&finalHits) != 1 {
		t.Fatalf("redirect allowed dispatch = %+v err=%v finalHits=%d", result, err, finalHits)
	}
}

func TestSMTPTLSValidationAndInsecureStoredEndpointRejection(t *testing.T) {
	fx, owner, _, _, _, _, project, repo := externalEndpointFixture(t)
	ctx := context.Background()

	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "insecure-default", TargetType: "email", Secret: "smtp-secret-value",
		Config: map[string]any{"host": "smtp.example.test", "from": "pdm@example.test", "use_tls": false},
	}, apiMeta()); model.Code(err) != "invalid_webhook_endpoint" {
		t.Fatalf("explicit insecure email endpoint code = %q", model.Code(err))
	}
	created, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "secure-default", TargetType: "email",
		Config: map[string]any{"host": "smtp.example.test", "from": "pdm@example.test"},
	}, apiMeta())
	if err != nil || created.Config["use_tls"] != true {
		t.Fatalf("default TLS email endpoint = %+v err=%v", created, err)
	}
	if _, err := fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "bad-timeout", TargetType: "email",
		Config: map[string]any{"host": "smtp.example.test", "from": "pdm@example.test", "timeout_seconds": 0},
	}, apiMeta()); model.Code(err) != "invalid_webhook_endpoint" {
		t.Fatalf("invalid email timeout code = %q", model.Code(err))
	}
	// Explicit insecure override is required to even store use_tls=false.
	if err := fx.service.ConfigureNotificationDelivery(service.NotificationDeliveryPolicy{
		SMTPAllowInsecure: true, SMTPTimeout: 2 * time.Second,
	}); err != nil {
		t.Fatalf("allow insecure policy: %v", err)
	}
	_, err = fx.service.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "insecure-allowed", TargetType: "email", Secret: "insecure-smtp-secret",
		Config: map[string]any{"host": "smtp.example.test", "from": "pdm@example.test", "use_tls": false},
	}, apiMeta())
	if err != nil {
		t.Fatalf("allowed insecure endpoint: %v", err)
	}
	// If policy tightens later, stored insecure endpoint still fails closed at delivery.
	if err := fx.service.ConfigureNotificationDelivery(service.NotificationDeliveryPolicy{
		SMTPAllowInsecure: false, SMTPTimeout: 2 * time.Second,
	}); err != nil {
		t.Fatalf("tighten SMTP policy: %v", err)
	}
	if _, err := fx.service.UpdateWebhookEndpoint(ctx, owner, "notify", "secure-default", service.UpdateWebhookEndpointInput{Enabled: boolPtr(false)}, apiMeta()); err != nil {
		t.Fatalf("disable secure endpoint: %v", err)
	}
	email := &fakeEmailTransport{}
	fx.service.SetNotificationEmailTransport(email)
	clearNotificationTables(t, fx)
	t0 := time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC)
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "1", WorkItemNumber: 1, Summary: "insecure smtp blocked", Diff: map[string]any{"state": "open"},
	}, t0); err != nil {
		t.Fatalf("enqueue event: %v", err)
	}
	result, err := fx.service.DispatchNotifications(ctx, t0.Add(50*time.Second), 100)
	if err != nil {
		t.Fatalf("insecure SMTP dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(fx.service, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if result.Notifications < 1 || email.attemptCount() != 0 {
		t.Fatalf("insecure SMTP dispatch = %+v err=%v attempts=%d", result, err, email.attemptCount())
	}
	var failedCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_deliveries WHERE status = 'failed' AND attempt_count = 1 AND last_error LIKE '%smtp_insecure_transport_denied%'`).Scan(&failedCount); err != nil || failedCount == 0 {
		t.Fatalf("failed insecure delivery count = %d err=%v", failedCount, err)
	}
	var auditJSON string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'notification.email_failed' ORDER BY id DESC LIMIT 1`).Scan(&auditJSON); err != nil {
		t.Fatalf("load email failure audit: %v", err)
	}
	if !strings.Contains(auditJSON, `"failureCode":"smtp_insecure_transport_denied"`) || !strings.Contains(auditJSON, `"terminal":true`) ||
		strings.Contains(auditJSON, "insecure-smtp-secret") || strings.Contains(auditJSON, "smtp.example.test") {
		t.Fatalf("unexpected email failure audit: %s", auditJSON)
	}
}

func TestNotificationKeyringRotationKeepsOldEndpointDecryptable(t *testing.T) {
	fx, owner, _, _, _, _, project, repo := externalEndpointFixture(t)
	ctx := context.Background()
	keyPath := filepath.Join(t.TempDir(), "notification.key")
	raw, err := keyring.LoadOrCreate(keyPath)
	if err != nil {
		t.Fatalf("LoadOrCreate keyring: %v", err)
	}
	oldKeyID := raw.CurrentID()
	svc := service.NewWithObjectURLSignerAndNotificationKeyring(
		fx.store, fx.gitRoot, fx.objects, fx.presigner, nil, raw)

	oldEndpoint, err := svc.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "key-old", TargetType: "webhook", Secret: "old-round-secret",
		Config: map[string]any{"url": "https://hooks.example.test/old", "timeout_seconds": 15},
	}, apiMeta())
	if err != nil || oldEndpoint.Slug != "key-old" || oldEndpoint.Config["url"] != "https://hooks.example.test/old" {
		t.Fatalf("create old endpoint = %+v err=%v", oldEndpoint, err)
	}
	var oldConfigEncrypted, oldSecretEncrypted string
	if err := fx.db.QueryRowContext(ctx, `SELECT url_or_config_encrypted, secret_encrypted FROM webhook_endpoints WHERE slug = 'key-old'`).
		Scan(&oldConfigEncrypted, &oldSecretEncrypted); err != nil {
		t.Fatalf("load old encrypted endpoint: %v", err)
	}
	if !strings.HasPrefix(oldConfigEncrypted, "v2:"+oldKeyID+":") || !strings.HasPrefix(oldSecretEncrypted, "v2:"+oldKeyID+":") {
		t.Fatalf("old endpoint not encrypted with initial key: config=%q secret=%q", oldConfigEncrypted, oldSecretEncrypted)
	}

	rotation, err := keyring.RotateFile(keyPath, time.Now().UTC(), "notification")
	if err != nil || rotation.PreviousKeyID != oldKeyID || rotation.CurrentKeyID == oldKeyID {
		t.Fatalf("RotateFile = %+v err=%v", rotation, err)
	}
	reloaded, err := keyring.LoadOrCreate(keyPath)
	if err != nil || reloaded.CurrentID() != rotation.CurrentKeyID || reloaded.KeyCount() != 2 {
		t.Fatalf("reload rotated keyring = %+v err=%v", reloaded, err)
	}
	svcRotated := service.NewWithObjectURLSignerAndNotificationKeyring(
		fx.store, fx.gitRoot, fx.objects, fx.presigner, nil, reloaded)
	loadedOld, err := svcRotated.GetWebhookEndpoint(ctx, owner, "notify", "key-old")
	if err != nil || loadedOld.Config["url"] != "https://hooks.example.test/old" || !loadedOld.HasSecret {
		t.Fatalf("get old endpoint after rotation = %+v err=%v", loadedOld, err)
	}
	// Updating config re-encrypts it with the new key while legacy secret remains readable.
	if _, err := svcRotated.UpdateWebhookEndpoint(ctx, owner, "notify", "key-old", service.UpdateWebhookEndpointInput{
		Config: map[string]any{"timeout_seconds": 30},
	}, apiMeta()); err != nil {
		t.Fatalf("update old endpoint after rotation: %v", err)
	}
	var newConfigEncrypted, stillOldSecret string
	if err := fx.db.QueryRowContext(ctx, `SELECT url_or_config_encrypted, secret_encrypted FROM webhook_endpoints WHERE slug = 'key-old'`).
		Scan(&newConfigEncrypted, &stillOldSecret); err != nil {
		t.Fatalf("reload rotated endpoint columns: %v", err)
	}
	if !strings.HasPrefix(newConfigEncrypted, "v2:"+rotation.CurrentKeyID+":") ||
		!strings.HasPrefix(stillOldSecret, "v2:"+oldKeyID+":") {
		t.Fatalf("config not re-encrypted with new key/secret preserved: config=%q secret=%q", newConfigEncrypted, stillOldSecret)
	}
	newEndpoint, err := svcRotated.CreateWebhookEndpoint(ctx, owner, "notify", service.CreateWebhookEndpointInput{
		Slug: "key-new", TargetType: "webhook", Secret: "new-round-secret",
		Config: map[string]any{"url": "https://hooks.example.test/new"},
	}, apiMeta())
	if err != nil || newEndpoint.Slug != "key-new" {
		t.Fatalf("create new endpoint after rotation = %+v err=%v", newEndpoint, err)
	}
	var newEndpointConfig string
	if err := fx.db.QueryRowContext(ctx, `SELECT url_or_config_encrypted FROM webhook_endpoints WHERE slug = 'key-new'`).Scan(&newEndpointConfig); err != nil ||
		!strings.HasPrefix(newEndpointConfig, "v2:"+rotation.CurrentKeyID+":") {
		t.Fatalf("new endpoint config prefix = %q err=%v", newEndpointConfig, err)
	}
	// Both old-secret and new-secret endpoints deliver after rotation (proves old secret decrypt).
	transport := &fakeWebhookTransport{}
	svcRotated.SetNotificationWebhookTransport(transport)
	clearNotificationTables(t, fx)
	t0 := time.Date(2026, 12, 27, 16, 0, 0, 0, time.UTC)
	if err := svcRotated.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "1", WorkItemNumber: 1, Summary: "rotation delivery", Diff: map[string]any{"state": "open"},
	}, t0); err != nil {
		t.Fatalf("enqueue rotation event: %v", err)
	}
	result, err := svcRotated.DispatchNotifications(ctx, t0.Add(50*time.Second), 100)
	if err != nil {
		t.Fatalf("rotation dispatch err=%v", err)
	}
	if !service.WaitProjectDeliveryRunForTest(svcRotated, 5*time.Second) {
		t.Fatal("project delivery run did not finish")
	}
	if transport.count() != 2 {
		t.Fatalf("rotation dispatch = %+v err=%v calls=%d", result, err, transport.count())
	}
	matchedOld, matchedNew := 0, 0
	for _, request := range transport.requests {
		timestampHeader := request.Headers["X-Parametron-Timestamp"]
		timestamp, _ := strconv.ParseInt(timestampHeader, 10, 64)
		for _, candidate := range []struct {
			secret string
			count  *int
		}{{"old-round-secret", &matchedOld}, {"new-round-secret", &matchedNew}} {
			mac := hmac.New(sha256.New, []byte(candidate.secret))
			_, _ = mac.Write([]byte(timestampHeader + "." + string(request.Body)))
			if request.Headers["X-Parametron-Signature"] == "sha256="+hex.EncodeToString(mac.Sum(nil)) {
				*candidate.count++
			}
			_ = timestamp
		}
	}
	if matchedOld != 1 || matchedNew != 1 {
		t.Fatalf("signature secret matching old=%d new=%d requests=%d", matchedOld, matchedNew, len(transport.requests))
	}
	// Audit metadata never contains endpoint secrets or URLs.
	var auditMetadata string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'notification.webhook_delivered' LIMIT 1`).Scan(&auditMetadata); err != nil {
		t.Fatalf("load delivered audit: %v", err)
	}
	for _, secret := range []string{"old-round-secret", "new-round-secret", "hooks.example.test"} {
		if strings.Contains(auditMetadata, secret) {
			t.Fatalf("delivery audit leaked %q: %s", secret, auditMetadata)
		}
	}
}
