package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"parametron/internal/pdm/config"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

type testEnv struct {
	handler     http.Handler
	service     *service.Service
	db          *storage.DB
	st          *store.Store
	user        model.User
	dataDir     string
	gitRoot     string
	objRoot     string
	objects     *objstore.Local
	presigner   *objstore.Presigner
	token       string
	runnerToken string
}

func newTestEnv(t *testing.T) testEnv {
	t.Helper()
	return newTestEnvWithAuthenticator(t, nil)
}

func newTestEnvWithAuthenticator(t *testing.T, authenticator func(token string) (model.User, bool)) testEnv {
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
	user, err := st.EnsureBootstrapUser(context.Background(), config.BootstrapUsername, config.BootstrapEmail)
	if err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	gitRoot := filepath.Join(dataDir, "git")
	objRoot := filepath.Join(dataDir, "objects")
	objects := objstore.NewLocal(objRoot)
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	token := "test-token"
	runnerToken := "runner-token"
	svc := service.New(st, gitRoot, objects, presigner)
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancelWorker()
		svc.WaitGitSizeWorker()
	})
	svc.StartGitSizeWorker(workerCtx)
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 100}))
	manager := serverconfig.Load(context.Background(), dataDir, logger)
	svc.ConfigureServerSettings(manager)
	handler := NewHandler(Config{
		DB:                 db,
		Service:            svc,
		BootstrapToken:     token,
		RunnerToken:        runnerToken,
		BootstrapUser:      user,
		TokenAuthenticator: authenticator,
	})
	return testEnv{
		handler:     handler,
		service:     svc,
		db:          db,
		st:          st,
		user:        user,
		dataDir:     dataDir,
		gitRoot:     gitRoot,
		objRoot:     objRoot,
		objects:     objects,
		presigner:   presigner,
		token:       token,
		runnerToken: runnerToken,
	}
}

func (e testEnv) request(t *testing.T, method, path, token string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	switch payload := body.(type) {
	case nil:
	case string:
		reader = strings.NewReader(payload)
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

func decodeProject(t *testing.T, rec *httptest.ResponseRecorder) model.Project {
	t.Helper()
	var project model.Project
	if err := json.Unmarshal(rec.Body.Bytes(), &project); err != nil {
		t.Fatalf("decode project: %v (body=%s)", err, rec.Body.String())
	}
	return project
}

func decodeRepository(t *testing.T, rec *httptest.ResponseRecorder) model.Repository {
	t.Helper()
	var repository model.Repository
	if err := json.Unmarshal(rec.Body.Bytes(), &repository); err != nil {
		t.Fatalf("decode repository: %v (body=%s)", err, rec.Body.String())
	}
	return repository
}

func decodeErrorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var envelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v (body=%s)", err, rec.Body.String())
	}
	if envelope.Error.Message == "" {
		t.Fatalf("error response has empty message: %s", rec.Body.String())
	}
	return envelope.Error.Code
}

func TestHealthz(t *testing.T) {
	env := newTestEnv(t)

	rec := env.request(t, http.MethodGet, "/healthz", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	var body map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if body["status"] != "ok" || body["service"] != "parametron-pdm" {
		t.Fatalf("unexpected body: %+v", body)
	}
}

func TestHealthzRejectsNonGet(t *testing.T) {
	env := newTestEnv(t)
	rec := env.request(t, http.MethodPost, "/healthz", "", nil)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusMethodNotAllowed)
	}
}

func TestProjectEndpointsRequireBearerToken(t *testing.T) {
	env := newTestEnv(t)

	rec := env.request(t, http.MethodGet, "/api/v1/projects", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Fatalf("WWW-Authenticate = %q, want Bearer", rec.Header().Get("WWW-Authenticate"))
	}
	if code := decodeErrorCode(t, rec); code != "unauthorized" {
		t.Fatalf("missing token code = %q, want unauthorized", code)
	}

	rec = env.request(t, http.MethodGet, "/api/v1/projects", "wrong-token", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", rec.Code)
	}

	rec = env.request(t, http.MethodGet, "/api/v1/projects", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid token status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
}

func TestCreateProjectDefaultsToPrivateAndPersists(t *testing.T) {
	env := newTestEnv(t)

	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "customer-a",
		"name": "Customer A",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/projects/customer-a" {
		t.Fatalf("Location = %q, want /api/v1/projects/customer-a", loc)
	}
	project := decodeProject(t, rec)
	if project.ID == 0 || project.Slug != "customer-a" || project.Name != "Customer A" ||
		project.OwnerID != env.user.ID || project.Visibility != model.VisibilityPrivate || project.CreatedAt == "" {
		t.Fatalf("unexpected project: %+v", project)
	}

	rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-a", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status = %d, want 200", rec.Code)
	}
	if got := decodeProject(t, rec); !reflect.DeepEqual(got, project) {
		t.Fatalf("get project %+v != created %+v", got, project)
	}

	rec = env.request(t, http.MethodGet, "/api/v1/projects", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, want 200", rec.Code)
	}
	var list projectsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if len(list.Projects) != 1 || !reflect.DeepEqual(list.Projects[0], project) {
		t.Fatalf("unexpected projects list: %+v", list.Projects)
	}

	var auditCount int
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM audit_events WHERE action = 'project.created' AND scope_type = 'project' AND scope_id = ?`,
		project.ID,
	).Scan(&auditCount); err != nil {
		t.Fatalf("count project audit: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("project.created audit count = %d, want 1", auditCount)
	}
}

func TestCreateProjectRejectsInvalidInputAndConflicts(t *testing.T) {
	env := newTestEnv(t)

	cases := []struct {
		body string
		code string
	}{
		{`{"slug":"Bad Slug","name":"x"}`, "invalid_slug"},
		{`{"slug":"ok","name":"  "}`, "invalid_name"},
		{`{"slug":"ok","name":"x","visibility":"secret"}`, "invalid_visibility"},
		{`{"slug":"ok","name":"x","unknown":true}`, "invalid_request"},
		{`{"slug":`, "invalid_request"},
		{`{"slug":"ok","name":"x"} {"slug":"other","name":"y"}`, "invalid_request"},
	}
	for _, tc := range cases {
		rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, tc.body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("body %s: status = %d, want 400 (resp=%s)", tc.body, rec.Code, rec.Body.String())
		}
		if code := decodeErrorCode(t, rec); code != tc.code {
			t.Fatalf("body %s: code = %q, want %q", tc.body, code, tc.code)
		}
	}

	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug":       "customer-a",
		"name":       "Customer A",
		"visibility": "internal",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	if project := decodeProject(t, rec); project.Visibility != model.VisibilityInternal {
		t.Fatalf("visibility = %q, want internal", project.Visibility)
	}

	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "customer-a",
		"name": "Duplicate",
	})
	if rec.Code != http.StatusConflict {
		t.Fatalf("duplicate status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
	}
	if code := decodeErrorCode(t, rec); code != "project_exists" {
		t.Fatalf("duplicate code = %q, want project_exists", code)
	}
}

func repositoryValuesEqual(a, b model.Repository) bool {
	if (a.MaxFileBytes == nil) != (b.MaxFileBytes == nil) {
		return false
	}
	if a.MaxFileBytes != nil && *a.MaxFileBytes != *b.MaxFileBytes {
		return false
	}
	a.MaxFileBytes, b.MaxFileBytes = nil, nil
	return a == b
}

func TestCreateRepositoryInitializesBareGitAndDefaultsToPrivate(t *testing.T) {
	env := newTestEnv(t)
	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug":       "customer-a",
		"name":       "Customer A",
		"visibility": "internal",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	project := decodeProject(t, rec)

	rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-a/repos", env.token, map[string]any{
		"slug": "part-x",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo status = %d, want 201 (body=%s)", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "/api/v1/projects/customer-a/repos/part-x" {
		t.Fatalf("Location = %q", loc)
	}
	repository := decodeRepository(t, rec)
	if repository.ID == 0 || repository.ProjectID != project.ID || repository.Slug != "part-x" ||
		repository.DefaultBranch != "main" || repository.Visibility != model.VisibilityInternal ||
		!repository.VisibilityFollowsProject || repository.MaxFileBytes == nil ||
		*repository.MaxFileBytes != serverconfig.DefaultMaxFileMB*serverconfig.BytesPerMB ||
		!repository.DeleteMergedBranch || repository.IsConfigRepo || repository.CreatedAt == "" {
		t.Fatalf("unexpected repository: %+v", repository)
	}

	barePath := filepath.Join(env.gitRoot, strconv.FormatInt(repository.ID, 10)+".git")
	head, err := os.ReadFile(filepath.Join(barePath, "HEAD"))
	if err != nil {
		t.Fatalf("read bare HEAD at %s: %v", barePath, err)
	}
	if strings.TrimSpace(string(head)) != "ref: refs/heads/main" {
		t.Fatalf("HEAD = %q, want ref: refs/heads/main", strings.TrimSpace(string(head)))
	}
	if _, err := os.Stat(filepath.Join(barePath, ".git")); !os.IsNotExist(err) {
		t.Fatalf("bare repository must not contain a .git directory")
	}

	rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-a/repos/part-x", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get repo status = %d, want 200", rec.Code)
	}
	if got := decodeRepository(t, rec); !repositoryValuesEqual(got, repository) {
		t.Fatalf("get repo %+v != created %+v", got, repository)
	}

	rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-a/repos", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list repos status = %d, want 200", rec.Code)
	}
	var list repositoriesResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode repo list: %v", err)
	}
	if len(list.Repositories) != 2 || !list.Repositories[0].IsConfigRepo || list.Repositories[0].Slug != model.ConfigRepoSlug ||
		!repositoryValuesEqual(list.Repositories[1], repository) {
		t.Fatalf("unexpected repositories: %+v", list.Repositories)
	}

	var auditCount int
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM audit_events WHERE action = 'repo.created' AND scope_type = 'repo' AND scope_id = ?`,
		repository.ID,
	).Scan(&auditCount); err != nil {
		t.Fatalf("count repo audit: %v", err)
	}
	if auditCount != 1 {
		t.Fatalf("repo.created audit count = %d, want 1", auditCount)
	}
}

func TestCreateRepositoryRejectsVisibilityCeilingViolation(t *testing.T) {
	env := newTestEnv(t)
	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "private-project",
		"name": "Private Project",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status = %d, want 201", rec.Code)
	}

	beforeEntries, err := os.ReadDir(env.gitRoot)
	if err != nil {
		t.Fatalf("read git root before rejected repository: %v", err)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/private-project/repos", env.token, map[string]any{
		"slug":       "too-wide",
		"visibility": "internal",
	})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 (body=%s)", rec.Code, rec.Body.String())
	}
	if code := decodeErrorCode(t, rec); code != "visibility_exceeds_project" {
		t.Fatalf("code = %q, want visibility_exceeds_project", code)
	}

	rec = env.request(t, http.MethodGet, "/api/v1/projects/private-project/repos/too-wide", env.token, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("get rejected repo status = %d, want 404", rec.Code)
	}
	if code := decodeErrorCode(t, rec); code != "not_found" {
		t.Fatalf("get rejected repo code = %q, want not_found", code)
	}

	afterEntries, _ := os.ReadDir(env.gitRoot)
	if len(afterEntries) != len(beforeEntries) {
		t.Fatalf("rejected repository left bare git entries: before=%v after=%v", beforeEntries, afterEntries)
	}
}

func TestRepositoryAndProjectEndpointsReturnNotFound(t *testing.T) {
	env := newTestEnv(t)

	requests := []struct{ method, path string }{
		{http.MethodGet, "/api/v1/projects/missing"},
		{http.MethodGet, "/api/v1/projects/missing/repos"},
		{http.MethodGet, "/api/v1/projects/missing/repos/part-x"},
		{http.MethodPost, "/api/v1/projects/missing/repos"},
	}
	for _, req := range requests {
		var body any
		if req.method == http.MethodPost {
			body = map[string]any{"slug": "part-x"}
		}
		rec := env.request(t, req.method, req.path, env.token, body)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s: status = %d, want 404 (body=%s)", req.method, req.path, rec.Code, rec.Body.String())
		}
		if code := decodeErrorCode(t, rec); code != "not_found" {
			t.Fatalf("%s %s: code = %q, want not_found", req.method, req.path, code)
		}
	}
}

func TestRepositoryRoutesRejectWrongMethods(t *testing.T) {
	env := newTestEnv(t)
	rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/repos/part-x", env.token, map[string]any{})
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", rec.Code)
	}
}
