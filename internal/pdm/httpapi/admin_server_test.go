package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
)

type fakeServerEmailTransport struct {
	mu   sync.Mutex
	err  error
	sent []service.EmailMessage
}

func (f *fakeServerEmailTransport) Send(ctx context.Context, message service.EmailMessage) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, message)
	return f.err
}

type blockingHTTPEmailTransport struct {
	started chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingHTTPEmailTransport) Send(ctx context.Context, message service.EmailMessage) error {
	b.once.Do(func() { close(b.started) })
	select {
	case <-b.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestAdminServerHTTPStatusContractAuthAndBuildInfo(t *testing.T) {
	originalVersion, originalCommit, originalBuiltAt := Version, Commit, BuiltAt
	t.Cleanup(func() { Version, Commit, BuiltAt = originalVersion, originalCommit, originalBuiltAt })
	Version, Commit, BuiltAt = "1.2.3", "abcdef1", "2027-01-01T00:00:00Z"

	env := newTestEnv(t)
	createUserViaHTTP(t, env, "manager", "manager")
	managerSession := loginViaHTTP(t, env, "manager")

	if rec := env.request(t, http.MethodGet, "/api/v1/admin/server", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated admin server status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/server", managerSession.Token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin admin server status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := env.request(t, http.MethodGet, "/api/v1/admin/server", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin server status=%d body=%s", rec.Code, rec.Body.String())
	}
	var status model.AdminServerStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode admin server status: %v", err)
	}
	if status.Version != "1.2.3" || status.Commit != "abcdef1" || status.BuiltAt != "2027-01-01T00:00:00Z" {
		t.Fatalf("build info = %+v", status)
	}
	if _, err := time.Parse(time.RFC3339Nano, status.StartedAt); err != nil {
		t.Fatalf("started_at = %q: %v", status.StartedAt, err)
	}
	if status.Database.Status != "working" || status.Database.Type != "sqlite" || status.Database.SizeBytes < 0 {
		t.Fatalf("database status = %+v", status.Database)
	}
	if status.Storage.Status != "not_checked" || status.Storage.Type != "local" ||
		status.Storage.Address != nil || status.Storage.Bucket != nil || status.Storage.AccessKeySet ||
		status.Storage.UsedBytes != 0 || status.Storage.CheckedAt != nil || status.Storage.Error != nil {
		t.Fatalf("storage status = %+v", status.Storage)
	}
	if status.Email.Status != "not_set_up" || status.Email.Host != "" || status.Email.Port != 0 ||
		status.Email.Encryption != "none" || status.Email.From != "" ||
		status.Email.UsernameSet || status.Email.PasswordSet || status.Email.LastSentAt != nil ||
		status.Email.CheckedAt != nil || status.Email.Error != nil {
		t.Fatalf("email status = %+v", status.Email)
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode raw status: %v", err)
	}
	storageRaw := raw["storage"].(map[string]any)
	if _, ok := storageRaw["address"]; !ok || storageRaw["address"] != nil {
		t.Fatalf("storage address should be explicit null: %+v", storageRaw)
	}
	if _, ok := storageRaw["bucket"]; !ok || storageRaw["bucket"] != nil {
		t.Fatalf("storage bucket should be explicit null: %+v", storageRaw)
	}
	emailRaw := raw["email"].(map[string]any)
	for _, key := range []string{"last_sent_at", "checked_at", "error"} {
		if _, ok := emailRaw[key]; !ok || emailRaw[key] != nil {
			t.Fatalf("email %s should be explicit null: %+v", key, emailRaw)
		}
	}
}

func TestAdminServerHTTPStorageTestAuditAndNoStoredObject(t *testing.T) {
	env := newTestEnv(t)
	createUserViaHTTP(t, env, "manager", "manager")
	managerSession := loginViaHTTP(t, env, "manager")
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/server/storage/test", managerSession.Token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin storage test status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := env.request(t, http.MethodPost, "/api/v1/admin/server/storage/test", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("storage test status=%d body=%s", rec.Code, rec.Body.String())
	}
	var result model.AdminServerTestResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatalf("decode storage test result: %v", err)
	}
	if !result.OK || result.DurationMS == nil || result.Error != nil {
		t.Fatalf("storage test result = %+v", result)
	}
	statusRec := env.request(t, http.MethodGet, "/api/v1/admin/server", env.token, nil)
	var status model.AdminServerStatus
	if err := json.Unmarshal(statusRec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if status.Storage.Status != "working" || status.Storage.CheckedAt == nil || status.Storage.Error != nil || status.Storage.UsedBytes != 0 {
		t.Fatalf("storage after test = %+v", status.Storage)
	}
	listed, err := env.objects.List(context.Background())
	if err != nil || len(listed) != 0 {
		t.Fatalf("storage test object listed = %+v err=%v", listed, err)
	}
	var lfsCount, reservationCount int
	if err := env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM lfs_objects`).Scan(&lfsCount); err != nil || lfsCount != 0 {
		t.Fatalf("lfs_objects count=%d err=%v, want 0", lfsCount, err)
	}
	if err := env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM storage_quota_reservations`).Scan(&reservationCount); err != nil || reservationCount != 0 {
		t.Fatalf("quota reservations=%d err=%v, want 0", reservationCount, err)
	}
	var actorID int64
	var metadata string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT actor_id, metadata_json FROM audit_events WHERE action = 'server.storage_tested' ORDER BY id DESC LIMIT 1`,
	).Scan(&actorID, &metadata); err != nil || actorID != env.user.ID || !strings.Contains(metadata, `"ok":true`) {
		t.Fatalf("storage test audit actor=%d metadata=%s err=%v", actorID, metadata, err)
	}
}

func TestAdminServerHTTPEmailTestStatusesConflictsAndSecretScan(t *testing.T) {
	env := newTestEnv(t)
	createUserViaHTTP(t, env, "manager", "manager")
	managerSession := loginViaHTTP(t, env, "manager")

	rec := env.request(t, http.MethodPost, "/api/v1/admin/server/email/test", env.token, map[string]any{"to": "to@example.test"})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "email_not_set_up" {
		t.Fatalf("email test not configured status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/server/email/test", managerSession.Token, map[string]any{"to": "to@example.test"}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin email test status=%d body=%s", rec.Code, rec.Body.String())
	}

	secret := "server-smtp-password-never-leak"
	env.service.ConfigureServerEmail(service.ServerEmailConfig{
		Host: "smtp.example.test", Port: 587, From: "pdm@example.test",
		Username: "pdm", Password: secret, UseTLS: true,
	})
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/server/email/test", env.token, map[string]any{"to": "not-an-email"}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("invalid to status=%d body=%s", rec.Code, rec.Body.String())
	}
	transport := &fakeServerEmailTransport{}
	env.service.SetNotificationEmailTransport(transport)
	var logBuffer bytes.Buffer
	env.handler = configuredHandler(env, func(cfg *Config) {
		cfg.Logger = slog.New(slog.NewJSONHandler(&logBuffer, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})

	rec = env.request(t, http.MethodPost, "/api/v1/admin/server/email/test", env.token, map[string]any{"to": "to@example.test"})
	if rec.Code != http.StatusOK {
		t.Fatalf("email test success status=%d body=%s", rec.Code, rec.Body.String())
	}
	var result model.AdminServerTestResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || !result.OK || result.DurationMS == nil || result.Error != nil {
		t.Fatalf("email test result=%+v err=%v", result, err)
	}
	transport.mu.Lock()
	if len(transport.sent) != 1 || transport.sent[0].To != "to@example.test" || transport.sent[0].Password != secret {
		t.Fatalf("sent messages = %+v", transport.sent)
	}
	transport.mu.Unlock()
	statusRec := env.request(t, http.MethodGet, "/api/v1/admin/server", env.token, nil)
	var status model.AdminServerStatus
	if err := json.Unmarshal(statusRec.Body.Bytes(), &status); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if status.Email.Status != "working" || status.Email.Host != "smtp.example.test" || status.Email.Port != 587 ||
		status.Email.Encryption != "starttls" || status.Email.From != "pdm@example.test" ||
		!status.Email.UsernameSet || !status.Email.PasswordSet ||
		status.Email.LastSentAt == nil || status.Email.CheckedAt == nil || status.Email.Error != nil {
		t.Fatalf("email after test = %+v", status.Email)
	}
	if strings.Contains(statusRec.Body.String(), secret) {
		t.Fatal("admin server response leaked configured secret")
	}

	// Failure with secret-containing raw error must be sanitized everywhere.
	transport.mu.Lock()
	transport.err = errors.New("smtp failed with " + secret + " server-text")
	transport.mu.Unlock()
	rec = env.request(t, http.MethodPost, "/api/v1/admin/server/email/test", env.token, map[string]any{"to": "to@example.test"})
	if rec.Code != http.StatusOK {
		t.Fatalf("email test failure status=%d body=%s", rec.Code, rec.Body.String())
	}
	result = model.AdminServerTestResult{}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.OK || result.Error == nil || result.DurationMS != nil {
		t.Fatalf("email test failure result=%+v err=%v", result, err)
	}
	if strings.Contains(rec.Body.String(), secret) || strings.Contains(rec.Body.String(), "server-text") {
		t.Fatalf("email failure response leaked secret/server text: %s", rec.Body.String())
	}
	statusRec = env.request(t, http.MethodGet, "/api/v1/admin/server", env.token, nil)
	if strings.Contains(statusRec.Body.String(), secret) || strings.Contains(statusRec.Body.String(), "server-text") {
		t.Fatalf("admin server failure status leaked secret/server text: %s", statusRec.Body.String())
	}
	if strings.Contains(logBuffer.String(), secret) || strings.Contains(logBuffer.String(), "server-text") {
		t.Fatalf("access log leaked secret/server text: %s", logBuffer.String())
	}
	var auditBlob string
	rows, err := env.db.QueryContext(context.Background(), `SELECT metadata_json FROM audit_events`)
	if err != nil {
		t.Fatalf("query audit events: %v", err)
	}
	for rows.Next() {
		var metadata string
		if err := rows.Scan(&metadata); err != nil {
			t.Fatalf("scan audit metadata: %v", err)
		}
		auditBlob += metadata
	}
	rows.Close()
	if strings.Contains(auditBlob, secret) || strings.Contains(auditBlob, "server-text") {
		t.Fatalf("audit metadata leaked secret/server text: %s", auditBlob)
	}

	// Concurrent same-kind tests return 409 test_running.
	blocking := &blockingHTTPEmailTransport{started: make(chan struct{}), release: make(chan struct{})}
	env.service.SetNotificationEmailTransport(blocking)
	done := make(chan *httpRecorderResult, 1)
	go func() {
		rec := env.request(t, http.MethodPost, "/api/v1/admin/server/email/test", env.token, map[string]any{"to": "to@example.test"})
		done <- &httpRecorderResult{code: rec.Code, body: rec.Body.String()}
	}()
	select {
	case <-blocking.started:
	case <-time.After(time.Second):
		t.Fatal("blocking email test did not start")
	}
	rec = env.request(t, http.MethodPost, "/api/v1/admin/server/email/test", env.token, map[string]any{"to": "to@example.test"})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "test_running" {
		t.Fatalf("concurrent email test status=%d body=%s", rec.Code, rec.Body.String())
	}
	close(blocking.release)
	first := <-done
	if first.code != http.StatusOK || !strings.Contains(first.body, `"ok":true`) {
		t.Fatalf("first concurrent email test status=%d body=%s", first.code, first.body)
	}
}

func TestAdminServerStorageCheckLeavesSameContentUserFileAndBackupWorks(t *testing.T) {
	ctx := context.Background()
	env := newTestEnv(t)
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 0
	if err := env.service.SaveServerSettings(ctx, env.user, settings, nil); err != nil {
		t.Fatalf("SaveServerSettings: %v", err)
	}
	repoID := createRepoForAPI(t, env)
	content := []byte(objstore.ServerStorageTestContent)
	seedHTTPMainCommit(t, env, repoID, "docs/same.txt", "same-content-seed", content)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)

	download := func() {
		t.Helper()
		rec := env.request(t, http.MethodGet, repoPath+"/file-download?path=docs/same.txt", env.token, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("file download target status=%d body=%s", rec.Code, rec.Body.String())
		}
		var target model.RepoFileDownloadTarget
		if err := json.Unmarshal(rec.Body.Bytes(), &target); err != nil {
			t.Fatalf("decode download target: %v", err)
		}
		parsed, err := url.Parse(target.DownloadURL)
		if err != nil {
			t.Fatalf("parse download URL: %v", err)
		}
		contentRec := rawRequest(env, http.MethodGet, parsed.RequestURI(), nil)
		if contentRec.Code != http.StatusOK || !bytes.Equal(contentRec.Body.Bytes(), content) {
			t.Fatalf("file download status=%d body=%q", contentRec.Code, contentRec.Body.String())
		}
	}
	download()

	rec := env.request(t, http.MethodPost, "/api/v1/admin/server/storage/test", env.token, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"ok":true`) {
		t.Fatalf("storage test status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := env.service.CheckServerStorage(ctx); err != nil {
		t.Fatalf("CheckServerStorage: %v", err)
	}
	download()

	backupDir := filepath.Join(t.TempDir(), "backup")
	result, err := backup.Create(ctx, backup.CreateOptions{DataDir: env.dataDir, BackupDir: backupDir})
	if err != nil {
		t.Fatalf("backup create after same-content storage check: %v", err)
	}
	digest := shaHexHTTP(content)
	found := false
	for _, object := range result.Manifest.Objects {
		if object.SHA256 == digest {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("backup manifest missing user object %s: %+v", digest, result.Manifest.Objects)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("backup verify: %v", err)
	}
}
