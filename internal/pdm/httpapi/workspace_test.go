package httpapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"

	"parametron/internal/pdm/service"
)

func shaHexHTTP(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

type checkoutResponseHTTP struct {
	RepoID        int64  `json:"repo_id"`
	ProjectID     int64  `json:"project_id"`
	Branch        string `json:"branch"`
	BaseCommitSHA string `json:"base_commit_sha"`
	LockScope     string `json:"lock_scope"`
	LockGroupID   string `json:"lock_group_id"`
	Files         []struct {
		Path          string `json:"path"`
		SHA256        string `json:"sha256"`
		SizeBytes     int64  `json:"size_bytes"`
		BaseCommitSHA string `json:"base_commit_sha"`
		Locked        bool   `json:"locked"`
		Writable      bool   `json:"writable"`
		LockID        *int64 `json:"lock_id"`
		LockGroupID   string `json:"lock_group_id"`
		DownloadURL   string `json:"download_url"`
	} `json:"files"`
}

type checkinResponseHTTP struct {
	RepoID         int64    `json:"repo_id"`
	Branch         string   `json:"branch"`
	BaseCommitSHA  string   `json:"base_commit_sha"`
	CommitSHA      string   `json:"commit_sha"`
	RequestHash    string   `json:"request_hash"`
	IdempotencyKey string   `json:"idempotency_key"`
	ChangedPaths   []string `json:"changed_paths"`
}

type uploadTargetHTTP struct {
	SHA256         string `json:"sha256"`
	SizeBytes      int64  `json:"size_bytes"`
	UploadURL      string `json:"upload_url"`
	ExpiresAt      string `json:"expires_at"`
	AlreadyPresent bool   `json:"already_present"`
}

func rawRequest(env testEnv, method, requestURI string, body []byte) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	} else {
		reader = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, requestURI, reader)
	rec := httptest.NewRecorder()
	env.handler.ServeHTTP(rec, req)
	return rec
}

func createRepoForAPI(t *testing.T, env testEnv) int64 {
	t.Helper()
	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "customer-a", "name": "Customer A",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-a/repos", env.token, map[string]any{"slug": "part-x"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	return decodeRepository(t, rec).ID
}

func TestWorkspaceAPIFlowCheckoutUploadCheckinDownload(t *testing.T) {
	env := newTestEnv(t)
	repoID := createRepoForAPI(t, env)
	content := []byte("hello via api\n")
	digest := shaHexHTTP(content)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)

	// Checkout and checkin require bearer auth.
	rec := env.request(t, http.MethodPost, repoPath+"/checkout", "", map[string]any{"paths": []string{"docs/a.txt"}})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("checkout without auth status = %d, want 401", rec.Code)
	}

	// Upload target + presigned PUT (no bearer token).
	rec = env.request(t, http.MethodPost, repoPath+"/objects", env.token, map[string]any{
		"sha256": digest, "size_bytes": len(content),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload target status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var target uploadTargetHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &target); err != nil {
		t.Fatalf("decode target: %v", err)
	}
	if target.UploadURL == "" || target.AlreadyPresent {
		t.Fatalf("unexpected target: %+v", target)
	}
	uploadURL, err := url.Parse(target.UploadURL)
	if err != nil {
		t.Fatalf("parse upload url: %v", err)
	}
	uploadRec := rawRequest(env, http.MethodPut, uploadURL.RequestURI(), content)
	if uploadRec.Code != http.StatusOK {
		t.Fatalf("presigned PUT status = %d (body=%s)", uploadRec.Code, uploadRec.Body.String())
	}

	// First checkout locks the requested new path on the unborn branch.
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{
		"scope": "file", "paths": []string{"docs/a.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkout checkoutResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode checkout: %v", err)
	}
	if checkout.RepoID != repoID || checkout.Branch != "main" || checkout.BaseCommitSHA != "" ||
		checkout.LockScope != "file" || checkout.LockGroupID == "" || len(checkout.Files) != 0 {
		t.Fatalf("unexpected checkout: %+v", checkout)
	}

	// Checkin add.
	rec = env.request(t, http.MethodPost, repoPath+"/checkin", env.token, map[string]any{
		"base_commit_sha": "", "idempotency_key": "api-intent-1",
		"changes": []map[string]any{{"path": "docs/a.txt", "action": "add", "sha256": digest}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkin status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkin checkinResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkin); err != nil {
		t.Fatalf("decode checkin: %v", err)
	}
	if len(checkin.CommitSHA) != 40 || checkin.BaseCommitSHA != "" || checkin.IdempotencyKey != "api-intent-1" ||
		checkin.RequestHash == "" || len(checkin.ChangedPaths) != 1 || checkin.ChangedPaths[0] != "docs/a.txt" {
		t.Fatalf("unexpected checkin: %+v", checkin)
	}

	// Re-checkout same path conflicts while the lock is still held.
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{
		"paths": []string{"docs/a.txt"},
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("locked checkout status = %d, want 409", rec.Code)
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error: %v", err)
	}
	if envelope.Error.Code != "lock_conflict" || envelope.Error.Details["path"] != "docs/a.txt" {
		t.Fatalf("lock conflict error = %+v", envelope.Error)
	}

	// Release the lock group through the API.
	rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+checkout.LockGroupID, env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("release status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var released service.LockReleaseResult
	if err := json.Unmarshal(rec.Body.Bytes(), &released); err != nil || len(released.ReleasedPaths) != 1 {
		t.Fatalf("release result = %+v, %v", released, err)
	}

	// Checkout again from the committed tree and download through presigned URL.
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{
		"paths": []string{"docs/a.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("second checkout status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	checkout = checkoutResponseHTTP{}
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode second checkout: %v", err)
	}
	if checkout.BaseCommitSHA != checkin.CommitSHA || len(checkout.Files) != 1 {
		t.Fatalf("unexpected second checkout: %+v", checkout)
	}
	file := checkout.Files[0]
	if file.Path != "docs/a.txt" || file.SHA256 != digest || file.SizeBytes != int64(len(content)) ||
		file.BaseCommitSHA != checkin.CommitSHA || !file.Locked || !file.Writable || file.LockID == nil ||
		file.LockGroupID != checkout.LockGroupID || file.DownloadURL == "" {
		t.Fatalf("unexpected checkout file: %+v", file)
	}
	downloadURL, err := url.Parse(file.DownloadURL)
	if err != nil {
		t.Fatalf("parse download url: %v", err)
	}
	downloadRec := rawRequest(env, http.MethodGet, downloadURL.RequestURI(), nil)
	if downloadRec.Code != http.StatusOK || !bytes.Equal(downloadRec.Body.Bytes(), content) {
		t.Fatalf("presigned GET status=%d body=%q", downloadRec.Code, downloadRec.Body.String())
	}

	// Tampered signature is rejected.
	tampered := rawRequest(env, http.MethodGet, downloadURL.RequestURI()+"00", nil)
	if tampered.Code != http.StatusForbidden {
		t.Fatalf("tampered download status = %d, want 403", tampered.Code)
	}
	var tamperedEnvelope errorEnvelope
	if err := json.Unmarshal(tampered.Body.Bytes(), &tamperedEnvelope); err != nil ||
		tamperedEnvelope.Error.Code != "invalid_presigned_url" {
		t.Fatalf("tampered error = %+v, %v", tamperedEnvelope.Error, err)
	}

	// Invalid repository path id.
	rec = env.request(t, http.MethodPost, "/api/v1/repos/not-a-number/checkout", env.token, map[string]any{"paths": []string{"a.txt"}})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("invalid repo id status = %d, want 404", rec.Code)
	}
}

func TestWorkspaceAPIRejectsUnauthenticatedRequestsAndWrongMethods(t *testing.T) {
	env := newTestEnv(t)
	createRepoForAPI(t, env)
	rec := env.request(t, http.MethodPost, "/api/v1/repos/1/checkin", "", map[string]any{})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("checkin without auth status = %d, want 401", rec.Code)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/repos/1/objects", "", map[string]any{})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("objects without auth status = %d, want 401", rec.Code)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/repos/1/checkout", env.token, nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET checkout status = %d, want 405", rec.Code)
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/repos/1/locks/group", env.token, map[string]any{})
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PATCH locks status = %d, want 405", rec.Code)
	}
}
