package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func configuredHandler(env testEnv, mutate func(*Config)) http.Handler {
	cfg := Config{
		DB:             env.db,
		Service:        env.service,
		BootstrapToken: env.token,
		RunnerToken:    env.runnerToken,
		BootstrapUser:  env.user,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	return NewHandler(cfg)
}

func TestObservabilityRequestIDAccessLoggingAndBodyLimit(t *testing.T) {
	env := newTestEnv(t)
	var logBuffer bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuffer, &slog.HandlerOptions{Level: slog.LevelDebug}))
	env.handler = configuredHandler(env, func(cfg *Config) {
		cfg.Logger = logger
		cfg.MaxRequestBodyBytes = 512
	})
	secretPassword := "super-secret-password-value"
	body := `{"username":"alice","email":"alice@example.test","password":"` + secretPassword + `"}`
	req := httptest.NewRequest(http.MethodPost, "/api/v1/users?trace=query-secret-value", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+env.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Request-ID", "client-request-123")
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create user status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Request-ID") != "client-request-123" {
		t.Fatalf("X-Request-ID = %q", rec.Header().Get("X-Request-ID"))
	}
	logLine := strings.TrimSpace(logBuffer.String())
	if logLine == "" {
		t.Fatal("expected access log output")
	}
	for _, secret := range []string{secretPassword, "query-secret-value", env.token, "Authorization", "Bearer"} {
		if strings.Contains(logLine, secret) {
			t.Fatalf("access log leaked secret %q: %s", secret, logLine)
		}
	}
	var entry map[string]any
	if err := json.Unmarshal([]byte(logLine), &entry); err != nil {
		t.Fatalf("access log is not JSON: %v (%s)", err, logLine)
	}
	if entry["request_id"] != "client-request-123" || entry["method"] != "POST" ||
		entry["route"] != "/api/v1/users" || entry["status"] != float64(http.StatusCreated) ||
		entry["remote_ip"] == "" || entry["duration_ms"] == nil || entry["bytes"] == nil {
		t.Fatalf("unexpected access log entry: %+v", entry)
	}
	if entry["user_id"] != float64(env.user.ID) {
		t.Fatalf("access log user_id = %v want %d", entry["user_id"], env.user.ID)
	}
	// Invalid incoming request ID is replaced with a generated safe ID.
	logBuffer.Reset()
	req = httptest.NewRequest(http.MethodGet, "/api/v1/projects", nil)
	req.Header.Set("X-Request-ID", "invalid id!")
	req.Header.Set("Authorization", "Bearer "+env.token)
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("projects status=%d body=%s", rec.Code, rec.Body.String())
	}
	generatedID := rec.Header().Get("X-Request-ID")
	if generatedID == "" || generatedID == "invalid id!" || !validRequestID(generatedID) {
		t.Fatalf("generated X-Request-ID = %q", generatedID)
	}

	// Configured body limit returns deterministic 413 before handler decoding.
	env.handler = configuredHandler(env, func(cfg *Config) { cfg.MaxRequestBodyBytes = 64 })
	large := strings.Repeat("x", 65)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/auth/login", strings.NewReader(large))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge || decodeErrorCode(t, rec) != "request_too_large" {
		t.Fatalf("oversized body status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestObservabilityCORSReadinessMetricsAndRateLimit(t *testing.T) {
	env := newTestEnv(t)
	env.handler = configuredHandler(env, func(cfg *Config) {
		cfg.CORSAllowedOrigins = []string{"https://studio.example"}
	})
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("Origin", "https://studio.example")
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Access-Control-Allow-Origin") != "https://studio.example" ||
		rec.Header().Get("Vary") != "Origin" || rec.Header().Get("Access-Control-Expose-Headers") != "X-Request-ID" {
		t.Fatalf("allowed CORS response status=%d headers=%+v", rec.Code, rec.Header())
	}
	req = httptest.NewRequest(http.MethodOptions, "/api/v1/projects", nil)
	req.Header.Set("Origin", "https://studio.example")
	req.Header.Set("Access-Control-Request-Method", "POST")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "https://studio.example" ||
		!strings.Contains(rec.Header().Get("Access-Control-Allow-Headers"), "Authorization") ||
		!strings.Contains(rec.Header().Get("Access-Control-Allow-Methods"), "POST") {
		t.Fatalf("CORS preflight status=%d headers=%+v", rec.Code, rec.Header())
	}
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "cors_origin_not_allowed" {
		t.Fatalf("disallowed CORS status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Wildcard policy.
	wildcardEnv := newTestEnv(t)
	wildcardEnv.handler = configuredHandler(wildcardEnv, func(cfg *Config) { cfg.CORSAllowedOrigins = []string{"*"} })
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("Origin", "https://anything.example")
	rec = httptest.NewRecorder()
	wildcardEnv.handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("wildcard CORS status=%d headers=%+v", rec.Code, rec.Header())
	}

	// Readiness/liveness semantics.
	readyEnv := newTestEnv(t)
	readyEnv.handler = configuredHandler(readyEnv, func(cfg *Config) {
		cfg.Readiness = func(context.Context) error { return errors.New("dependency down") }
	})
	rec = readyEnv.request(t, http.MethodGet, "/readyz", "", nil)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"status":"not_ready"`) ||
		!strings.Contains(rec.Body.String(), `"dependencies":"failed"`) {
		t.Fatalf("failing readiness status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = readyEnv.request(t, http.MethodGet, "/healthz", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("liveness healthz status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/readyz", "", nil); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"status":"ready"`) || !strings.Contains(rec.Body.String(), `"database":"ok"`) {
		t.Fatalf("healthy readiness status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/readyz", "", nil); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("non-GET readiness status=%d", rec.Code)
	}

	// Metrics capture HTTP requests and operational state.
	metricsEnv := newTestEnv(t)
	metricsEnv.handler = configuredHandler(metricsEnv, nil)
	if rec = metricsEnv.request(t, http.MethodGet, "/healthz", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("metrics preflight healthz status=%d", rec.Code)
	}
	if rec = metricsEnv.request(t, http.MethodGet, "/api/v1/projects?token=metrics-query-secret", metricsEnv.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("metrics preflight projects status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = metricsEnv.request(t, http.MethodPost, "/api/v1/projects", metricsEnv.token, map[string]any{"slug": "metrics-project", "name": "Metrics Project"}); rec.Code != http.StatusCreated {
		t.Fatalf("metrics preflight create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = metricsEnv.request(t, http.MethodGet, "/metrics", "", nil)
	if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/plain") {
		t.Fatalf("metrics status=%d content-type=%q body=%s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	metricsBody := rec.Body.String()
	for _, want := range []string{
		`parametron_pdm_build_info{version="dev"} 1`,
		`parametron_pdm_http_requests_total{method="GET",route="/healthz",status="200"} 1`,
		`parametron_pdm_http_requests_total{method="GET",route="/api/v1/projects",status="200"} 1`,
		`parametron_pdm_http_requests_total{method="POST",route="/api/v1/projects",status="201"} 1`,
		`parametron_pdm_storage_database_ready 1`,
		`parametron_pdm_storage_projects 1`,
		`parametron_pdm_storage_repositories 1`,
		`parametron_pdm_locks_active 0`,
		`parametron_pdm_jobs_queued 0`,
		`parametron_pdm_notification_outbox_pending 0`,
		`parametron_pdm_notification_deliveries_pending 0`,
		`parametron_pdm_backup_last_restore_timestamp_seconds 0`,
	} {
		if !strings.Contains(metricsBody, want) {
			t.Fatalf("metrics missing %q\n%s", want, metricsBody)
		}
	}
	if strings.Contains(metricsBody, "metrics-query-secret") || strings.Contains(metricsBody, metricsEnv.token) {
		t.Fatalf("metrics leaked secret/query material")
	}

	// Rate limiting: burst 2 then 429; healthz remains exempt.
	rateEnv := newTestEnv(t)
	rateEnv.handler = configuredHandler(rateEnv, func(cfg *Config) {
		cfg.RateLimitPerMinute = 60
		cfg.RateLimitBurst = 2
	})
	for i := 0; i < 2; i++ {
		if rec = rateEnv.request(t, http.MethodGet, "/api/v1/auth/me", rateEnv.token, nil); rec.Code != http.StatusOK {
			t.Fatalf("rate-limited request %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec = rateEnv.request(t, http.MethodGet, "/api/v1/auth/me", rateEnv.token, nil)
	if rec.Code != http.StatusTooManyRequests || decodeErrorCode(t, rec) != "rate_limited" || rec.Header().Get("Retry-After") != "60" {
		t.Fatalf("rate limit status=%d headers=%+v body=%s", rec.Code, rec.Header(), rec.Body.String())
	}
	if rec = rateEnv.request(t, http.MethodGet, "/healthz", "", nil); rec.Code != http.StatusOK {
		t.Fatalf("healthz should bypass rate limiting, status=%d", rec.Code)
	}
	_ = time.Second
}

func TestObservabilityVersionReflectsInjectedServerVersion(t *testing.T) {
	original := Version
	t.Cleanup(func() { Version = original })
	Version = "0.1.0-injected-test"
	env := newTestEnv(t)

	rec := env.request(t, http.MethodGet, "/healthz", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status=%d body=%s", rec.Code, rec.Body.String())
	}
	var health map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &health); err != nil {
		t.Fatalf("decode healthz: %v", err)
	}
	if health["version"] != "0.1.0-injected-test" || health["status"] != "ok" || health["service"] != "parametron-pdm" {
		t.Fatalf("unexpected healthz with injected Version: %+v", health)
	}

	rec = env.request(t, http.MethodGet, "/readyz", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("readyz status=%d body=%s", rec.Code, rec.Body.String())
	}
	var ready map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &ready); err != nil {
		t.Fatalf("decode readyz: %v", err)
	}
	if ready["version"] != "0.1.0-injected-test" || ready["status"] != "ready" || ready["service"] != "parametron-pdm" {
		t.Fatalf("unexpected readyz with injected Version: %+v", ready)
	}
	checks, ok := ready["checks"].(map[string]any)
	if !ok || checks["database"] != "ok" {
		t.Fatalf("readyz checks schema changed: %+v", ready)
	}

	rec = env.request(t, http.MethodGet, "/metrics", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `parametron_pdm_build_info{version="0.1.0-injected-test"} 1`) {
		t.Fatalf("metrics missing injected build_info: %s", rec.Body.String())
	}
}

func TestBuildTimeVersionInjectionContract(t *testing.T) {
	expected := os.Getenv("PDM_EXPECT_BUILD_VERSION")
	if expected == "" {
		t.Skip("set PDM_EXPECT_BUILD_VERSION and -ldflags -X parametron/internal/pdm/httpapi.Version=... to verify build-time injection")
	}
	if Version != expected {
		t.Fatalf("Version = %q, want injected %q", Version, expected)
	}
	env := newTestEnv(t)
	if rec := env.request(t, http.MethodGet, "/healthz", "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"version":"`+expected+`"`) {
		t.Fatalf("healthz does not report injected version: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/readyz", "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"version":"`+expected+`"`) {
		t.Fatalf("readyz does not report injected version: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/metrics", "", nil); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `parametron_pdm_build_info{version="`+expected+`"} 1`) {
		t.Fatalf("metrics does not report injected version: status=%d body=%s", rec.Code, rec.Body.String())
	}
}
