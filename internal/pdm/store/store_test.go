package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

func openStore(t *testing.T) (*store.Store, *storage.DB) {
	t.Helper()
	db, err := storage.Open(filepath.Join(t.TempDir(), "pdm.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	return store.New(db), db
}

func bootstrapUser(t *testing.T, st *store.Store) model.User {
	t.Helper()
	user, err := st.EnsureBootstrapUser(context.Background(), "admin", "admin@parametron.local")
	if err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	return user
}

func createProject(t *testing.T, st *store.Store, ownerID int64, slug string, visibility model.Visibility) model.Project {
	t.Helper()
	project, err := st.CreateProject(context.Background(), store.CreateProjectParams{
		Slug:       slug,
		Name:       "Project " + slug,
		Visibility: visibility,
		OwnerID:    ownerID,
		Origin:     audit.OriginAPI,
		IPAddress:  "127.0.0.1",
	})
	if err != nil {
		t.Fatalf("CreateProject(%q): %v", slug, err)
	}
	return project
}

func TestEnsureBootstrapUserIsIdempotent(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()

	first := bootstrapUser(t, st)
	second := bootstrapUser(t, st)
	if first.ID != second.ID || first.Username != "admin" || !first.IsInstanceAdmin {
		t.Fatalf("unexpected bootstrap users: first=%+v second=%+v", first, second)
	}
	if first.CreatedAt == "" {
		t.Fatal("expected createdAt")
	}

	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		t.Fatalf("count users: %v", err)
	}
	if count != 1 {
		t.Fatalf("users count = %d, want 1", count)
	}
}

func TestCreateProjectPersistsAndAudits(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)

	project := createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)
	if project.ID == 0 || project.OwnerID != user.ID || project.Visibility != model.VisibilityPrivate {
		t.Fatalf("unexpected project: %+v", project)
	}

	loaded, err := st.GetProjectBySlug(ctx, "customer-a")
	if err != nil {
		t.Fatalf("GetProjectBySlug: %v", err)
	}
	if loaded != project {
		t.Fatalf("loaded project %+v != created %+v", loaded, project)
	}

	var action, scopeType, origin, metadataJSON string
	var scopeID int64
	err = db.QueryRowContext(ctx,
		`SELECT action, scope_type, scope_id, origin, metadata_json FROM audit_events WHERE action = 'project.created'`,
	).Scan(&action, &scopeType, &scopeID, &origin, &metadataJSON)
	if err != nil {
		t.Fatalf("load audit event: %v", err)
	}
	if action != "project.created" || scopeType != "project" || scopeID != project.ID || origin != "api" {
		t.Fatalf("unexpected audit row: %s %s %d %s", action, scopeType, scopeID, origin)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataJSON), &metadata); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if metadata["slug"] != "customer-a" || metadata["visibility"] != "private" {
		t.Fatalf("unexpected metadata: %+v", metadata)
	}
}

func TestCreateProjectRejectsDuplicateSlugWithoutAudit(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)

	_, err := st.CreateProject(ctx, store.CreateProjectParams{
		Slug:       "customer-a",
		Name:       "Duplicate",
		Visibility: model.VisibilityPrivate,
		OwnerID:    user.ID,
		Origin:     audit.OriginAPI,
	})
	if model.Code(err) != "project_exists" {
		t.Fatalf("code = %q, want project_exists (err=%v)", model.Code(err), err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'project.created'`).Scan(&count); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	if count != 1 {
		t.Fatalf("audit count = %d, want 1", count)
	}
}

func TestListProjectsOrdersBySlug(t *testing.T) {
	st, _ := openStore(t)
	user := bootstrapUser(t, st)
	for _, slug := range []string{"zeta", "alpha", "middle"} {
		createProject(t, st, user.ID, slug, model.VisibilityPrivate)
	}
	projects, err := st.ListProjects(context.Background())
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	got := make([]string, len(projects))
	for i, project := range projects {
		got[i] = project.Slug
	}
	want := []string{"alpha", "middle", "zeta"}
	if len(got) != len(want) {
		t.Fatalf("slugs = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("slugs = %v, want %v", got, want)
		}
	}
}

func TestCreateRepositoryRunsHookPersistsAndAudits(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	project := createProject(t, st, user.ID, "customer-a", model.VisibilityInternal)

	var hookRepoID int64
	repository, err := st.CreateRepository(ctx, store.CreateRepositoryParams{
		ProjectSlug:   "customer-a",
		Slug:          "part-x",
		DefaultBranch: "main",
		Visibility:    model.VisibilityInternal,
		ActorID:       user.ID,
		Origin:        audit.OriginAPI,
		IPAddress:     "127.0.0.1",
	}, func(repoID int64) error {
		hookRepoID = repoID
		return nil
	})
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	if repository.ID == 0 || repository.ID != hookRepoID || repository.ProjectID != project.ID ||
		repository.DefaultBranch != "main" || repository.Visibility != model.VisibilityInternal || repository.IsConfigRepo {
		t.Fatalf("unexpected repository: %+v hook=%d", repository, hookRepoID)
	}

	loaded, err := st.GetRepositoryBySlug(ctx, "customer-a", "part-x")
	if err != nil {
		t.Fatalf("GetRepositoryBySlug: %v", err)
	}
	if loaded != repository {
		t.Fatalf("loaded repository %+v != created %+v", loaded, repository)
	}

	var scopeType, origin, metadataJSON string
	var scopeID int64
	err = db.QueryRowContext(ctx,
		`SELECT scope_type, scope_id, origin, metadata_json FROM audit_events WHERE action = 'repo.created'`,
	).Scan(&scopeType, &scopeID, &origin, &metadataJSON)
	if err != nil {
		t.Fatalf("load repo audit event: %v", err)
	}
	if scopeType != "repo" || scopeID != repository.ID || origin != "api" {
		t.Fatalf("unexpected repo audit row: %s %d %s", scopeType, scopeID, origin)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataJSON), &metadata); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if metadata["slug"] != "part-x" || metadata["projectSlug"] != "customer-a" || metadata["defaultBranch"] != "main" {
		t.Fatalf("unexpected metadata: %+v", metadata)
	}
}

func TestCreateRepositoryRollsBackWhenHookFails(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)

	hookErr := model.NewError("storage_failed", "boom")
	_, err := st.CreateRepository(ctx, store.CreateRepositoryParams{
		ProjectSlug:   "customer-a",
		Slug:          "part-x",
		DefaultBranch: "main",
		Visibility:    model.VisibilityPrivate,
		ActorID:       user.ID,
		Origin:        audit.OriginAPI,
	}, func(repoID int64) error {
		return hookErr
	})
	if !errors.Is(err, hookErr) {
		t.Fatalf("err = %v, want hook error", err)
	}

	if _, err := st.GetRepositoryBySlug(ctx, "customer-a", "part-x"); model.Code(err) != "not_found" {
		t.Fatalf("repository should not exist; code=%q err=%v", model.Code(err), err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.created'`).Scan(&count); err != nil {
		t.Fatalf("count repo audit: %v", err)
	}
	if count != 0 {
		t.Fatalf("repo.created audit count = %d, want 0", count)
	}
}

func TestCreateRepositoryEnforcesVisibilityCeilingAndConflicts(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	createProject(t, st, user.ID, "private-project", model.VisibilityPrivate)

	_, err := st.CreateRepository(ctx, store.CreateRepositoryParams{
		ProjectSlug:   "private-project",
		Slug:          "too-wide",
		DefaultBranch: "main",
		Visibility:    model.VisibilityInternal,
		ActorID:       user.ID,
		Origin:        audit.OriginAPI,
	}, nil)
	if model.Code(err) != "visibility_exceeds_project" {
		t.Fatalf("code = %q, want visibility_exceeds_project", model.Code(err))
	}

	_, err = st.CreateRepository(ctx, store.CreateRepositoryParams{
		ProjectSlug:   "missing-project",
		Slug:          "part-x",
		DefaultBranch: "main",
		Visibility:    model.VisibilityPrivate,
		ActorID:       user.ID,
		Origin:        audit.OriginAPI,
	}, nil)
	if model.Code(err) != "not_found" {
		t.Fatalf("missing project code = %q, want not_found", model.Code(err))
	}

	if _, err := st.CreateRepository(ctx, store.CreateRepositoryParams{
		ProjectSlug:   "private-project",
		Slug:          "part-x",
		DefaultBranch: "main",
		Visibility:    model.VisibilityPrivate,
		ActorID:       user.ID,
		Origin:        audit.OriginAPI,
	}, nil); err != nil {
		t.Fatalf("create repository: %v", err)
	}
	_, err = st.CreateRepository(ctx, store.CreateRepositoryParams{
		ProjectSlug:   "private-project",
		Slug:          "part-x",
		DefaultBranch: "main",
		Visibility:    model.VisibilityPrivate,
		ActorID:       user.ID,
		Origin:        audit.OriginAPI,
	}, nil)
	if model.Code(err) != "repository_exists" {
		t.Fatalf("duplicate code = %q, want repository_exists", model.Code(err))
	}
}

func TestListRepositoriesOrdersBySlugAndMissingProjectIsNotFound(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)
	for _, slug := range []string{"z-part", "a-part", "m-part"} {
		if _, err := st.CreateRepository(ctx, store.CreateRepositoryParams{
			ProjectSlug:   "customer-a",
			Slug:          slug,
			DefaultBranch: "main",
			Visibility:    model.VisibilityPrivate,
			ActorID:       user.ID,
			Origin:        audit.OriginAPI,
		}, nil); err != nil {
			t.Fatalf("create %s: %v", slug, err)
		}
	}

	repositories, err := st.ListRepositories(ctx, "customer-a")
	if err != nil {
		t.Fatalf("ListRepositories: %v", err)
	}
	got := make([]string, len(repositories))
	for i, repository := range repositories {
		got[i] = repository.Slug
	}
	want := []string{"a-part", "m-part", "z-part"}
	for i := range want {
		if i >= len(got) || got[i] != want[i] {
			t.Fatalf("slugs = %v, want %v", got, want)
		}
	}
	if len(repositories) != len(want) {
		t.Fatalf("repositories = %d, want %d", len(repositories), len(want))
	}

	if _, err := st.ListRepositories(ctx, "missing"); model.Code(err) != "not_found" {
		t.Fatalf("missing project list code = %q, want not_found", model.Code(err))
	}
	if _, err := st.GetProjectBySlug(ctx, "missing"); model.Code(err) != "not_found" {
		t.Fatalf("missing project get code = %q, want not_found", model.Code(err))
	}
	if _, err := st.GetRepositoryBySlug(ctx, "customer-a", "missing"); model.Code(err) != "not_found" {
		t.Fatalf("missing repo get code = %q, want not_found", model.Code(err))
	}
}
