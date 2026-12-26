package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
)

func TestProjectRepositoryLifecycleHTTPUpdatesArchiveDeleteAndAccess(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	alice, err := env.st.CreateUser(ctx, "alice", "alice@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := env.st.CreateUser(ctx, "bob", "bob@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	dave, err := env.st.CreateUser(ctx, "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["alice"] = alice
	tokens["bob"] = bob
	tokens["dave"] = dave
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/mechanical/members", env.token, map[string]any{
		"user_ids": []int64{alice.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("assign alice: %d %s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/product-team/members", env.token, map[string]any{
		"user_ids": []int64{bob.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("assign bob: %d %s", rec.Code, rec.Body.String())
	}

	// PATCH project/repository display/rename updates and RBAC/validations.
	rec := env.request(t, http.MethodPatch, "/api/v1/projects/customer-a", env.token, map[string]any{
		"name": "Customer Renamed", "description": "updated project",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch project status=%d body=%s", rec.Code, rec.Body.String())
	}
	var project model.Project
	_ = json.Unmarshal(rec.Body.Bytes(), &project)
	if project.Name != "Customer Renamed" || project.Description != "updated project" || project.Slug != "customer-a" {
		t.Fatalf("patched project = %+v", project)
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/projects/customer-a", env.token, map[string]any{"slug": "customer-renamed"})
	if rec.Code != http.StatusOK {
		t.Fatalf("rename project status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-a", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("old project slug status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-renamed", "alice", nil); rec.Code != http.StatusOK {
		t.Fatalf("renamed project get status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/projects/customer-renamed", env.token, map[string]any{"bogus": true})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("unknown project field status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/projects/customer-renamed", env.token, map[string]any{})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("empty project patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, token := range []string{"alice", "bob", "dave"} {
		rec = env.request(t, http.MethodPatch, "/api/v1/projects/customer-renamed", token, map[string]any{"name": "nope"})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s project patch status=%d body=%s", token, rec.Code, rec.Body.String())
		}
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/projects/customer-renamed/repos/part-x", env.token, map[string]any{
		"slug": "part-renamed", "name": "Part Display", "description": "repo display",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	var repository model.Repository
	_ = json.Unmarshal(rec.Body.Bytes(), &repository)
	if repository.Slug != "part-renamed" || repository.Name != "Part Display" || repository.Description != "repo display" {
		t.Fatalf("patched repo = %+v", repository)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-renamed/repos/part-x", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("old repo slug status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-renamed/repos/part-renamed", "bob", nil); rec.Code != http.StatusOK {
		t.Fatalf("renamed repo get status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, token := range []string{"alice", "bob", "dave"} {
		rec = env.request(t, http.MethodPatch, "/api/v1/projects/customer-renamed/repos/part-renamed", token, map[string]any{"name": "nope"})
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s repo patch status=%d body=%s", token, rec.Code, rec.Body.String())
		}
	}
	// Config repository protection for rename/archive/delete.
	for _, tc := range []struct {
		method string
		path   string
		body   map[string]any
		code   int
		err    string
	}{
		{http.MethodPatch, "/api/v1/projects/customer-renamed/repos/.parametron", map[string]any{"slug": "cfg"}, http.StatusConflict, "config_repo_protected"},
		{http.MethodPost, "/api/v1/projects/customer-renamed/repos/.parametron/archive", nil, http.StatusConflict, "config_repo_protected"},
		{http.MethodDelete, "/api/v1/projects/customer-renamed/repos/.parametron?confirm=true&force=true", nil, http.StatusConflict, "config_repo_protected"},
	} {
		rec = env.request(t, tc.method, tc.path, env.token, tc.body)
		if rec.Code != tc.code || decodeErrorCode(t, rec) != tc.err {
			t.Fatalf("config protection %s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}

	// Repository archive read-only effects, default list exclusion, include_archived, unarchive.
	rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-renamed/repos/part-renamed/archive", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	var archived model.Repository
	_ = json.Unmarshal(rec.Body.Bytes(), &archived)
	if archived.ArchivedAt == nil {
		t.Fatalf("archived repo missing archivedAt: %+v", archived)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-renamed/repos/part-renamed/archive", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("idempotent archive repo status=%d", rec.Code)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-renamed/repos", env.token, nil)
	var reposResponse struct {
		Repositories []model.Repository `json:"repositories"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &reposResponse)
	for _, candidate := range reposResponse.Repositories {
		if candidate.ID == repoID {
			t.Fatalf("archived repo leaked default list: %+v", reposResponse.Repositories)
		}
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-renamed/repos?include_archived=true", env.token, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &reposResponse)
	foundArchived := false
	for _, candidate := range reposResponse.Repositories {
		if candidate.ID == repoID && candidate.ArchivedAt != nil {
			foundArchived = true
		}
	}
	if !foundArchived {
		t.Fatalf("archived repo missing include_archived list: %+v", reposResponse.Repositories)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-renamed/repos?include_archived=maybe", env.token, nil)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("bad include_archived status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/checkout", "alice", map[string]any{"paths": []string{"docs/a.txt"}}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "repository_archived" {
		t.Fatalf("archived checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/work-items", "alice", map[string]any{"issue_type": "defect", "title": "blocked"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "repository_archived" {
		t.Fatalf("archived issue status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/tree", "bob", nil); rec.Code != http.StatusOK {
		t.Fatalf("archived repo read tree status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-renamed/repos/part-renamed/unarchive", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("unarchive repo status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Project archive read-only effects, list exclusion/include, unarchive.
	rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-renamed/archive", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects", env.token, nil)
	var projectsResponse struct {
		Projects []model.Project `json:"projects"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &projectsResponse)
	for _, candidate := range projectsResponse.Projects {
		if candidate.Slug == "customer-renamed" {
			t.Fatalf("archived project leaked default list: %+v", projectsResponse.Projects)
		}
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects?include_archived=true", env.token, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &projectsResponse)
	foundArchivedProject := false
	for _, candidate := range projectsResponse.Projects {
		if candidate.Slug == "customer-renamed" && candidate.ArchivedAt != nil {
			foundArchivedProject = true
		}
	}
	if !foundArchivedProject {
		t.Fatalf("archived project missing include list: %+v", projectsResponse.Projects)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-renamed/repos", env.token, map[string]any{"slug": "blocked-repo"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "project_archived" {
		t.Fatalf("archived project create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/checkout", "alice", map[string]any{"paths": []string{"docs/a.txt"}}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "project_archived" {
		t.Fatalf("archived project checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-renamed/unarchive", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("unarchive project status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Repository delete active lock refusal, confirmation/body/query forms, slug reuse.
	rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-renamed/repos", env.token, map[string]any{"slug": "del-repo"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create del-repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	var delRepo model.Repository
	_ = json.Unmarshal(rec.Body.Bytes(), &delRepo)
	if rec = env.request(t, http.MethodDelete, "/api/v1/projects/customer-renamed/repos/del-repo?force=true", env.token, nil); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "confirmation_required" {
		t.Fatalf("delete repo missing confirm status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/repos/"+strconv.FormatInt(delRepo.ID, 10)+"/checkout", "alice", map[string]any{"paths": []string{"docs/a.txt"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout for lock status=%d body=%s", rec.Code, rec.Body.String())
	}
	var checkout struct {
		LockGroupID string `json:"lock_group_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &checkout)
	rec = env.request(t, http.MethodDelete, "/api/v1/projects/customer-renamed/repos/del-repo?confirm=true&force=true", env.token, nil)
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "repository_has_active_locks" {
		t.Fatalf("delete repo active lock status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodDelete, "/api/v1/repos/"+strconv.FormatInt(delRepo.ID, 10)+"/locks/"+checkout.LockGroupID, "alice", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("release checkout lock status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, token := range []string{"alice", "bob", "dave"} {
		rec = env.request(t, http.MethodDelete, "/api/v1/projects/customer-renamed/repos/del-repo?confirm=true&force=true", token, nil)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s delete repo status=%d body=%s", token, rec.Code, rec.Body.String())
		}
	}
	rec = env.request(t, http.MethodDelete, "/api/v1/projects/customer-renamed/repos/del-repo", env.token, map[string]any{"confirm": true, "force": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete repo body form status=%d body=%s", rec.Code, rec.Body.String())
	}
	var repoDelete model.RepositoryDeleteResult
	_ = json.Unmarshal(rec.Body.Bytes(), &repoDelete)
	if repoDelete.RepoID != delRepo.ID || repoDelete.Slug != "del-repo" || repoDelete.DeletedAt == "" {
		t.Fatalf("repo delete result = %+v", repoDelete)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-renamed/repos/del-repo", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted repo get status=%d", rec.Code)
	}
	rec = env.request(t, http.MethodDelete, "/api/v1/projects/customer-renamed/repos/del-repo?confirm=maybe", env.token, nil)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("invalid confirm query status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/customer-renamed/repos", env.token, map[string]any{"slug": "del-repo"}); rec.Code != http.StatusCreated {
		t.Fatalf("recreate deleted repo slug status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Project delete force/confirmation/body form, slug reuse, audit actions.
	if rec = env.request(t, http.MethodDelete, "/api/v1/projects/customer-renamed", env.token, nil); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "confirmation_required" {
		t.Fatalf("delete project missing confirm status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodDelete, "/api/v1/projects/customer-renamed?confirm=true", env.token, nil)
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "force_required" {
		t.Fatalf("delete project force required status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodDelete, "/api/v1/projects/customer-renamed", env.token, map[string]any{"confirm": true, "force": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("delete project body form status=%d body=%s", rec.Code, rec.Body.String())
	}
	var projectDelete model.ProjectDeleteResult
	_ = json.Unmarshal(rec.Body.Bytes(), &projectDelete)
	if projectDelete.ProjectID != project.ID && projectDelete.Slug != "customer-renamed" {
		t.Fatalf("project delete result = %+v", projectDelete)
	}
	if projectDelete.Slug != "customer-renamed" || !projectDelete.Forced || len(projectDelete.Repositories) < 2 || projectDelete.DeletedAt == "" {
		t.Fatalf("unexpected project delete result = %+v", projectDelete)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-renamed", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted project get status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "customer-renamed", "name": "Recreated"}); rec.Code != http.StatusCreated {
		t.Fatalf("recreate project slug status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, action := range []string{"project.updated", "project.archived", "project.unarchived", "project.deleted", "repo.updated", "repo.archived", "repo.unarchived", "repo.deleted"} {
		var count int
		if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(&count); err != nil || count == 0 {
			t.Fatalf("audit action %s count=%d err=%v", action, count, err)
		}
	}
	if strings.TrimSpace(projectDelete.DeletedAt) == "" {
		t.Fatal("missing deleted_at")
	}
}
