package service_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

type fixture struct {
	service   *service.Service
	store     *store.Store
	db        *storage.DB
	user      model.User
	gitRoot   string
	objRoot   string
	objects   *objstore.Local
	presigner *objstore.Presigner
}

func newFixture(t *testing.T) fixture {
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
	gitRoot := filepath.Join(dataDir, "git")
	objRoot := filepath.Join(dataDir, "objects")
	objects := objstore.NewLocal(objRoot)
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	svc := service.New(st, gitRoot, objects, presigner)
	workerCtx, cancelWorker := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancelWorker()
		svc.WaitGitSizeWorker()
	})
	svc.StartGitSizeWorker(workerCtx)
	return fixture{
		service:   svc,
		store:     st,
		db:        db,
		user:      user,
		gitRoot:   gitRoot,
		objRoot:   objRoot,
		objects:   objects,
		presigner: presigner,
	}
}

func apiMeta() service.RequestMeta {
	return service.RequestMeta{Origin: audit.OriginAPI, IPAddress: "127.0.0.1"}
}

func TestCreateProjectDefaultsToPrivateVisibility(t *testing.T) {
	fx := newFixture(t)
	project, err := fx.service.CreateProject(context.Background(), fx.user, service.CreateProjectInput{
		Slug: "customer-a",
		Name: "  Customer A  ",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if project.Visibility != model.VisibilityPrivate || project.Name != "Customer A" {
		t.Fatalf("unexpected project: %+v", project)
	}
}

func TestCreateProjectRejectsInvalidInput(t *testing.T) {
	fx := newFixture(t)
	cases := []struct {
		input service.CreateProjectInput
		code  string
	}{
		{service.CreateProjectInput{Slug: "Bad Slug", Name: "x"}, "invalid_slug"},
		{service.CreateProjectInput{Slug: "ok", Name: "  "}, "invalid_name"},
		{service.CreateProjectInput{Slug: "ok", Name: "x", Visibility: "secret"}, "invalid_visibility"},
	}
	for _, tc := range cases {
		_, err := fx.service.CreateProject(context.Background(), fx.user, tc.input, apiMeta())
		if model.Code(err) != tc.code {
			t.Fatalf("input %+v: code = %q, want %q (err=%v)", tc.input, model.Code(err), tc.code, err)
		}
	}
}

func serviceRepositoryValuesEqual(a, b model.Repository) bool {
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
	fx := newFixture(t)
	ctx := context.Background()
	if _, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{
		Slug:       "customer-a",
		Name:       "Customer A",
		Visibility: "internal",
	}, apiMeta()); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	repository, err := fx.service.CreateRepository(ctx, fx.user, "customer-a", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	if repository.Visibility != model.VisibilityInternal || !repository.VisibilityFollowsProject ||
		repository.DefaultBranch != "main" || repository.MaxFileBytes == nil ||
		*repository.MaxFileBytes != serverconfig.DefaultMaxFileMB*serverconfig.BytesPerMB ||
		!repository.DeleteMergedBranch {
		t.Fatalf("unexpected repository: %+v", repository)
	}

	expectedPath := filepath.Join(fx.gitRoot, strconv.FormatInt(repository.ID, 10)+".git")
	head, err := os.ReadFile(filepath.Join(expectedPath, "HEAD"))
	if err != nil {
		t.Fatalf("read bare HEAD: %v", err)
	}
	if strings.TrimSpace(string(head)) != "ref: refs/heads/main" {
		t.Fatalf("HEAD = %q, want ref: refs/heads/main", strings.TrimSpace(string(head)))
	}
	if _, err := os.Stat(filepath.Join(expectedPath, ".git")); !os.IsNotExist(err) {
		t.Fatalf("bare repository must not contain a .git directory")
	}

	loaded, err := fx.service.GetRepository(ctx, fx.user, "customer-a", "part-x")
	if err != nil || !serviceRepositoryValuesEqual(loaded, repository) {
		t.Fatalf("GetRepository = %+v, %v", loaded, err)
	}

	var metadataJSON string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'repo.created' AND scope_id = ?`, repository.ID).
		Scan(&metadataJSON); err != nil {
		t.Fatalf("load repo.created audit: %v", err)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataJSON), &metadata); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if metadata["projectSlug"] != "customer-a" || metadata["slug"] != "part-x" {
		t.Fatalf("unexpected repo.created metadata: %+v", metadata)
	}
}

func TestCreateRepositoryEnforcesVisibilityCeiling(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	cases := []struct {
		project string
		repo    string
		ok      bool
	}{
		{"private", "private", true},
		{"private", "internal", false},
		{"private", "public", false},
		{"internal", "private", true},
		{"internal", "internal", true},
		{"internal", "public", false},
		{"public", "private", true},
		{"public", "internal", true},
		{"public", "public", true},
	}
	for i, tc := range cases {
		projectSlug := "project-" + strconv.Itoa(i)
		if _, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{
			Slug:       projectSlug,
			Name:       "Project",
			Visibility: tc.project,
		}, apiMeta()); err != nil {
			t.Fatalf("CreateProject(%s): %v", tc.project, err)
		}
		repo, err := fx.service.CreateRepository(ctx, fx.user, projectSlug, service.CreateRepositoryInput{
			Slug:       "repo",
			Visibility: tc.repo,
		}, apiMeta())
		if tc.ok {
			if err != nil {
				t.Fatalf("project=%s repo=%s: unexpected error %v", tc.project, tc.repo, err)
			}
			if repo.Visibility != model.Visibility(tc.repo) {
				t.Fatalf("project=%s repo=%s: visibility = %s", tc.project, tc.repo, repo.Visibility)
			}
			expectedPath := filepath.Join(fx.gitRoot, strconv.FormatInt(repo.ID, 10)+".git")
			if _, err := os.Stat(expectedPath); err != nil {
				t.Fatalf("expected bare repository at %s: %v", expectedPath, err)
			}
			continue
		}
		if model.Code(err) != "visibility_exceeds_project" {
			t.Fatalf("project=%s repo=%s: code = %q, want visibility_exceeds_project (err=%v)",
				tc.project, tc.repo, model.Code(err), err)
		}
		if _, getErr := fx.service.GetRepository(ctx, fx.user, projectSlug, "repo"); model.Code(getErr) != "not_found" {
			t.Fatalf("project=%s repo=%s: repository row should not exist", tc.project, tc.repo)
		}
	}
}

func TestCreateRepositoryRollsBackWhenBareGitInitFails(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	if _, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{
		Slug: "customer-a",
		Name: "Customer A",
	}, apiMeta()); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Make the git root a regular file so bare repository initialization fails.
	blockedRoot := filepath.Join(t.TempDir(), "git")
	if err := os.WriteFile(blockedRoot, []byte("blocked"), 0o644); err != nil {
		t.Fatalf("write blocking file: %v", err)
	}
	fx.service = service.New(fx.store, blockedRoot, fx.objects, fx.presigner)

	_, err := fx.service.CreateRepository(ctx, fx.user, "customer-a", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if model.Code(err) != "storage_failed" {
		t.Fatalf("code = %q, want storage_failed (err=%v)", model.Code(err), err)
	}
	if _, err := fx.service.GetRepository(ctx, fx.user, "customer-a", "part-x"); model.Code(err) != "not_found" {
		t.Fatalf("repository row should be rolled back; code=%q err=%v", model.Code(err), err)
	}
	var repoAuditCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.created' AND metadata_json LIKE '%"slug":"part-x"%'`).Scan(&repoAuditCount); err != nil {
		t.Fatalf("count repo audit: %v", err)
	}
	if repoAuditCount != 0 {
		t.Fatalf("repo.created audit count = %d, want 0", repoAuditCount)
	}
}
