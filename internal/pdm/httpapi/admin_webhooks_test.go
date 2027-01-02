package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

type httpFakeWebhookTransport struct {
	mu       sync.Mutex
	requests []service.WebhookDeliveryRequest
	fail     bool
}

func (f *httpFakeWebhookTransport) Deliver(ctx context.Context, request service.WebhookDeliveryRequest) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	copied := request
	copied.Body = append([]byte(nil), request.Body...)
	copied.Headers = map[string]string{}
	for key, value := range request.Headers {
		copied.Headers[key] = value
	}
	f.requests = append(f.requests, copied)
	if f.fail {
		return 500, errors.New("simulated transport failure")
	}
	return 204, nil
}

func (f *httpFakeWebhookTransport) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.requests)
}

func TestAdminWebhooksHTTPContractSecretHandlingTestAndAudit(t *testing.T) {
	env := newTestEnv(t)
	createUserViaHTTP(t, env, "hookmanager", "manager")
	managerSession := loginViaHTTP(t, env, "hookmanager")

	for _, route := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/admin/webhooks", nil},
		{http.MethodPost, "/api/v1/admin/webhooks", map[string]any{"name": "x", "url": "https://hooks.example.test/x", "events": []string{"pr.opened"}}},
		{http.MethodPatch, "/api/v1/admin/webhooks/1", map[string]any{"name": "y"}},
		{http.MethodDelete, "/api/v1/admin/webhooks/1", nil},
		{http.MethodPost, "/api/v1/admin/webhooks/1/test", nil},
	} {
		if rec := env.request(t, route.method, route.path, "", route.body); rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s status=%d", route.method, route.path, rec.Code)
		}
		if rec := env.request(t, route.method, route.path, managerSession.Token, route.body); rec.Code != http.StatusForbidden {
			t.Fatalf("non-admin %s %s status=%d body=%s", route.method, route.path, rec.Code, rec.Body.String())
		}
	}

	if rec := env.request(t, http.MethodPost, "/api/v1/admin/webhooks", env.token, map[string]any{
		"name": "Events", "url": "https://hooks.example.test/hook", "events": []string{},
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_events" {
		t.Fatalf("empty events status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/webhooks", env.token, map[string]any{
		"name": "Events", "url": "https://hooks.example.test/hook", "events": []string{"pr.opened", "bogus"},
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_events" {
		t.Fatalf("unknown events status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/webhooks", env.token, map[string]any{
		"name": "URL", "url": "http://hooks.example.test/hook", "events": []string{"pr.opened"},
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_webhook_endpoint" {
		t.Fatalf("http url status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/webhooks", env.token, map[string]any{
		"name": "", "url": "https://hooks.example.test/hook", "events": []string{"pr.opened"},
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("empty name status=%d body=%s", rec.Code, rec.Body.String())
	}

	secret := "http-webhook-secret"
	rec := env.request(t, http.MethodPost, "/api/v1/admin/webhooks", env.token, map[string]any{
		"name": "HTTP hook", "url": "https://hooks.example.test/hook?token=url-secret-value",
		"events": []string{"pr.opened", "issue.opened"}, "secret": secret, "enabled": true,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created["name"] != "HTTP hook" || created["url"] != "https://hooks.example.test/hook?token=url-secret-value" ||
		created["enabled"] != true || created["has_secret"] != true || created["last_delivery"] != nil {
		t.Fatalf("created = %+v", created)
	}
	for _, forbidden := range []string{secret, `"secret"`, "url-secret-value"} {
		if forbidden == "url-secret-value" {
			// URL itself is returned to admins; only the secret must never appear.
			if strings.Contains(rec.Body.String(), secret) || strings.Contains(rec.Body.String(), `"secret"`) {
				t.Fatalf("response leaked secret: %s", rec.Body.String())
			}
			continue
		}
		if strings.Contains(rec.Body.String(), forbidden) {
			t.Fatalf("response leaked %q: %s", forbidden, rec.Body.String())
		}
	}
	id := int64(created["id"].(float64))
	if loc := rec.Header().Get("Location"); loc != "/api/v1/admin/webhooks/"+formatID(id) {
		t.Fatalf("Location = %q", loc)
	}

	if rec := env.request(t, http.MethodGet, "/api/v1/admin/webhooks", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	} else {
		var list struct {
			Webhooks []map[string]any `json:"webhooks"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.Webhooks) != 1 || list.Webhooks[0]["id"] != float64(id) {
			t.Fatalf("list body=%s err=%v", rec.Body.String(), err)
		}
		if strings.Contains(rec.Body.String(), secret) || strings.Contains(rec.Body.String(), `"secret"`) {
			t.Fatalf("list leaked secret: %s", rec.Body.String())
		}
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/webhooks?limit=1", env.token, nil); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("unknown list query status=%d body=%s", rec.Code, rec.Body.String())
	}

	// PATCH without secret keeps it; null removes it.
	rec = env.request(t, http.MethodPatch, "/api/v1/admin/webhooks/"+formatID(id), env.token, map[string]any{"name": "Renamed"})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch name status=%d body=%s", rec.Code, rec.Body.String())
	}
	var patched map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &patched)
	if patched["name"] != "Renamed" || patched["has_secret"] != true {
		t.Fatalf("patch keep secret = %+v", patched)
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/admin/webhooks/"+formatID(id), env.token, map[string]any{"secret": nil})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch secret null status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &patched)
	if patched["has_secret"] != false {
		t.Fatalf("patch secret null = %+v", patched)
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/webhooks/"+formatID(id), env.token, map[string]any{}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("empty patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/webhooks/"+formatID(id), env.token, map[string]any{"bogus": true}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("unknown patch field status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/webhooks/99999", env.token, map[string]any{"name": "x"}); rec.Code != http.StatusNotFound {
		t.Fatalf("patch missing status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Disabled test returns 409 webhook_disabled.
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/webhooks/"+formatID(id), env.token, map[string]any{"enabled": false}); rec.Code != http.StatusOK {
		t.Fatalf("disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/webhooks/"+formatID(id)+"/test", env.token, nil); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "webhook_disabled" {
		t.Fatalf("disabled test status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/webhooks/"+formatID(id), env.token, map[string]any{"enabled": true, "secret": "new-secret"}); rec.Code != http.StatusOK {
		t.Fatalf("enable status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Test endpoint success and safe failure.
	fake := &httpFakeWebhookTransport{}
	env.service.SetNotificationWebhookTransport(fake)
	rec = env.request(t, http.MethodPost, "/api/v1/admin/webhooks/"+formatID(id)+"/test", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("test success status=%d body=%s", rec.Code, rec.Body.String())
	}
	var testOK struct {
		OK    bool `json:"ok"`
		Error any  `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &testOK)
	if !testOK.OK || testOK.Error != nil || fake.count() != 1 {
		t.Fatalf("test success body=%s calls=%d", rec.Body.String(), fake.count())
	}
	if strings.Contains(rec.Body.String(), "new-secret") {
		t.Fatalf("test response leaked secret: %s", rec.Body.String())
	}
	fake.fail = true
	rec = env.request(t, http.MethodPost, "/api/v1/admin/webhooks/"+formatID(id)+"/test", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("test failure status=%d body=%s", rec.Code, rec.Body.String())
	}
	var testFail struct {
		OK    bool `json:"ok"`
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &testFail)
	if testFail.OK || testFail.Error == nil || testFail.Error.Code == "" || testFail.Error.Message == "" {
		t.Fatalf("test failure body=%s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "new-secret") || strings.Contains(rec.Body.String(), "hooks.example.test") {
		t.Fatalf("test failure leaked destination/secret: %s", rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/admin/webhooks", env.token, nil)
	var listed struct {
		Webhooks []model.ServerWebhook `json:"webhooks"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &listed)
	if len(listed.Webhooks) != 1 || listed.Webhooks[0].LastDelivery == nil || listed.Webhooks[0].LastDelivery.Status != "failed" {
		t.Fatalf("last delivery list = %s", rec.Body.String())
	}

	// Delete and missing.
	rec = env.request(t, http.MethodDelete, "/api/v1/admin/webhooks/"+formatID(id), env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodDelete, "/api/v1/admin/webhooks/"+formatID(id), env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("second delete status=%d", rec.Code)
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/webhooks/99999/test", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing test status=%d", rec.Code)
	}

	// Audit events exist with actor and no secret/url.
	for _, action := range []string{"server.webhook_created", "server.webhook_updated", "server.webhook_deleted"} {
		var count int
		var actorID int64
		if err := env.db.QueryRowContext(context.Background(),
			`SELECT COUNT(*), COALESCE(MAX(actor_id), 0) FROM audit_events WHERE action = ?`, action,
		).Scan(&count, &actorID); err != nil || count == 0 || actorID != env.user.ID {
			t.Fatalf("audit %s count=%d actor=%d err=%v", action, count, actorID, err)
		}
	}
	var metadata string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT metadata_json FROM audit_events WHERE action = 'server.webhook_created' ORDER BY id DESC LIMIT 1`).Scan(&metadata); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{secret, "new-secret", "url-secret-value", "hooks.example.test"} {
		if strings.Contains(metadata, forbidden) {
			t.Fatalf("audit metadata leaked %q: %s", forbidden, metadata)
		}
	}
}

func formatID(id int64) string { return strconv.FormatInt(id, 10) }
