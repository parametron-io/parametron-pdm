package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func TestWebhookEndpointManagementHTTPCRUDRBACRedaction(t *testing.T) {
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
	if _, err := env.service.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "work", Name: "Work"}, service.RequestMeta{Origin: "api", IPAddress: "127.0.0.1"}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if _, err := env.service.ReplaceTeamMembers(ctx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}}, service.RequestMeta{Origin: "api", IPAddress: "127.0.0.1"}); err != nil {
		t.Fatalf("assign mechanical: %v", err)
	}
	webhookURL := "https://hooks.example.test/path?token=url-secret"
	secret := "endpoint-secret-value"
	rec := env.request(t, http.MethodPost, "/api/v1/projects/work/webhooks", "owner-token", map[string]any{
		"slug": "primary", "target_type": "webhook",
		"config": map[string]any{"url": webhookURL, "timeout_seconds": 20},
		"secret": secret,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create webhook status=%d body=%s", rec.Code, rec.Body.String())
	}
	var endpoint model.WebhookEndpoint
	if err := json.Unmarshal(rec.Body.Bytes(), &endpoint); err != nil || endpoint.Slug != "primary" || endpoint.TargetType != "webhook" ||
		!endpoint.Enabled || !endpoint.HasSecret || endpoint.Config["url"] != webhookURL {
		t.Fatalf("created endpoint = %+v err=%v", endpoint, err)
	}
	if strings.Contains(rec.Body.String(), secret) || strings.Contains(rec.Body.String(), `"secret"`) {
		t.Fatalf("secret leaked in create response: %s", rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/projects/work/webhooks/primary" {
		t.Fatalf("Location = %q", loc)
	}
	var configEncrypted, secretEncrypted string
	if err := env.db.QueryRowContext(ctx, `SELECT url_or_config_encrypted, secret_encrypted FROM webhook_endpoints WHERE slug = 'primary'`).
		Scan(&configEncrypted, &secretEncrypted); err != nil {
		t.Fatalf("load encrypted columns: %v", err)
	}
	if strings.Contains(configEncrypted, webhookURL) || strings.Contains(secretEncrypted, secret) ||
		!strings.HasPrefix(configEncrypted, "v1:") || !strings.HasPrefix(secretEncrypted, "v1:") {
		t.Fatalf("endpoint not encrypted at rest: config=%q secret=%q", configEncrypted, secretEncrypted)
	}
	var auditJSON string
	if err := env.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'webhook_endpoint.created' LIMIT 1`).Scan(&auditJSON); err != nil {
		t.Fatalf("load endpoint audit: %v", err)
	}
	if strings.Contains(auditJSON, secret) || strings.Contains(auditJSON, "url-secret") || strings.Contains(auditJSON, "hooks.example") {
		t.Fatalf("secret/url leaked in audit: %s", auditJSON)
	}

	// Validation + duplicate + RBAC + missing endpoint errors.
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/work/webhooks", "owner-token", map[string]any{
		"slug": "bad", "target_type": "webhook", "config": map[string]any{"url": "ftp://bad"},
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_webhook_endpoint" {
		t.Fatalf("invalid config status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/work/webhooks", "owner-token", map[string]any{
		"slug": "primary", "target_type": "webhook", "config": map[string]any{"url": "https://x.test"},
	}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "webhook_endpoint_exists" {
		t.Fatalf("duplicate status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/work/webhooks", "alice-token", map[string]any{
		"slug": "alice-hook", "target_type": "webhook", "config": map[string]any{"url": "https://x.test"},
	}); rec.Code != http.StatusForbidden {
		t.Fatalf("alice create status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/webhooks", "alice-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("alice list status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/webhooks", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave list status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/webhooks/missing", "owner-token", nil); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "webhook_endpoint_not_found" {
		t.Fatalf("missing get status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Create email endpoint, list bounded, get, patch config/secret/enabled, delete.
	rec = env.request(t, http.MethodPost, "/api/v1/projects/work/webhooks", "owner-token", map[string]any{
		"slug": "mailer", "target_type": "email", "secret": "smtp-secret",
		"config": map[string]any{"host": "smtp.example.test", "port": 2525, "from": "pdm@example.test"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create email endpoint status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/webhooks?limit=1&offset=0", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list endpoints status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list service.WebhookEndpointListResult
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || list.Total != 2 || len(list.Endpoints) != 1 || list.Endpoints[0].Slug != "primary" {
		t.Fatalf("list endpoints = %+v err=%v", list, err)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/webhooks?bogus=1", "owner-token", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown list query status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/webhooks?limit=0", "owner-token", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid list limit status=%d", rec.Code)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/webhooks/mailer", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get endpoint status=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &endpoint); err != nil || endpoint.Slug != "mailer" || !endpoint.HasSecret || endpoint.Config["host"] != "smtp.example.test" {
		t.Fatalf("get endpoint = %+v err=%v", endpoint, err)
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/webhooks/primary", "owner-token", map[string]any{
		"config": map[string]any{"timeout_seconds": 45}, "secret": "rotated-secret", "enabled": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch endpoint status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &endpoint); err != nil || endpoint.Enabled || !endpoint.HasSecret ||
		endpoint.Config["url"] != webhookURL || endpoint.Config["timeout_seconds"] != float64(45) {
		t.Fatalf("patched endpoint = %+v err=%v", endpoint, err)
	}
	if strings.Contains(rec.Body.String(), "rotated-secret") {
		t.Fatalf("rotated secret leaked in patch response: %s", rec.Body.String())
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/webhooks/primary", "alice-token", map[string]any{"enabled": true}); rec.Code != http.StatusForbidden {
		t.Fatalf("alice patch status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/webhooks/primary", "owner-token", map[string]any{}); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty patch status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodDelete, "/api/v1/projects/work/webhooks/primary", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave delete status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodDelete, "/api/v1/projects/work/webhooks/primary", "owner-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("delete endpoint status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/webhooks/primary", "owner-token", nil); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "webhook_endpoint_not_found" {
		t.Fatalf("deleted get status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodDelete, "/api/v1/projects/work/webhooks/primary", "owner-token", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("double delete status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/webhooks", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized list status=%d", rec.Code)
	}
}
