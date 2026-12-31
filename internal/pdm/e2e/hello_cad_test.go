package e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/httpapi"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/policy"
	"parametron/internal/pdm/runner"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

const (
	bootstrapToken = "e2e-bootstrap-token"
	runnerToken    = "e2e-runner-token"
	projectSlug    = "hello-cad-project"
	repoSlug       = "hello-cad"
	dslPath        = "hello-cad.dsl"
)

var (
	engineOnce sync.Once
	enginePath string
	engineErr  error
)

func moduleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve test caller")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above test file")
		}
		dir = parent
	}
}

func fixtureDir(t *testing.T) string {
	t.Helper()
	return filepath.Join(moduleRoot(t), "testdata", "hello-cad")
}

func engineBinary(t *testing.T) string {
	t.Helper()
	if bin := strings.TrimSpace(os.Getenv("PARAMETRON_ENGINE_BIN")); bin != "" {
		info, err := os.Stat(bin)
		if err != nil || info.IsDir() {
			t.Fatalf("PARAMETRON_ENGINE_BIN=%q is not an executable file", bin)
		}
		return bin
	}
	engineRepo := strings.TrimSpace(os.Getenv("PARAMETRON_ENGINE_REPO"))
	if engineRepo == "" {
		candidate := filepath.Join(filepath.Dir(moduleRoot(t)), "parametron-engine")
		if _, err := os.Stat(filepath.Join(candidate, "go.mod")); err == nil {
			engineRepo = candidate
		}
	}
	if engineRepo == "" {
		t.Fatal("Hello CAD E2E requires the Engine CLI: set PARAMETRON_ENGINE_BIN to a parametron binary, set PARAMETRON_ENGINE_REPO to a parametron-engine checkout, or place parametron-engine next to parametron-pdm")
	}
	engineOnce.Do(func() {
		dir, err := os.MkdirTemp("", "pdm-e2e-engine-*")
		if err != nil {
			engineErr = err
			return
		}
		binary := filepath.Join(dir, "parametron")
		command := exec.Command("go", "build", "-o", binary, "./cmd/parametron")
		command.Dir = engineRepo
		output, err := command.CombinedOutput()
		if err != nil {
			engineErr = fmt.Errorf("build Engine CLI from %s: %w: %s", engineRepo, err, strings.TrimSpace(string(output)))
			return
		}
		enginePath = binary
	})
	if engineErr != nil {
		t.Fatalf("Engine CLI unavailable: %v", engineErr)
	}
	return enginePath
}

func configureRuntime(t *testing.T) {
	t.Helper()
	if os.Getenv("PARAMETRON_HELLO_CAD_REAL_FREECAD") == "1" {
		runtimeBin := strings.TrimSpace(os.Getenv("PARAMETRON_FREECAD_RUNTIME"))
		if runtimeBin == "" {
			t.Fatal("PARAMETRON_HELLO_CAD_REAL_FREECAD=1 requires PARAMETRON_FREECAD_RUNTIME to a parametron-freecad wrapper")
		}
		t.Setenv("PARAMETRON_FREECAD_RUNTIME", runtimeBin)
		return
	}
	t.Setenv("PARAMETRON_FREECAD_RUNTIME", filepath.Join(fixtureDir(t), "controlled-runtime.py"))
}

func useControlledRuntimeMode(t *testing.T, mode string) {
	t.Helper()
	script := fmt.Sprintf("#!/bin/sh\nPARAMETRON_CAD_PROOF_MODE=%q exec %q \"$@\"\n", mode, filepath.Join(fixtureDir(t), "controlled-runtime.py"))
	wrapper := filepath.Join(t.TempDir(), "controlled-runtime-wrapper")
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write controlled runtime wrapper: %v", err)
	}
	t.Setenv("PARAMETRON_FREECAD_RUNTIME", wrapper)
}

type harness struct {
	server  *httptest.Server
	db      *storage.DB
	service *service.Service
	store   *store.Store
	objects *objstore.Local
	dataDir string
	user    model.User
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dataDir := t.TempDir()
	db, err := storage.Open(filepath.Join(dataDir, "pdm.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	st := store.New(db)
	user, err := st.EnsureBootstrapUser(context.Background(), "admin", "admin@parametron.local")
	if err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	objects := objstore.NewLocal(filepath.Join(dataDir, "objects"))
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	svc := service.New(st, filepath.Join(dataDir, "git"), objects, presigner)
	handler := httpapi.NewHandler(httpapi.Config{
		DB: db, Service: svc, BootstrapToken: bootstrapToken, RunnerToken: runnerToken, BootstrapUser: user,
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return &harness{server: server, db: db, service: svc, store: st, objects: objects, dataDir: dataDir, user: user}
}

type apiResponse struct {
	status int
	body   []byte
	header http.Header
}

func (h *harness) do(t *testing.T, method, path, token string, body any) apiResponse {
	t.Helper()
	var reader io.Reader
	switch payload := body.(type) {
	case nil:
	case []byte:
		reader = bytes.NewReader(payload)
	case string:
		reader = strings.NewReader(payload)
	default:
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}
	target := path
	if !strings.HasPrefix(target, "http://") && !strings.HasPrefix(target, "https://") {
		target = h.server.URL + path
	}
	request, err := http.NewRequestWithContext(context.Background(), method, target, reader)
	if err != nil {
		t.Fatalf("build request %s %s: %v", method, path, err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := h.server.Client().Do(request)
	if err != nil {
		t.Fatalf("request %s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read response %s %s: %v", method, path, err)
	}
	return apiResponse{status: response.StatusCode, body: data, header: response.Header}
}

func (r apiResponse) expect(t *testing.T, status int, context string) []byte {
	t.Helper()
	if r.status != status {
		t.Fatalf("%s: status=%d want %d body=%s", context, r.status, status, string(r.body))
	}
	return r.body
}

type errorDetail struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details"`
}

func (r apiResponse) errorDetail(t *testing.T) errorDetail {
	t.Helper()
	var envelope struct {
		Error errorDetail `json:"error"`
	}
	if err := json.Unmarshal(r.body, &envelope); err != nil {
		t.Fatalf("decode error envelope: %v (body=%s)", err, string(r.body))
	}
	return envelope.Error
}

func shaHex(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func (h *harness) uploadObject(t *testing.T, repoID int64, content []byte) string {
	t.Helper()
	digest := shaHex(content)
	body := h.do(t, http.MethodPost, fmt.Sprintf("/api/v1/repos/%d/objects", repoID), bootstrapToken, map[string]any{
		"sha256": digest, "size_bytes": len(content),
	})
	body.expect(t, http.StatusOK, "upload target")
	var target struct {
		UploadURL string `json:"upload_url"`
	}
	if err := json.Unmarshal(body.body, &target); err != nil {
		t.Fatalf("decode upload target: %v", err)
	}
	parsed, err := url.Parse(target.UploadURL)
	if err != nil {
		t.Fatalf("parse upload url: %v", err)
	}
	put := h.do(t, http.MethodPut, parsed.RequestURI(), "", content)
	put.expect(t, http.StatusOK, "presigned upload")
	return digest
}

type checkoutFileHTTP struct {
	Path          string `json:"path"`
	SHA256        string `json:"sha256"`
	SizeBytes     int64  `json:"size_bytes"`
	BaseCommitSHA string `json:"base_commit_sha"`
	Locked        bool   `json:"locked"`
	Writable      bool   `json:"writable"`
	LockID        *int64 `json:"lock_id"`
	LockGroupID   string `json:"lock_group_id"`
	DownloadURL   string `json:"download_url"`
}

type checkoutHTTP struct {
	RepoID        int64              `json:"repo_id"`
	ProjectID     int64              `json:"project_id"`
	Branch        string             `json:"branch"`
	BaseCommitSHA string             `json:"base_commit_sha"`
	LockScope     string             `json:"lock_scope"`
	LockGroupID   string             `json:"lock_group_id"`
	Files         []checkoutFileHTTP `json:"files"`
}

type checkinHTTP struct {
	RepoID         int64    `json:"repo_id"`
	Branch         string   `json:"branch"`
	BaseCommitSHA  string   `json:"base_commit_sha"`
	CommitSHA      string   `json:"commit_sha"`
	RequestHash    string   `json:"request_hash"`
	IdempotencyKey string   `json:"idempotency_key"`
	ChangedPaths   []string `json:"changed_paths"`
}

func (h *harness) checkout(t *testing.T, repoID int64, paths ...string) checkoutHTTP {
	t.Helper()
	if len(paths) == 0 {
		t.Fatal("checkout requires paths")
	}
	body := h.do(t, http.MethodPost, fmt.Sprintf("/api/v1/repos/%d/checkout", repoID), bootstrapToken, map[string]any{
		"scope": "file", "paths": paths,
	})
	body.expect(t, http.StatusOK, "checkout")
	var result checkoutHTTP
	if err := json.Unmarshal(body.body, &result); err != nil {
		t.Fatalf("decode checkout: %v", err)
	}
	return result
}

func (h *harness) checkin(t *testing.T, repoID int64, base, key string, changes []map[string]any) checkinHTTP {
	t.Helper()
	body := h.do(t, http.MethodPost, fmt.Sprintf("/api/v1/repos/%d/checkin", repoID), bootstrapToken, map[string]any{
		"base_commit_sha": base, "idempotency_key": key, "changes": changes,
	})
	body.expect(t, http.StatusOK, "checkin "+key)
	var result checkinHTTP
	if err := json.Unmarshal(body.body, &result); err != nil {
		t.Fatalf("decode checkin: %v", err)
	}
	return result
}

func (h *harness) releaseLocks(t *testing.T, repoID int64, group string) {
	t.Helper()
	body := h.do(t, http.MethodDelete, fmt.Sprintf("/api/v1/repos/%d/locks/%s", repoID, group), bootstrapToken, nil)
	body.expect(t, http.StatusOK, "release lock group")
}

func (h *harness) createProjectAndRepo(t *testing.T) int64 {
	t.Helper()
	body := h.do(t, http.MethodPost, "/api/v1/projects", bootstrapToken, map[string]any{
		"slug": projectSlug, "name": "Hello CAD Project",
	})
	body.expect(t, http.StatusCreated, "create project")
	body = h.do(t, http.MethodPost, fmt.Sprintf("/api/v1/projects/%s/repos", projectSlug), bootstrapToken, map[string]any{
		"slug": repoSlug,
	})
	body.expect(t, http.StatusCreated, "create repository")
	var repo model.Repository
	if err := json.Unmarshal(body.body, &repo); err != nil {
		t.Fatalf("decode repository: %v", err)
	}
	return repo.ID
}

func readFixtureFiles(t *testing.T) map[string][]byte {
	t.Helper()
	dir := fixtureDir(t)
	files := make(map[string][]byte)
	for _, relative := range []string{"prm.project.json", dslPath, "tables/fasteners.json", "input/box.FCStd"} {
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(relative)))
		if err != nil {
			t.Fatalf("read fixture %s: %v", relative, err)
		}
		files[relative] = data
	}
	return files
}

func sortedPaths(files map[string][]byte) []string {
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	return paths
}

type engineReportArtifact struct {
	ProductID      string `json:"productId"`
	Type           string `json:"type"`
	Filename       string `json:"filename"`
	Path           string `json:"path"`
	ChecksumSHA256 string `json:"checksumSHA256"`
	SizeBytes      int64  `json:"sizeBytes"`
}

type engineReport struct {
	SchemaVersion string `json:"schemaVersion"`
	Status        string `json:"status"`
	PlanHash      string `json:"planHash"`
	DSLHash       string `json:"dslHash"`
	Jobs          []struct {
		JobID      string `json:"jobId"`
		ProductKey string `json:"productKey"`
	} `json:"jobs"`
	Artifacts []engineReportArtifact `json:"artifacts"`
}

type recordPackageManifest struct {
	SchemaVersion string `json:"schemaVersion"`
	PackageKey    string `json:"packageKey"`
	Records       []struct {
		Family       string `json:"family"`
		RecordKey    string `json:"recordKey"`
		IdentityID   string `json:"identityId"`
		ContractPath string `json:"contractPath"`
	} `json:"records"`
}

func runRunnerOnce(t *testing.T, h *harness, engine, workDir string) {
	t.Helper()
	cfg := runner.Config{
		PDMURL: h.server.URL, Token: runnerToken, Name: "hello-cad-runner", OS: "linux",
		EngineVersion: "dev", Adapters: []string{"freecad"}, LicenseSlots: 1, Scope: "global",
		EngineBin: engine, WorkDir: workDir,
		PollInterval: 20 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond,
		JobTimeout: 90 * time.Second, Once: true,
	}
	if err := runner.NewWorker(cfg).Run(context.Background()); err != nil {
		t.Fatalf("runner run: %v", err)
	}
}

func (h *harness) triggerJob(t *testing.T, repoID int64, commitSHA string) model.Job {
	t.Helper()
	body := h.do(t, http.MethodPost, fmt.Sprintf("/api/v1/repos/%d/jobs", repoID), bootstrapToken, map[string]any{
		"commit_sha": commitSHA, "required_engine_version": "dev", "required_adapters": []string{"freecad"},
	})
	body.expect(t, http.StatusCreated, "trigger job")
	var job model.Job
	if err := json.Unmarshal(body.body, &job); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	if job.Status != model.JobQueued || job.CommitSHA != commitSHA {
		t.Fatalf("unexpected queued job: %+v", job)
	}
	return job
}

func (h *harness) getJob(t *testing.T, jobID int64) model.Job {
	t.Helper()
	body := h.do(t, http.MethodGet, fmt.Sprintf("/api/v1/jobs/%d", jobID), bootstrapToken, nil)
	body.expect(t, http.StatusOK, "get job")
	var job model.Job
	if err := json.Unmarshal(body.body, &job); err != nil {
		t.Fatalf("decode job: %v", err)
	}
	return job
}

func (h *harness) getAuditEvents(t *testing.T, action string) []model.AuditEvent {
	t.Helper()
	path := fmt.Sprintf("/api/v1/projects/%s/audit-events", projectSlug)
	if action != "" {
		path += "?action=" + url.QueryEscape(action)
	}
	body := h.do(t, http.MethodGet, path, bootstrapToken, nil)
	body.expect(t, http.StatusOK, "audit events")
	var response struct {
		Events []model.AuditEvent `json:"events"`
	}
	if err := json.Unmarshal(body.body, &response); err != nil {
		t.Fatalf("decode audit events: %v", err)
	}
	return response.Events
}

func (h *harness) allowDirectDefaultBranchCheckins(t *testing.T, projectSlug string) {
	t.Helper()
	ctx := context.Background()
	var projectID int64
	if err := h.db.QueryRowContext(ctx, `SELECT id FROM projects WHERE slug = ?`, projectSlug).Scan(&projectID); err != nil {
		t.Fatalf("load fixture project %q: %v", projectSlug, err)
	}
	var blob []byte
	if err := h.db.QueryRowContext(ctx, `SELECT policy_blob_json FROM compiled_policies WHERE project_id = ?`, projectID).Scan(&blob); err != nil {
		t.Fatalf("load compiled policy for fixture project %q: %v", projectSlug, err)
	}
	var compiled policy.CompiledPolicy
	if err := json.Unmarshal(blob, &compiled); err != nil {
		t.Fatalf("decode compiled policy for fixture project %q: %v", projectSlug, err)
	}
	needed := 0
	askAgain := true
	if compiled.Workflows.Approval == nil {
		compiled.Workflows.Approval = &policy.ApprovalPolicy{}
	}
	compiled.Workflows.Approval.Needed = &needed
	compiled.Workflows.Approval.AskAgain = &askAgain
	updated, err := json.Marshal(compiled)
	if err != nil {
		t.Fatalf("encode compiled policy for fixture project %q: %v", projectSlug, err)
	}
	if _, err := h.db.ExecContext(ctx, `UPDATE compiled_policies SET policy_blob_json = ? WHERE project_id = ?`, string(updated), projectID); err != nil {
		t.Fatalf("update compiled policy for fixture project %q: %v", projectSlug, err)
	}
}

func TestHelloCADEndToEnd(t *testing.T) {
	configureRuntime(t)
	h := newHarness(t)
	engine := engineBinary(t)
	ctx := context.Background()
	repoID := h.createProjectAndRepo(t)
	h.allowDirectDefaultBranchCheckins(t, projectSlug)
	repoBase := fmt.Sprintf("/api/v1/repos/%d", repoID)

	// 1. Seed committed fixture project repository (DSL, tables, source input).
	fixtureFiles := readFixtureFiles(t)
	paths := sortedPaths(fixtureFiles)
	initialDigests := make(map[string]string, len(paths))
	changes := make([]map[string]any, 0, len(paths))
	for _, path := range paths {
		digest := h.uploadObject(t, repoID, fixtureFiles[path])
		initialDigests[path] = digest
		changes = append(changes, map[string]any{"path": path, "action": "add", "sha256": digest})
	}
	seedCheckout := h.checkout(t, repoID, paths...)
	if seedCheckout.BaseCommitSHA != "" || seedCheckout.LockGroupID == "" || len(seedCheckout.Files) != 0 {
		t.Fatalf("unexpected seed checkout: %+v", seedCheckout)
	}
	seed := h.checkin(t, repoID, "", "hello-cad-seed", changes)
	if len(seed.CommitSHA) != 40 || seed.BaseCommitSHA != "" || seed.IdempotencyKey != "hello-cad-seed" ||
		seed.RequestHash == "" || len(seed.ChangedPaths) != len(paths) {
		t.Fatalf("unexpected seed checkin: %+v", seed)
	}
	h.releaseLocks(t, repoID, seedCheckout.LockGroupID)
	commit1 := seed.CommitSHA

	// 2. Checkout with lock, modify DSL, check in.
	editCheckout := h.do(t, http.MethodPost, repoBase+"/checkout", bootstrapToken, map[string]any{
		"scope": "file", "paths": []string{dslPath},
	})
	editCheckout.expect(t, http.StatusOK, "edit checkout")
	var edit checkoutHTTP
	if err := json.Unmarshal(editCheckout.body, &edit); err != nil {
		t.Fatalf("decode edit checkout: %v", err)
	}
	if edit.BaseCommitSHA != commit1 || len(edit.Files) != len(paths) || edit.LockGroupID == "" {
		t.Fatalf("unexpected edit checkout: %+v", edit)
	}
	var dslFile *checkoutFileHTTP
	for i := range edit.Files {
		file := &edit.Files[i]
		if file.Path == dslPath {
			dslFile = file
			if !file.Locked || !file.Writable || file.LockID == nil || file.LockGroupID != edit.LockGroupID ||
				file.SHA256 != initialDigests[dslPath] || file.BaseCommitSHA != commit1 {
				t.Fatalf("unexpected locked DSL file: %+v", file)
			}
			continue
		}
		if file.Locked || file.Writable || file.LockID != nil || file.LockGroupID != "" {
			t.Fatalf("unrequested path must be read-only: %+v", file)
		}
	}
	if dslFile == nil {
		t.Fatal("DSL file missing from checkout tree")
	}

	// Lock enforcement: a second checkout of the locked path conflicts.
	conflict := h.do(t, http.MethodPost, repoBase+"/checkout", bootstrapToken, map[string]any{"paths": []string{dslPath}})
	if conflict.status != http.StatusConflict {
		t.Fatalf("lock conflict status = %d, want 409 (body=%s)", conflict.status, conflict.body)
	}
	if detail := conflict.errorDetail(t); detail.Code != "lock_conflict" || detail.Details["path"] != dslPath || detail.Details["lockGroupId"] != edit.LockGroupID {
		t.Fatalf("unexpected lock conflict detail: %+v", detail)
	}

	// The presigned download URL returns the committed DSL bytes without auth.
	parsedDownload, err := url.Parse(dslFile.DownloadURL)
	if err != nil {
		t.Fatalf("parse download url: %v", err)
	}
	downloaded := h.do(t, http.MethodGet, parsedDownload.RequestURI(), "", nil)
	downloaded.expect(t, http.StatusOK, "download DSL")
	if !bytes.Equal(downloaded.body, fixtureFiles[dslPath]) {
		t.Fatalf("downloaded DSL does not match committed fixture bytes")
	}

	modifiedDSL := []byte(strings.Replace(string(downloaded.body), `"hello_cad_out"`, `"hello_cad_out_e2e"`, 1))
	if bytes.Equal(modifiedDSL, fixtureFiles[dslPath]) {
		t.Fatal("DSL modification did not change fixture content")
	}
	modifiedDigest := h.uploadObject(t, repoID, modifiedDSL)
	editResult := h.checkin(t, repoID, commit1, "hello-cad-edit", []map[string]any{{
		"path": dslPath, "action": "modify", "sha256": modifiedDigest,
	}})
	if editResult.CommitSHA == commit1 || len(editResult.ChangedPaths) != 1 || editResult.ChangedPaths[0] != dslPath {
		t.Fatalf("unexpected edit checkin: %+v", editResult)
	}
	h.releaseLocks(t, repoID, edit.LockGroupID)
	commit2 := editResult.CommitSHA

	// Second edit advances the branch for stale-base coverage.
	edit2Checkout := h.checkout(t, repoID, dslPath)
	if edit2Checkout.BaseCommitSHA != commit2 {
		t.Fatalf("second edit checkout base = %q, want %q", edit2Checkout.BaseCommitSHA, commit2)
	}
	modifiedDSL2 := []byte(strings.Replace(string(modifiedDSL), `"hello_cad_out_e2e"`, `"hello_cad_out_e2e2"`, 1))
	modifiedDigest2 := h.uploadObject(t, repoID, modifiedDSL2)
	edit2Result := h.checkin(t, repoID, commit2, "hello-cad-edit-2", []map[string]any{{
		"path": dslPath, "action": "modify", "sha256": modifiedDigest2,
	}})
	if edit2Result.CommitSHA == commit2 {
		t.Fatalf("second edit did not advance commit: %+v", edit2Result)
	}
	h.releaseLocks(t, repoID, edit2Checkout.LockGroupID)
	commit3 := edit2Result.CommitSHA

	// Stale base with overlapping path is rejected deterministically.
	stale := h.do(t, http.MethodPost, repoBase+"/checkin", bootstrapToken, map[string]any{
		"base_commit_sha": commit2, "idempotency_key": "hello-cad-stale",
		"changes": []map[string]any{{"path": dslPath, "action": "modify", "sha256": modifiedDigest2}},
	})
	if stale.status != http.StatusConflict {
		t.Fatalf("stale base status = %d, want 409 (body=%s)", stale.status, stale.body)
	}
	staleDetail := stale.errorDetail(t)
	if staleDetail.Code != "stale_base" || staleDetail.Details["current_head"] != commit3 {
		t.Fatalf("unexpected stale base detail: %+v", staleDetail)
	}
	conflicts, ok := staleDetail.Details["conflicting_paths"].([]any)
	if !ok || len(conflicts) != 1 || conflicts[0] != dslPath {
		t.Fatalf("unexpected conflicting paths: %+v", staleDetail.Details)
	}

	// Write-ahead intents finalized with matching commit identities.
	intentCommits := map[string]string{
		"hello-cad-seed":   commit1,
		"hello-cad-edit":   commit2,
		"hello-cad-edit-2": commit3,
	}
	for key, want := range intentCommits {
		var status, commitSHA string
		if err := h.db.QueryRowContext(ctx, `SELECT status, commit_sha FROM checkin_intents WHERE idempotency_key = ?`, key).Scan(&status, &commitSHA); err != nil {
			t.Fatalf("load intent %s: %v", key, err)
		}
		if status != "committed" || commitSHA != want {
			t.Fatalf("intent %s: status=%q commit=%q, want committed %q", key, status, commitSHA, want)
		}
	}
	var staleIntentCount int
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE idempotency_key = 'hello-cad-stale'`).Scan(&staleIntentCount); err != nil || staleIntentCount != 0 {
		t.Fatalf("stale check-in must not prepare an intent: count=%d err=%v", staleIntentCount, err)
	}

	// 3. Trigger job and run Runner with real Engine CLI and controlled runtime.
	job1 := h.triggerJob(t, repoID, commit3)
	workDir := filepath.Join(t.TempDir(), "runner-work")
	runRunnerOnce(t, h, engine, workDir)
	completed1 := h.getJob(t, job1.ID)
	if completed1.Status != model.JobPassed || completed1.ExitCode == nil || *completed1.ExitCode != 0 ||
		completed1.RunnerID == nil || completed1.CommitSHA != commit3 ||
		completed1.StartedAt == nil || completed1.FinishedAt == nil {
		t.Fatalf("unexpected job 1 result: %+v", completed1)
	}

	verifyJobArtifacts := func(job model.Job) (engineReport, recordPackageManifest, model.Artifact) {
		t.Helper()
		if len(job.Artifacts) != 5 {
			t.Fatalf("job %d artifacts = %d, want 5: %+v", job.ID, len(job.Artifacts), job.Artifacts)
		}
		var reportArtifact, stepArtifact *model.Artifact
		for i := range job.Artifacts {
			artifact := &job.Artifacts[i]
			data, err := h.objects.Read(ctx, artifact.SHA256)
			if err != nil {
				t.Fatalf("read artifact %s: %v", artifact.Name, err)
			}
			if shaHex(data) != artifact.SHA256 || int64(len(data)) != artifact.SizeBytes {
				t.Fatalf("artifact %s checksum/size mismatch", artifact.Name)
			}
			if artifact.JobID != job.ID || artifact.RepoID != repoID || artifact.CommitSHA != job.CommitSHA {
				t.Fatalf("artifact association mismatch: %+v", artifact)
			}
			if artifact.StorageKey != artifact.SHA256[:2]+"/"+artifact.SHA256 {
				t.Fatalf("artifact storage key mismatch: %+v", artifact)
			}
			if artifact.Name == "prm.report.json" {
				reportArtifact = artifact
			}
			if strings.HasSuffix(artifact.Name, ".step") {
				stepArtifact = artifact
			}
		}
		if reportArtifact == nil || stepArtifact == nil {
			t.Fatalf("missing report or STEP artifact: %+v", job.Artifacts)
		}
		reportData, err := h.objects.Read(ctx, reportArtifact.SHA256)
		if err != nil {
			t.Fatalf("read report artifact: %v", err)
		}
		var report engineReport
		if err := json.Unmarshal(reportData, &report); err != nil {
			t.Fatalf("decode Engine report: %v", err)
		}
		if report.Status != "success" || report.PlanHash == "" || report.DSLHash == "" || len(report.Jobs) != 1 ||
			report.Jobs[0].JobID == "" || report.Jobs[0].ProductKey != "Box" {
			t.Fatalf("unexpected Engine report: %+v", report)
		}
		var reportStep *engineReportArtifact
		for i := range report.Artifacts {
			if report.Artifacts[i].Type == "step" {
				reportStep = &report.Artifacts[i]
			}
		}
		if reportStep == nil || reportStep.ChecksumSHA256 != stepArtifact.SHA256 || reportStep.SizeBytes != stepArtifact.SizeBytes {
			t.Fatalf("Engine report STEP checksum does not match stored artifact: report=%+v artifact=%+v", reportStep, stepArtifact)
		}
		stepData, err := h.objects.Read(ctx, stepArtifact.SHA256)
		if err != nil || len(stepData) == 0 {
			t.Fatalf("read STEP artifact: %v", err)
		}
		var packageManifest recordPackageManifest
		if len(job.NormalizedRecord) == 0 || json.Unmarshal(job.NormalizedRecord, &packageManifest) != nil {
			t.Fatalf("job %d normalized record is missing or invalid", job.ID)
		}
		if packageManifest.SchemaVersion != "1.0" || packageManifest.PackageKey != "engine-run:"+report.PlanHash {
			t.Fatalf("unexpected record package manifest: schema=%q packageKey=%q", packageManifest.SchemaVersion, packageManifest.PackageKey)
		}
		families := make(map[string]bool)
		for _, record := range packageManifest.Records {
			families[record.Family] = true
		}
		for _, family := range []string{"execution", "artifact", "observation", "verification"} {
			if !families[family] {
				t.Fatalf("record package missing family %q: %+v", family, families)
			}
		}
		if job.RecordPackageID == nil {
			t.Fatalf("job %d has no ingested record package id", job.ID)
		}
		var packageID int64
		if err := h.db.QueryRowContext(ctx, `SELECT id FROM record_packages WHERE job_id = ?`, job.ID).Scan(&packageID); err != nil || packageID != *job.RecordPackageID {
			t.Fatalf("job %d record_packages id=%d err=%v, want %d", job.ID, packageID, err, *job.RecordPackageID)
		}
		var recordCount, rawCount, artifactFileCount int
		if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM normalized_records WHERE package_id = ?`, packageID).Scan(&recordCount); err != nil || recordCount < len(packageManifest.Records) {
			t.Fatalf("normalized record count = %d err=%v, manifest records = %d", recordCount, err, len(packageManifest.Records))
		}
		if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_package_raw_evidence WHERE package_id = ?`, packageID).Scan(&rawCount); err != nil || rawCount == 0 {
			t.Fatalf("raw evidence count = %d err=%v, want > 0", rawCount, err)
		}
		if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_package_artifact_files WHERE package_id = ?`, packageID).Scan(&artifactFileCount); err != nil {
			t.Fatalf("artifact file count err=%v", err)
		}
		storedFamilies := map[string]bool{}
		rows, err := h.db.QueryContext(ctx, `SELECT DISTINCT family FROM normalized_records WHERE package_id = ?`, packageID)
		if err != nil {
			t.Fatalf("query stored families: %v", err)
		}
		for rows.Next() {
			var family string
			if err := rows.Scan(&family); err != nil {
				rows.Close()
				t.Fatalf("scan stored family: %v", err)
			}
			storedFamilies[family] = true
		}
		rows.Close()
		for _, family := range []string{"execution", "artifact", "observation", "verification"} {
			if !storedFamilies[family] {
				t.Fatalf("stored normalized records missing family %q: %+v", family, storedFamilies)
			}
		}
		var storedManifest string
		if err := h.db.QueryRowContext(ctx, `SELECT manifest_json FROM record_packages WHERE id = ?`, packageID).Scan(&storedManifest); err != nil || len(storedManifest) == 0 {
			t.Fatalf("stored manifest missing: err=%v", err)
		}
		return report, packageManifest, *stepArtifact
	}
	report1, _, stepArtifact1 := verifyJobArtifacts(completed1)

	// 4. Idempotent replay returns the same PDM commit identity, and a second
	// job for the same commit reproduces Engine's relocation-stable identities.
	replay := h.checkin(t, repoID, commit1, "hello-cad-edit", []map[string]any{{
		"path": dslPath, "action": "modify", "sha256": modifiedDigest,
	}})
	if replay.CommitSHA != commit2 || replay.RequestHash != editResult.RequestHash ||
		replay.IdempotencyKey != "hello-cad-edit" {
		t.Fatalf("idempotent replay changed identity: %+v vs %+v", replay, editResult)
	}

	job2 := h.triggerJob(t, repoID, commit3)
	runRunnerOnce(t, h, engine, workDir)
	completed2 := h.getJob(t, job2.ID)
	if completed2.Status != model.JobPassed || completed2.ExitCode == nil || *completed2.ExitCode != 0 {
		t.Fatalf("unexpected job 2 result: %+v", completed2)
	}
	report2, _, stepArtifact2 := verifyJobArtifacts(completed2)
	if report2.DSLHash != report1.DSLHash {
		t.Fatalf("DSL identity differs across same-commit jobs: %q != %q", report2.DSLHash, report1.DSLHash)
	}
	// Relocation changes Engine plan/job/attempt identities (different job
	// workspace paths), while relocation-stable report artifacts and PDM-side
	// idempotent check-in identities remain equal.
	stableChecksums := func(report engineReport) map[string]string {
		checksums := make(map[string]string)
		for _, artifact := range report.Artifacts {
			if artifact.Type == "step" {
				continue
			}
			checksums[artifact.Type+":"+artifact.Filename] = artifact.ChecksumSHA256
		}
		return checksums
	}
	checks1, checks2 := stableChecksums(report1), stableChecksums(report2)
	if len(checks1) != 3 || len(checks2) != 3 {
		t.Fatalf("unexpected relocation-stable artifact sets: %v / %v", checks1, checks2)
	}
	for key, checksum := range checks1 {
		if checks2[key] != checksum {
			t.Fatalf("relocation-stable artifact %s checksum changed: %q != %q", key, checksum, checks2[key])
		}
	}
	if completed2.ID == completed1.ID || stepArtifact2.ID == stepArtifact1.ID {
		t.Fatalf("PDM job/artifact rows were not distinct across runs")
	}

	// 5. Project audit events are queryable through the API in event-id order.
	events := h.getAuditEvents(t, "")
	if len(events) == 0 {
		t.Fatal("expected audit events")
	}
	lastID := int64(0)
	actionCounts := make(map[string]int)
	for _, event := range events {
		if event.ID <= lastID {
			t.Fatalf("audit events not in ascending id order: %d after %d", event.ID, lastID)
		}
		lastID = event.ID
		actionCounts[event.Action]++
		switch event.Action {
		case "job.picked", "job.completed":
			if event.Origin != "runner" || !strings.HasPrefix(event.ActorCredential, "runner:") {
				t.Fatalf("unexpected runner audit event: %+v", event)
			}
		case "project.created", "repo.created", "job.queued":
			if event.Origin != "api" {
				t.Fatalf("unexpected api audit event: %+v", event)
			}
		}
	}
	for action, want := range map[string]int{
		"project.created": 1, "repo.created": 2,
		"repo.lock_acquired": 4, "repo.lock_released": 4, "repo.checkin": 4,
		"policy_compiled": 1,
		"job.queued":      2, "job.picked": 2, "job.completed": 2,
	} {
		if actionCounts[action] != want {
			t.Fatalf("audit action %q count = %d, want %d (counts=%v)", action, actionCounts[action], want, actionCounts)
		}
	}
	filtered := h.getAuditEvents(t, "repo.checkin")
	if len(filtered) != 4 {
		t.Fatalf("filtered repo.checkin events = %d, want 4", len(filtered))
	}
	for _, event := range filtered {
		if event.Action != "repo.checkin" {
			t.Fatalf("action filter leaked %q", event.Action)
		}
	}
	missingProject := h.do(t, http.MethodGet, "/api/v1/projects/missing-project/audit-events", bootstrapToken, nil)
	if missingProject.status != http.StatusNotFound {
		t.Fatalf("missing project audit status = %d, want 404", missingProject.status)
	}

	// 6. Runtime failure path is persisted deterministically.
	useControlledRuntimeMode(t, "runtime_failure")
	job3 := h.triggerJob(t, repoID, commit3)
	runRunnerOnce(t, h, engine, workDir)
	failed := h.getJob(t, job3.ID)
	if failed.Status != model.JobFailed || failed.ExitCode == nil || *failed.ExitCode == 0 ||
		failed.Failure == nil || failed.Failure.Code != "engine_exit_nonzero" ||
		!strings.Contains(failed.Failure.LogTail, "controlled_runtime_failure") ||
		len(failed.Artifacts) != 0 || len(failed.NormalizedRecord) != 0 {
		t.Fatalf("unexpected runtime failure job: %+v", failed)
	}
	useControlledRuntimeMode(t, "success")

	// 7. Recovery / orphan GC: unreferenced objects are deleted while committed
	// content and job artifacts are retained; expired locks are released.
	orphanContent := []byte("orphan object for e2e")
	orphanDigest := h.uploadObject(t, repoID, orphanContent)
	orphanPath := filepath.Join(h.dataDir, "objects", orphanDigest[:2], orphanDigest)
	old := time.Now().UTC().Add(-2 * time.Hour)
	if err := os.Chtimes(orphanPath, old, old); err != nil {
		t.Fatalf("age orphan object: %v", err)
	}
	expiredAt := time.Now().UTC().Add(-time.Hour)
	if _, err := h.store.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repoID, OwnerID: h.user.ID, LockGroupID: "e2e-expired-lock",
		Paths: []string{"expired/e2e.txt"}, ExpiresAt: &expiredAt, Origin: audit.OriginAPI,
		Now: expiredAt.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("seed expired lock: %v", err)
	}
	recovery, err := h.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC(), IntentStaleAfter: time.Hour, OrphanGrace: time.Hour,
	})
	if err != nil {
		t.Fatalf("RunRecovery: %v", err)
	}
	if recovery.ExpiredLocks < 1 || recovery.OrphanObjectsDeleted != 1 {
		t.Fatalf("unexpected recovery result: %+v", recovery)
	}
	if _, err := h.objects.Stat(ctx, orphanDigest); !errors.Is(err, objstore.ErrObjectNotFound) {
		t.Fatalf("orphan object was not deleted: %v", err)
	}
	if _, err := h.objects.Stat(ctx, stepArtifact1.SHA256); err != nil {
		t.Fatalf("referenced artifact object must be retained: %v", err)
	}
	if _, err := h.objects.Stat(ctx, initialDigests["input/box.FCStd"]); err != nil {
		t.Fatalf("committed lfs object must be retained: %v", err)
	}
	var expiredLockRows int
	if err := h.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE lock_group_id = 'e2e-expired-lock'`).Scan(&expiredLockRows); err != nil || expiredLockRows != 0 {
		t.Fatalf("expired lock rows = %d, %v (want 0)", expiredLockRows, err)
	}

	// Repository head remains the last checked-in commit.
	repoDir := gitstore.BarePath(filepath.Join(h.dataDir, "git"), repoID)
	head, exists, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil || !exists || head != commit3 {
		t.Fatalf("repository head = %q exists=%v err=%v, want %q", head, exists, err, commit3)
	}
}
