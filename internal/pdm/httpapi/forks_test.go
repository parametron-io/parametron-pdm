package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func TestForkAndTwoStageSyncHTTPFlow(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	owner, err := env.st.CreateUserWithRole(t.Context(), "owner", "owner@example.test", model.RoleManager)
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	dave, err := env.st.CreateUser(t.Context(), "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["owner-token"] = owner
	tokens["dave-token"] = dave
	// Create source project/repo and target project.
	rec := env.request(t, http.MethodPost, "/api/v1/projects", "owner-token", map[string]any{"slug": "library", "name": "Library"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create library status=%d body=%s", rec.Code, rec.Body.String())
	}
	sourceProject := decodeProject(t, rec)
	allowDirectDefaultBranchForAPI(t, env, "library")
	rec = env.request(t, http.MethodPost, "/api/v1/projects/library/repos", "owner-token", map[string]any{"slug": "part-x"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create source repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	sourceRepo := decodeRepository(t, rec)
	sourcePath := "/api/v1/repos/" + strconv.FormatInt(sourceRepo.ID, 10)
	seedHTTPMainCommit(t, env, sourceRepo.ID, "docs/a.txt", "fork-http-seed", []byte("base\n"))
	rec = env.request(t, http.MethodPost, "/api/v1/projects", "owner-token", map[string]any{"slug": "customer", "name": "Customer"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create customer status=%d", rec.Code)
	}
	allowDirectDefaultBranchForAPI(t, env, "customer")
	// Visibility rule and config repo protection.
	rec = env.request(t, http.MethodPost, sourcePath+"/fork", "owner-token", map[string]any{
		"project": "customer", "slug": "part-public", "visibility": "internal",
	})
	if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "fork_visibility_exceeds_source" {
		t.Fatalf("visibility fork status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/repos/"+strconv.FormatInt(sourceProject.ConfigRepoID, 10)+"/fork", "owner-token", map[string]any{
		"project": "customer", "slug": "config-fork",
	})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "config_repo_fork_prohibited" {
		t.Fatalf("config fork status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, sourcePath+"/fork", "dave-token", map[string]any{"project": "customer", "slug": "part-x-fork"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("outsider fork status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, sourcePath+"/fork", "owner-token", map[string]any{"project": "customer", "slug": "part-x-fork"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("fork status=%d body=%s", rec.Code, rec.Body.String())
	}
	var forked model.Repository
	if err := json.Unmarshal(rec.Body.Bytes(), &forked); err != nil || forked.ForkedFromRepoID == nil ||
		*forked.ForkedFromRepoID != sourceRepo.ID || forked.ForkedFromLabel != "library/part-x" ||
		forked.ForkedFromSHA == "" || forked.ProjectID == sourceRepo.ProjectID {
		t.Fatalf("forked repository = %+v err=%v", forked, err)
	}
	forkPath := "/api/v1/repos/" + strconv.FormatInt(forked.ID, 10)
	if rec = env.request(t, http.MethodPost, forkPath+"/sync/preview", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("outsider preview status=%d", rec.Code)
	}
	rec = env.request(t, http.MethodPost, forkPath+"/sync/preview", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	var plan model.RepoSyncPlan
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil || !plan.UpToDate || plan.Status != "previewed" || plan.SourceSHA != forked.ForkedFromSHA {
		t.Fatalf("up-to-date plan = %+v err=%v", plan, err)
	}
	if rec = env.request(t, http.MethodPost, forkPath+"/sync/apply", "owner-token", map[string]any{"plan_id": plan.ID, "confirm": false}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "sync_confirmation_required" {
		t.Fatalf("unconfirmed apply status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, forkPath+"/sync/apply", "owner-token", map[string]any{"plan_id": plan.ID, "confirm": true}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "sync_up_to_date" {
		t.Fatalf("up-to-date apply status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, forkPath+"/sync/plans/"+strconv.FormatInt(plan.ID, 10), "owner-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("get plan status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, forkPath+"/sync/plans/99999", "owner-token", nil); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "sync_plan_not_found" {
		t.Fatalf("missing plan status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Advance source and perform preview + confirmed apply opening PR/branch/snapshot.
	_ = commitHTTPBranchFile(t, env, "owner-token", sourceRepo.ID, "main", "docs/upstream.txt", "fork-http-upstream", []byte("upstream\n"), "add")
	rec = env.request(t, http.MethodPost, forkPath+"/sync/preview", "owner-token", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("sync preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &plan); err != nil || plan.UpToDate || len(plan.ChangedFiles) != 1 || len(plan.Commits) == 0 {
		t.Fatalf("sync plan = %+v err=%v", plan, err)
	}
	rec = env.request(t, http.MethodPost, forkPath+"/sync/apply", "owner-token", map[string]any{"plan_id": plan.ID, "confirm": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("sync apply status=%d body=%s", rec.Code, rec.Body.String())
	}
	var result service.SyncApplyResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.Plan.Status != "applied" ||
		result.Plan.ResultBranch == "" || result.Plan.SnapshotRef == "" || result.Plan.ResultPRNumber == nil ||
		result.PullRequest.SourceBranch != result.Plan.ResultBranch {
		t.Fatalf("sync apply result = %+v err=%v", result, err)
	}
	if rec = env.request(t, http.MethodGet, forkPath+"/branches/"+result.Plan.ResultBranch, "owner-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("sync branch get status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, forkPath+"/sync/preview", "owner-token", map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("preview after sync status=%d", rec.Code)
	}
}
