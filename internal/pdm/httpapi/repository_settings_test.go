package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"parametron/internal/pdm/serverconfig"
)

func TestRepositorySettingsHTTPDefaultsPatchAdminOnlyAndFileTooLarge(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 0
	if err := env.service.SaveServerSettings(ctx, env.user, settings, nil); err != nil {
		t.Fatalf("SaveServerSettings: %v", err)
	}

	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "work", "name": "Work", "visibility": "internal",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/work/repos", env.token, map[string]any{"slug": "part-x"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	var rawRepo map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rawRepo); err != nil {
		t.Fatalf("decode repo map: %v", err)
	}
	if rawRepo["visibility"] != "internal" || rawRepo["visibility_follows_project"] != true ||
		rawRepo["max_file_bytes"] != float64(serverconfig.DefaultMaxFileMB*serverconfig.BytesPerMB) ||
		rawRepo["delete_merged_branch"] != true {
		t.Fatalf("created repo fields = %+v", rawRepo)
	}
	repoID := int64(rawRepo["id"].(float64))
	repoBase := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)

	rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/repos/part-x", env.token, map[string]any{
		"visibility_follows_project": false,
		"max_file_bytes":             10,
		"delete_merged_branch":       false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch repo settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rawRepo); err != nil {
		t.Fatalf("decode patched repo: %v", err)
	}
	if rawRepo["visibility_follows_project"] != false || rawRepo["max_file_bytes"] != float64(10) ||
		rawRepo["delete_merged_branch"] != false {
		t.Fatalf("patched repo fields = %+v", rawRepo)
	}

	rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/repos/part-x", env.token, map[string]any{
		"visibility":                 "private",
		"visibility_follows_project": true,
	})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("visibility+follows status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/repos/part-x", env.token, map[string]any{
		"max_file_bytes": nil,
	})
	if rec.Code != http.StatusOK || !bytes.Contains(rec.Body.Bytes(), []byte(`"max_file_bytes":null`)) {
		t.Fatalf("clear max_file_bytes status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/projects/work/repos/part-x", env.token, map[string]any{
		"max_file_bytes": 10,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("restore max_file_bytes status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Admin-only fields refuse a non-admin project owner/manager.
	createUserViaHTTP(t, env, "manager", "manager")
	managerSession := loginViaHTTP(t, env, "manager")
	rec = env.request(t, http.MethodPost, "/api/v1/projects", managerSession.Token, map[string]any{
		"slug": "managed", "name": "Managed", "visibility": "private",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("manager create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/managed/repos", managerSession.Token, map[string]any{"slug": "r1"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("manager create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/projects/managed/repos/r1", managerSession.Token, map[string]any{
		"delete_merged_branch": false,
	})
	if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("non-admin repo setting patch status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Upload target refuses above-limit files before upload starts with the Studio contract.
	above := []byte("12345678901")
	digest := shaHexHTTP(above)
	rec = env.request(t, http.MethodPost, repoBase+"/objects", env.token, map[string]any{
		"sha256": digest, "size_bytes": len(above),
	})
	if rec.Code != http.StatusRequestEntityTooLarge || decodeErrorCode(t, rec) != "file_too_large" {
		t.Fatalf("upload target above limit status=%d body=%s", rec.Code, rec.Body.String())
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode 413 envelope: %v", err)
	}
	if envelope.Error.Details["path"] != "" || envelope.Error.Details["size_bytes"] != float64(len(above)) ||
		envelope.Error.Details["limit_bytes"] != float64(10) {
		t.Fatalf("file_too_large details = %+v", envelope.Error.Details)
	}
	at := []byte("1234567890")
	rec = env.request(t, http.MethodPost, repoBase+"/objects", env.token, map[string]any{
		"sha256": shaHexHTTP(at), "size_bytes": len(at),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload target at limit status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Check-in above the limit is refused with 413 before any commit.
	if _, err := env.objects.Put(ctx, digest, bytes.NewReader(above)); err != nil {
		t.Fatalf("seed direct object: %v", err)
	}
	rec = env.request(t, http.MethodPost, repoBase+"/checkout", env.token, map[string]any{"paths": []string{"docs/above.txt"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	var checkout checkoutResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode checkout: %v", err)
	}
	rec = env.request(t, http.MethodPost, repoBase+"/checkin", env.token, map[string]any{
		"base_commit_sha": checkout.BaseCommitSHA, "idempotency_key": "http-file-too-large",
		"changes": []map[string]any{{"path": "docs/above.txt", "action": "add", "sha256": digest}},
	})
	if rec.Code != http.StatusRequestEntityTooLarge || decodeErrorCode(t, rec) != "file_too_large" {
		t.Fatalf("checkin above limit status=%d body=%s", rec.Code, rec.Body.String())
	}
	envelope = errorEnvelope{}
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode checkin 413: %v", err)
	}
	if envelope.Error.Details["path"] != "docs/above.txt" ||
		envelope.Error.Details["size_bytes"] != float64(len(above)) ||
		envelope.Error.Details["limit_bytes"] != float64(10) {
		t.Fatalf("checkin file_too_large details = %+v", envelope.Error.Details)
	}
}
