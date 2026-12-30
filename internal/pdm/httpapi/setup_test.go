package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

type mutableSetupClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *mutableSetupClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *mutableSetupClock) Advance(duration time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(duration)
}

type setupTestEnv struct {
	handler   http.Handler
	service   *service.Service
	db        *storage.DB
	st        *store.Store
	dataDir   string
	gitRoot   string
	manager   *serverconfig.Manager
	code      string
	clock     *mutableSetupClock
	logBuffer *bytes.Buffer
}

func setupTestPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buffer.Bytes()
}

func setupHugePNGHeader(t *testing.T) []byte {
	t.Helper()
	data := append([]byte(nil), setupTestPNG(t)...)
	binary.BigEndian.PutUint32(data[16:20], 40000)
	binary.BigEndian.PutUint32(data[20:24], 40000)
	binary.BigEndian.PutUint32(data[29:33], crc32.ChecksumIEEE(data[12:29]))
	return data
}

func newSetupTestEnv(t *testing.T, code string, storageCheck func(context.Context) error) *setupTestEnv {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	db, err := storage.Open(filepath.Join(dataDir, "pdm.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	st := store.New(db)
	gitRoot := filepath.Join(dataDir, "git")
	objects := objstore.NewLocal(filepath.Join(dataDir, "objects"))
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	svc := service.New(st, gitRoot, objects, presigner)
	clock := &mutableSetupClock{now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)}
	logBuffer := &bytes.Buffer{}
	logger := slog.New(slog.NewJSONHandler(logBuffer, &slog.HandlerOptions{Level: slog.LevelInfo}))
	manager := serverconfig.Load(ctx, dataDir, logger)
	svc.ConfigureServerSettings(manager)
	env := &setupTestEnv{
		service: svc, db: db, st: st, dataDir: dataDir, gitRoot: gitRoot,
		manager: manager, code: code, clock: clock, logBuffer: logBuffer,
	}
	env.handler = env.newHandler(code, storageCheck, logger)
	return env
}

func (e *setupTestEnv) newHandler(code string, storageCheck func(context.Context) error, logger *slog.Logger) http.Handler {
	return NewHandler(Config{
		DB:                  e.db,
		Service:             e.service,
		Logger:              logger,
		SetupCode:           code,
		StorageCheck:        storageCheck,
		Now:                 e.clock.Now,
		MaxRequestBodyBytes: 1 << 20,
	})
}

func (e *setupTestEnv) request(t *testing.T, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader *bytes.Reader
	switch payload := body.(type) {
	case nil:
		reader = bytes.NewReader(nil)
	case []byte:
		reader = bytes.NewReader(payload)
	case string:
		reader = bytes.NewReader([]byte(payload))
	default:
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req := httptest.NewRequest(method, path, reader)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	e.handler.ServeHTTP(rec, req)
	return rec
}

func setupErrorDetails(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var envelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v body=%s", err, rec.Body.String())
	}
	return envelope.Error.Details
}

func setupErrorField(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	details := setupErrorDetails(t, rec)
	field, _ := details["field"].(string)
	return field
}

func setupPayload(code string, logo []byte) map[string]any {
	company := map[string]any{
		"name":      "Acme Machinery",
		"time_zone": "Europe/Istanbul",
	}
	if logo != nil {
		company["logo_base64"] = base64.StdEncoding.EncodeToString(logo)
	}
	return map[string]any{
		"code":    code,
		"company": company,
		"administrator": map[string]any{
			"username": "elif.kaya",
			"email":    "elif@acme.example",
			"password": "correct-horse-battery",
		},
		"approvals": 1,
	}
}

func TestGenerateSetupCodeAndBanner(t *testing.T) {
	pattern := regexp.MustCompile(`^[ABCDEFGHJKMNPQRSTUVWXYZ23456789]{4}-[ABCDEFGHJKMNPQRSTUVWXYZ23456789]{4}$`)
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		code, err := GenerateSetupCode()
		if err != nil {
			t.Fatalf("GenerateSetupCode: %v", err)
		}
		if !pattern.MatchString(code) || seen[code] {
			t.Fatalf("unexpected setup code %q", code)
		}
		seen[code] = true
	}
	banner := SetupCodeBanner("K7QF-2M9X")
	want := "============================================\n" +
		"  This server is not set up yet.\n" +
		"  Setup code: K7QF-2M9X\n" +
		"  Open Parametron Studio and connect to it.\n" +
		"============================================\n"
	if banner != want {
		t.Fatalf("banner = %q, want %q", banner, want)
	}
}

func TestSetupHTTPFullFlowStateLogoAndBootstrapExclusion(t *testing.T) {
	env := newSetupTestEnv(t, "K7QF-2M9X", nil)
	pngBytes := setupTestPNG(t)

	rec := env.request(t, http.MethodGet, "/api/v1/setup", "", nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"state":"required"`) {
		t.Fatalf("GET setup required status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/setup/logo", "", nil)
	if rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "not_found" {
		t.Fatalf("GET logo before setup status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Normalized code (lowercase, spaces, missing dash) is accepted by verify.
	rec = env.request(t, http.MethodPost, "/api/v1/setup/verify", "", map[string]any{"code": " k7qf 2m9x "})
	if rec.Code != http.StatusOK {
		t.Fatalf("verify normalized code status=%d body=%s", rec.Code, rec.Body.String())
	}
	var checks setupVerifyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &checks); err != nil {
		t.Fatalf("decode verify: %v", err)
	}
	if checks.Checks["database"] != "ok" || checks.Checks["storage"] != "ok" || checks.Checks["email"] != "not_configured" {
		t.Fatalf("verify checks = %+v", checks.Checks)
	}

	payload := setupPayload(" k7qf-2m9x ", pngBytes)
	rec = env.request(t, http.MethodPost, "/api/v1/setup", "", payload)
	if rec.Code != http.StatusCreated {
		t.Fatalf("complete setup status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "correct-horse-battery") || strings.Contains(rec.Body.String(), "K7QF") {
		t.Fatalf("setup response leaked secret material: %s", rec.Body.String())
	}
	var session model.UserSession
	if err := json.Unmarshal(rec.Body.Bytes(), &session); err != nil {
		t.Fatalf("decode setup session: %v", err)
	}
	if session.Token == "" || !strings.HasPrefix(session.Token, service.SessionTokenPrefix) || session.TokenType != "Bearer" ||
		session.ExpiresAt == "" || session.User.Username != "elif.kaya" || !session.User.IsInstanceAdmin || session.User.Disabled {
		t.Fatalf("unexpected setup session: %+v", session)
	}
	ctx := context.Background()
	var adminRows, markerRows int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE lower(username) = 'admin'`).Scan(&adminRows); err != nil || adminRows != 0 {
		t.Fatalf("no bootstrap admin user must be created without token: rows=%d err=%v", adminRows, err)
	}
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM server_setup WHERE id = 1`).Scan(&markerRows); err != nil || markerRows != 1 {
		t.Fatalf("setup marker rows=%d err=%v", markerRows, err)
	}
	for _, action := range []string{"setup.completed", "auth.user_created", "auth.login_succeeded"} {
		var count int
		if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(&count); err != nil || count != 1 {
			t.Fatalf("audit %s count=%d err=%v", action, count, err)
		}
	}
	var auditedPassword, auditedCode, auditedToken int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE metadata_json LIKE ? OR metadata_json LIKE ? OR metadata_json LIKE ?`,
		"%correct-horse-battery%", "%K7QF%", "%"+session.Token+"%").Scan(&auditedPassword); err != nil {
		t.Fatalf("check audit secret leakage: %v", err)
	}
	_ = auditedCode
	_ = auditedToken
	if auditedPassword != 0 {
		t.Fatalf("audit events leaked setup secret material")
	}

	rec = env.request(t, http.MethodGet, "/api/v1/auth/me", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("setup session token rejected: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": "elif.kaya", "password": "correct-horse-battery",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("login with setup password status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/v1/setup", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET setup done status=%d body=%s", rec.Code, rec.Body.String())
	}
	var state setupStateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil || state.State != "done" || state.Company == nil ||
		state.Company.Name != "Acme Machinery" || !state.Company.HasLogo {
		t.Fatalf("setup done state = %+v err=%v body=%s", state, err, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/setup/logo", "", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "image/png" ||
		rec.Header().Get("X-Content-Type-Options") != "nosniff" || !bytes.Equal(rec.Body.Bytes(), pngBytes) {
		t.Fatalf("logo response status=%d content-type=%q nosniff=%q len=%d", rec.Code,
			rec.Header().Get("Content-Type"), rec.Header().Get("X-Content-Type-Options"), rec.Body.Len())
	}

	repoDir := serverconfig.RepoPath(env.dataDir)
	head, exists, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil || !exists {
		t.Fatalf("server-config head=%q exists=%v err=%v", head, exists, err)
	}
	commit, err := gitstore.GetCommit(ctx, repoDir, head)
	if err != nil || commit.AuthorName != "elif.kaya" || commit.AuthorEmail != "elif@acme.example" ||
		commit.CommitterName != gitstore.CommitAuthorName {
		t.Fatalf("server.yaml commit = %+v err=%v", commit, err)
	}
	reloaded := serverconfig.Load(ctx, env.dataDir, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 100})))
	if snap := reloaded.Snapshot(); snap.Settings.Company == nil || snap.Settings.Company.Name != "Acme Machinery" ||
		snap.Settings.Defaults.Project.Approvals != 1 || !snap.HasLogo() || !bytes.Equal(snap.Logo, pngBytes) {
		t.Fatalf("reloaded settings snapshot = %+v", snap)
	}

	// Done is checked before body parsing for both POST requests.
	rec = env.request(t, http.MethodPost, "/api/v1/setup/verify", "", "{not-json")
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "setup_already_done" {
		t.Fatalf("done verify malformed body status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/setup", "", "{not-json")
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "setup_already_done" {
		t.Fatalf("done setup malformed body status=%d body=%s", rec.Code, rec.Body.String())
	}

	// The setup code and password appear in no access log or metric output.
	metrics := env.request(t, http.MethodGet, "/metrics", "", nil)
	logs := env.logBuffer.String()
	for _, secret := range []string{"correct-horse-battery", "K7QF-2M9X", "K7QF2M9X", session.Token} {
		if strings.Contains(logs, secret) || strings.Contains(metrics.Body.String(), secret) {
			t.Fatalf("secret material %q leaked into logs or metrics", secret)
		}
	}
}

func TestSetupVerifyChecksReportErrorAndLogReason(t *testing.T) {
	env := newSetupTestEnv(t, "K7QF-2M9X", func(context.Context) error {
		return errors.New("storage unavailable detail")
	})
	rec := env.request(t, http.MethodPost, "/api/v1/setup/verify", "", map[string]any{"code": "K7QF-2M9X"})
	if rec.Code != http.StatusOK {
		t.Fatalf("verify status=%d body=%s", rec.Code, rec.Body.String())
	}
	var response setupVerifyResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode verify: %v", err)
	}
	if response.Checks["storage"] != "error" || response.Checks["database"] != "ok" || response.Checks["email"] != "not_configured" {
		t.Fatalf("verify checks = %+v", response.Checks)
	}
	if strings.Contains(rec.Body.String(), "storage unavailable detail") || !strings.Contains(env.logBuffer.String(), "storage unavailable detail") {
		t.Fatalf("storage reason must be logged only: body=%s logs=%s", rec.Body.String(), env.logBuffer.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/setup/verify", "", map[string]any{"code": "K7QF-2M9X"})
	if rec.Code != http.StatusOK {
		t.Fatalf("second verify status=%d body=%s", rec.Code, rec.Body.String())
	}
	nilDBHandler := NewHandler(Config{DB: nil, Service: env.service, Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 100})), SetupCode: "K7QF-2M9X", Now: env.clock.Now})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/setup/verify", strings.NewReader(`{"code":"K7QF-2M9X"}`))
	recorder := httptest.NewRecorder()
	nilDBHandler.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusOK {
		t.Fatalf("nil db verify status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	var nilDBResponse setupVerifyResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &nilDBResponse); err != nil || nilDBResponse.Checks["database"] != "error" {
		t.Fatalf("nil db checks = %+v err=%v", nilDBResponse, err)
	}
}

func TestSetupFieldsValidationAndLogoLimits(t *testing.T) {
	env := newSetupTestEnv(t, "K7QF-2M9X", nil)
	longName := strings.Repeat("a", 81)
	hugeHeader := base64.StdEncoding.EncodeToString(setupHugePNGHeader(t))
	oversized := base64.StdEncoding.EncodeToString(make([]byte, serverconfig.MaxLogoBytes+1))
	invalidImage := base64.StdEncoding.EncodeToString([]byte("not an image"))

	cases := []struct {
		name        string
		mutate      func(map[string]any)
		field       string
		messagePart []string
	}{
		{"missing company", func(p map[string]any) { delete(p, "company") }, "company.name", nil},
		{"empty company name", func(p map[string]any) { p["company"].(map[string]any)["name"] = "   " }, "company.name", nil},
		{"long company name", func(p map[string]any) { p["company"].(map[string]any)["name"] = longName }, "company.name", nil},
		{"newline company name", func(p map[string]any) { p["company"].(map[string]any)["name"] = "Acme\nCorp" }, "company.name", nil},
		{"local timezone", func(p map[string]any) { p["company"].(map[string]any)["time_zone"] = "Local" }, "company.time_zone", nil},
		{"unknown timezone", func(p map[string]any) { p["company"].(map[string]any)["time_zone"] = "Mars/Olympus" }, "company.time_zone", nil},
		{"invalid base64 logo", func(p map[string]any) { p["company"].(map[string]any)["logo_base64"] = "%%%not-base64" }, "company.logo_base64", []string{"1 MiB", "4096 x 4096 pixels"}},
		{"non-image logo", func(p map[string]any) { p["company"].(map[string]any)["logo_base64"] = invalidImage }, "company.logo_base64", []string{"1 MiB", "4096 x 4096 pixels"}},
		{"huge dimension logo", func(p map[string]any) { p["company"].(map[string]any)["logo_base64"] = hugeHeader }, "company.logo_base64", []string{"1 MiB", "4096 x 4096 pixels"}},
		{"oversized logo", func(p map[string]any) { p["company"].(map[string]any)["logo_base64"] = oversized }, "company.logo_base64", []string{"1 MiB", "4096 x 4096 pixels"}},
		{"missing administrator", func(p map[string]any) { delete(p, "administrator") }, "administrator.username", nil},
		{"invalid username", func(p map[string]any) { p["administrator"].(map[string]any)["username"] = "bad name" }, "administrator.username", nil},
		{"reserved admin username", func(p map[string]any) { p["administrator"].(map[string]any)["username"] = " ADMIN " }, "administrator.username", nil},
		{"invalid email", func(p map[string]any) { p["administrator"].(map[string]any)["email"] = "not-an-email" }, "administrator.email", nil},
		{"short password", func(p map[string]any) { p["administrator"].(map[string]any)["password"] = "short" }, "administrator.password", nil},
		{"missing approvals", func(p map[string]any) { delete(p, "approvals") }, "approvals", nil},
		{"approvals two", func(p map[string]any) { p["approvals"] = 2 }, "approvals", nil},
		{"approvals negative", func(p map[string]any) { p["approvals"] = -1 }, "approvals", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := setupPayload("K7QF-2M9X", nil)
			tc.mutate(payload)
			rec := env.request(t, http.MethodPost, "/api/v1/setup", "", payload)
			if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if field := setupErrorField(t, rec); field != tc.field {
				t.Fatalf("details.field = %q, want %q body=%s", field, tc.field, rec.Body.String())
			}
			for _, part := range tc.messagePart {
				if !strings.Contains(rec.Body.String(), part) {
					t.Fatalf("logo error message missing %q: %s", part, rec.Body.String())
				}
			}
			if strings.Contains(rec.Body.String(), "correct-horse-battery") {
				t.Fatalf("error response leaked password: %s", rec.Body.String())
			}
		})
	}
	// Unknown fields are refused with 400 invalid_request and no details.field.
	payload := setupPayload("K7QF-2M9X", nil)
	payload["extra"] = true
	rec := env.request(t, http.MethodPost, "/api/v1/setup", "", payload)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" || setupErrorField(t, rec) != "" {
		t.Fatalf("unknown field status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(serverconfig.RepoPath(env.dataDir)); !os.IsNotExist(err) {
		t.Fatalf("failed field validation must not create server-config repository: %v", err)
	}
}

func TestSetupUserExistsConflictChecksUsernameThenEmail(t *testing.T) {
	env := newSetupTestEnv(t, "K7QF-2M9X", nil)
	ctx := context.Background()
	if _, err := env.st.CreateUser(ctx, "taken", "taken@example.com", false); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	for _, tc := range []struct {
		name     string
		username string
		email    string
		field    string
	}{
		{"username first", "taken", "taken@example.com", "administrator.username"},
		{"email conflict", "other-user", "taken@example.com", "administrator.email"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := setupPayload("K7QF-2M9X", nil)
			admin := payload["administrator"].(map[string]any)
			admin["username"] = tc.username
			admin["email"] = tc.email
			rec := env.request(t, http.MethodPost, "/api/v1/setup", "", payload)
			if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "user_exists" {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			if field := setupErrorField(t, rec); field != tc.field {
				t.Fatalf("details.field=%q want %q body=%s", field, tc.field, rec.Body.String())
			}
		})
	}
	if _, err := os.Stat(serverconfig.RepoPath(env.dataDir)); !os.IsNotExist(err) {
		t.Fatalf("user_exists failure must not create server-config commit: %v", err)
	}
	if completed, err := env.st.SetupCompleted(ctx); err != nil || completed {
		t.Fatalf("setup marker after user_exists failures: completed=%v err=%v", completed, err)
	}
	// Existing user creation endpoint also keeps admin reserved in every case.
	existingEnv := newTestEnv(t)
	for _, username := range []string{"admin", "Admin", "ADMIN"} {
		rec := existingEnv.request(t, http.MethodPost, "/api/v1/users", existingEnv.token, map[string]any{
			"username": username, "email": username + "@example.test", "password": "password-123",
		})
		if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_username" {
			t.Fatalf("create reserved username %q status=%d body=%s", username, rec.Code, rec.Body.String())
		}
	}
}

func TestSetupCodeLockoutNormalizationAndOrdering(t *testing.T) {
	env := newSetupTestEnv(t, "K7QF-2M9X", nil)
	verify := func(code string) *httptest.ResponseRecorder {
		return env.request(t, http.MethodPost, "/api/v1/setup/verify", "", map[string]any{"code": code})
	}
	completeWrongCode := func() *httptest.ResponseRecorder {
		payload := setupPayload("WRONG-CODE", nil)
		return env.request(t, http.MethodPost, "/api/v1/setup", "", payload)
	}

	// Malformed JSON and unknown fields are 400 invalid_request and do not
	// count as wrong codes.
	for i := 0; i < 5; i++ {
		rec := env.request(t, http.MethodPost, "/api/v1/setup/verify", "", "{broken")
		if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
			t.Fatalf("malformed verify status=%d body=%s", rec.Code, rec.Body.String())
		}
		rec = env.request(t, http.MethodPost, "/api/v1/setup/verify", "", map[string]any{"code": "K7QF-2M9X", "extra": true})
		if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" || setupErrorField(t, rec) != "" {
			t.Fatalf("unknown verify field status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	// Code is checked before fields on finish.
	payload := setupPayload("WRONG-CODE", nil)
	payload["company"] = map[string]any{"name": "", "time_zone": "Local"}
	rec := env.request(t, http.MethodPost, "/api/v1/setup", "", payload)
	if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "invalid_setup_code" {
		t.Fatalf("wrong code with invalid fields status=%d body=%s", rec.Code, rec.Body.String())
	}

	// A right code resets the consecutive wrong-code count.
	if rec := verify("k7qf 2m9x"); rec.Code != http.StatusOK {
		t.Fatalf("right code reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	for i := 0; i < 4; i++ {
		if rec := verify("AAAA-AAAA"); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "invalid_setup_code" {
			t.Fatalf("wrong %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := verify("k7qf 2m9x"); rec.Code != http.StatusOK {
		t.Fatalf("correct code after 4 wrong status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Counting is shared across both code requests: 3 verify + 2 setup wrong
	// codes trigger the lock; the fifth wrong code is still 403.
	for i := 0; i < 3; i++ {
		if rec := verify("BBBB-BBBB"); rec.Code != http.StatusForbidden {
			t.Fatalf("lock prep verify %d status=%d", i, rec.Code)
		}
	}
	if rec := completeWrongCode(); rec.Code != http.StatusForbidden {
		t.Fatalf("lock prep setup 1 status=%d", rec.Code)
	}
	if rec := completeWrongCode(); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "invalid_setup_code" {
		t.Fatalf("fifth wrong code status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = verify("K7QF-2M9X")
	if rec.Code != http.StatusTooManyRequests || decodeErrorCode(t, rec) != "setup_code_locked" {
		t.Fatalf("sixth try right code status=%d body=%s", rec.Code, rec.Body.String())
	}
	retryAfter, _ := setupErrorDetails(t, rec)["retry_after_seconds"].(float64)
	if retryAfter != 60 {
		t.Fatalf("retry_after_seconds = %v, want 60", retryAfter)
	}
	// Locked is checked before body parsing and no attempt extends the lock.
	rec = env.request(t, http.MethodPost, "/api/v1/setup/verify", "", "{broken")
	if rec.Code != http.StatusTooManyRequests || decodeErrorCode(t, rec) != "setup_code_locked" {
		t.Fatalf("locked malformed body status=%d body=%s", rec.Code, rec.Body.String())
	}
	env.clock.Advance(30 * time.Second)
	rec = verify("K7QF-2M9X")
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("locked at +30s status=%d body=%s", rec.Code, rec.Body.String())
	}
	retryAfter, _ = setupErrorDetails(t, rec)["retry_after_seconds"].(float64)
	if retryAfter != 30 {
		t.Fatalf("retry_after_seconds at +30s = %v, want 30", retryAfter)
	}
	env.clock.Advance(30 * time.Second)
	if rec := verify("K7QF-2M9X"); rec.Code != http.StatusOK {
		t.Fatalf("unlocked right code status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Missing/empty code counts as wrong; the lock applies server-wide.
	env2 := newSetupTestEnv(t, "K7QF-2M9X", nil)
	for i := 0; i < 5; i++ {
		rec := env2.request(t, http.MethodPost, "/api/v1/setup/verify", "", map[string]any{})
		if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "invalid_setup_code" {
			t.Fatalf("empty code %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := env2.request(t, http.MethodPost, "/api/v1/setup/verify", "", map[string]any{"code": "K7QF-2M9X"}); rec.Code != http.StatusTooManyRequests || decodeErrorCode(t, rec) != "setup_code_locked" {
		t.Fatalf("empty-code lock status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSetupBodyLimitTwoMiBOnlyForSetupComplete(t *testing.T) {
	env := newSetupTestEnv(t, "K7QF-2M9X", nil)
	large := strings.Repeat("a", (2<<20)+1)
	rec := env.request(t, http.MethodPost, "/api/v1/setup", "", large)
	if rec.Code != http.StatusRequestEntityTooLarge || decodeErrorCode(t, rec) != "request_too_large" {
		t.Fatalf("large setup body status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/setup/verify", "", large)
	if rec.Code != http.StatusRequestEntityTooLarge || decodeErrorCode(t, rec) != "request_too_large" {
		t.Fatalf("large verify body status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSetupConcurrentFinishExactlyOneSucceeds(t *testing.T) {
	env := newSetupTestEnv(t, "K7QF-2M9X", nil)
	ctx := context.Background()
	bodies := []map[string]any{
		setupPayload("K7QF-2M9X", nil),
		setupPayload("K7QF-2M9X", nil),
	}
	bodies[0]["company"].(map[string]any)["name"] = "Company One"
	bodies[0]["administrator"].(map[string]any)["username"] = "first.admin"
	bodies[0]["administrator"].(map[string]any)["email"] = "first@example.com"
	bodies[1]["company"].(map[string]any)["name"] = "Company Two"
	bodies[1]["administrator"].(map[string]any)["username"] = "second.admin"
	bodies[1]["administrator"].(map[string]any)["email"] = "second@example.com"
	start := make(chan struct{})
	records := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			records[index] = env.request(t, http.MethodPost, "/api/v1/setup", "", bodies[index])
		}(i)
	}
	close(start)
	wg.Wait()
	winners, conflicts := 0, 0
	winnerIndex := -1
	for i, rec := range records {
		switch rec.Code {
		case http.StatusCreated:
			winners++
			winnerIndex = i
		case http.StatusConflict:
			conflicts++
			if code := decodeErrorCode(t, rec); code != "setup_already_done" {
				t.Fatalf("concurrent loser code = %q body=%s", code, rec.Body.String())
			}
		default:
			t.Fatalf("concurrent finish %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if winners != 1 || conflicts != 1 {
		t.Fatalf("concurrent finishes winners=%d conflicts=%d", winners, conflicts)
	}
	var userCount int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&userCount); err != nil || userCount != 1 {
		t.Fatalf("users after concurrent finish = %d err=%v", userCount, err)
	}
	wantUsername := "first.admin"
	wantCompany := "Company One"
	if winnerIndex == 1 {
		wantUsername = "second.admin"
		wantCompany = "Company Two"
	}
	var username string
	if err := env.db.QueryRowContext(ctx, `SELECT username FROM users`).Scan(&username); err != nil || username != wantUsername {
		t.Fatalf("stored username=%q want %q err=%v", username, wantUsername, err)
	}
	settings := env.manager.Settings()
	if settings.Company == nil || settings.Company.Name != wantCompany {
		t.Fatalf("stored company=%+v want %q", settings.Company, wantCompany)
	}
	head, exists, err := gitstore.Head(ctx, serverconfig.RepoPath(env.dataDir), "main")
	if err != nil || !exists {
		t.Fatalf("server-config head=%q exists=%v err=%v", head, exists, err)
	}
	commit, err := gitstore.GetCommit(ctx, serverconfig.RepoPath(env.dataDir), head)
	if err != nil || len(commit.Parents) != 0 {
		t.Fatalf("concurrent finish must leave one root commit: %+v err=%v", commit, err)
	}
}

func TestSetupRestartCodeChangesAndNoHalfSavedState(t *testing.T) {
	env := newSetupTestEnv(t, "K7QF-2M9X", nil)
	// Failed finish leaves no server settings commit or marker.
	payload := setupPayload("K7QF-2M9X", nil)
	payload["administrator"].(map[string]any)["username"] = "bad name"
	rec := env.request(t, http.MethodPost, "/api/v1/setup", "", payload)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid finish status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(serverconfig.RepoPath(env.dataDir)); !os.IsNotExist(err) {
		t.Fatalf("failed finish created server config repository: %v", err)
	}
	// Restart generates a new code; the old code stops working and the new one completes.
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 100}))
	env.handler = env.newHandler("M2N9-X7QF", nil, logger)
	rec = env.request(t, http.MethodPost, "/api/v1/setup", "", setupPayload("K7QF-2M9X", nil))
	if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "invalid_setup_code" {
		t.Fatalf("old code after restart status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/setup", "", setupPayload("M2N9-X7QF", nil))
	if rec.Code != http.StatusCreated {
		t.Fatalf("new code after restart status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestExistingAdminCreationSetsSetupMarkerAndBlocksSetup(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	if completed, err := env.st.SetupCompleted(ctx); err != nil || completed {
		t.Fatalf("bootstrap-only fresh env marker completed=%v err=%v", completed, err)
	}
	rec := env.request(t, http.MethodPost, "/api/v1/users", env.token, map[string]any{
		"username": "alice", "email": "alice@example.test", "password": "password-123",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create normal user status=%d body=%s", rec.Code, rec.Body.String())
	}
	if completed, _ := env.st.SetupCompleted(ctx); completed {
		t.Fatal("normal user must not set setup marker")
	}
	rec = env.request(t, http.MethodPost, "/api/v1/users", env.token, map[string]any{
		"username": "root2", "email": "root2@example.test", "password": "password-123", "is_instance_admin": true,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create instance admin status=%d body=%s", rec.Code, rec.Body.String())
	}
	if completed, err := env.st.SetupCompleted(ctx); err != nil || !completed {
		t.Fatalf("instance admin creation marker completed=%v err=%v", completed, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/setup", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET setup done status=%d body=%s", rec.Code, rec.Body.String())
	}
	var state setupStateResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &state); err != nil || state.State != "done" || state.Company != nil {
		t.Fatalf("done without company state=%+v err=%v body=%s", state, err, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/setup", "", "{broken")
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "setup_already_done" {
		t.Fatalf("setup after marker status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSetupTokenWorksAndApprovalsZeroProject(t *testing.T) {
	env := newSetupTestEnv(t, "K7QF-2M9X", nil)
	payload := setupPayload("K7QF-2M9X", nil)
	payload["approvals"] = 0
	rec := env.request(t, http.MethodPost, "/api/v1/setup", "", payload)
	if rec.Code != http.StatusCreated {
		t.Fatalf("setup approvals zero status=%d body=%s", rec.Code, rec.Body.String())
	}
	var session model.UserSession
	if err := json.Unmarshal(rec.Body.Bytes(), &session); err != nil {
		t.Fatalf("decode session: %v", err)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": "zero", "name": "Zero"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project with setup session status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/zero/settings/approval", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("approval settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	var settings struct {
		Needed int `json:"needed"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &settings); err != nil || settings.Needed != 0 {
		t.Fatalf("project approval settings = %+v err=%v body=%s", settings, err, rec.Body.String())
	}
}
