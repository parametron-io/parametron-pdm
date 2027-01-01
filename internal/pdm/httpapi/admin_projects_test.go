package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
)

func configureAdminProjectApprovals(t *testing.T, env testEnv, approvals int, askAgain bool) {
	t.Helper()
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = approvals
	settings.Defaults.Project.AskAgain = &askAgain
	if err := env.service.SaveServerSettings(context.Background(), env.user, settings, nil); err != nil {
		t.Fatalf("SaveServerSettings: %v", err)
	}
}

func adminProjectDetailHTTP(t *testing.T, env testEnv, slug string) model.AdminProjectDetail {
	t.Helper()
	rec := env.request(t, http.MethodGet, "/api/v1/admin/projects/"+slug, env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin project detail %s status=%d body=%s", slug, rec.Code, rec.Body.String())
	}
	var detail model.AdminProjectDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode admin project detail: %v", err)
	}
	return detail
}

func findAdminProjectRepository(t *testing.T, detail model.AdminProjectDetail, slug string) model.AdminProjectRepository {
	t.Helper()
	for _, repo := range detail.RepositoryList {
		if repo.Slug == slug {
			return repo
		}
	}
	t.Fatalf("repository %s not in admin detail: %+v", slug, detail.RepositoryList)
	return model.AdminProjectRepository{}
}

func TestAdminProjectsHTTPListDetailFieldsAndPermissions(t *testing.T) {
	env := newTestEnv(t)
	configureAdminProjectApprovals(t, env, 0, false)

	alice := adminCreateUserHTTP(t, env, map[string]any{
		"username": "alice", "email": "alice@example.test", "password": "AlicePass1!",
		"role": "manager", "must_change_password": false,
	})
	aliceID := adminCreateUserID(t, alice)
	bob := adminCreateUserHTTP(t, env, map[string]any{
		"username": "bob", "email": "bob@example.test", "password": "BobPass12!",
		"role": "member", "must_change_password": false,
	})
	bobID := adminCreateUserID(t, bob)
	dave := adminCreateUserHTTP(t, env, map[string]any{
		"username": "dave", "email": "dave@example.test", "password": "DavePass12!",
		"role": "member", "must_change_password": false,
	})
	daveID := adminCreateUserID(t, dave)

	aliceSession := loginWithPassword(t, env, "alice", "AlicePass1!")
	bobSession := loginWithPassword(t, env, "bob", "BobPass12!")
	daveSession := loginWithPassword(t, env, "dave", "DavePass12!")

	// Alice owns Alpha Project with one repository and two checked-in files.
	rec := env.request(t, http.MethodPost, "/api/v1/projects", aliceSession.Token, map[string]any{
		"slug": "alpha", "name": "Alpha Project", "visibility": "internal",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create alpha status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/alpha/repos", aliceSession.Token, map[string]any{"slug": "part-a"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create part-a status=%d body=%s", rec.Code, rec.Body.String())
	}
	repoID := decodeRepository(t, rec).ID
	seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "proj-seed-a", []byte("alpha\n"))
	seedHTTPMainCommit(t, env, repoID, "docs/b.txt", "proj-seed-b", []byte("beta\n"))
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	if rec := env.request(t, http.MethodPost, repoPath+"/checkout", aliceSession.Token, map[string]any{"paths": []string{"docs/a.txt"}}); rec.Code != http.StatusOK {
		t.Fatalf("alice checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Bob joins a team, checks out another file, then is disabled while holding it.
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/alpha/teams/mechanical/members", env.token, map[string]any{"user_ids": []int64{bobID}}); rec.Code != http.StatusOK {
		t.Fatalf("assign bob status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, repoPath+"/checkout", bobSession.Token, map[string]any{"paths": []string{"docs/b.txt"}}); rec.Code != http.StatusOK {
		t.Fatalf("bob checkout status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Bob owns archived Beta Project.
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "beta", "name": "Beta Project", "owner_id": bobID, "visibility": "private",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create beta status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/projects/beta/archive", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("archive beta status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/users/"+intString(bobID)+"/disable", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("disable bob status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Permissions: admin only, owners included in 403.
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/projects", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth list status=%d", rec.Code)
	}
	for _, token := range []string{aliceSession.Token, daveSession.Token} {
		if rec := env.request(t, http.MethodGet, "/api/v1/admin/projects", token, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("non-admin list status=%d body=%s", rec.Code, rec.Body.String())
		}
		if rec := env.request(t, http.MethodGet, "/api/v1/admin/projects/alpha", token, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("owner/non-admin detail status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/projects?bogus=1", env.token, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad query status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/projects?limit=1001", env.token, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad limit status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/v1/admin/projects?limit=10&offset=0", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin project list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list model.AdminProjectList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode admin project list: %v", err)
	}
	if list.Total != 2 || len(list.Projects) != 2 || list.Projects[0].Slug != "alpha" || list.Projects[1].Slug != "beta" {
		t.Fatalf("admin project list = %+v", list)
	}
	alpha := list.Projects[0]
	beta := list.Projects[1]
	if alpha.ID == 0 || alpha.Name != "Alpha Project" || alpha.Owner.ID != aliceID || alpha.Owner.Username != "alice" ||
		alpha.Owner.Disabled || alpha.Visibility != model.VisibilityInternal || alpha.Archived ||
		alpha.Repositories != 1 || alpha.MaxRepositories == nil || *alpha.MaxRepositories != 50 ||
		alpha.StorageUsedBytes <= 0 || alpha.StorageLimitBytes == nil || alpha.LastChangeAt == nil ||
		alpha.BlockedRepositories != 1 {
		t.Fatalf("alpha summary = %+v", alpha)
	}
	if beta.Owner.ID != bobID || beta.Owner.Username != "bob" || !beta.Owner.Disabled || !beta.Archived ||
		beta.Repositories != 0 || beta.StorageUsedBytes != 0 || beta.BlockedRepositories != 0 || beta.LastChangeAt == nil {
		t.Fatalf("beta summary = %+v", beta)
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/projects?limit=1&offset=1", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("paged list status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/projects/missing", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing detail status=%d body=%s", rec.Code, rec.Body.String())
	}

	detail := adminProjectDetailHTTP(t, env, "alpha")
	if detail.Approvals != 0 || detail.AskAgain {
		t.Fatalf("approvals detail = %+v", detail)
	}
	partA := findAdminProjectRepository(t, detail, "part-a")
	if partA.ID != repoID || partA.Name != "part-a" || partA.SizeBytes <= 0 ||
		partA.Visibility != model.VisibilityInternal || partA.Archived || partA.LastChangeAt == nil ||
		partA.MaxFileBytes == nil || !partA.DeleteMergedBranch {
		t.Fatalf("part-a detail = %+v", partA)
	}
	if len(partA.CheckedOut) != 2 {
		t.Fatalf("part-a checked_out = %+v", partA.CheckedOut)
	}
	byUser := map[string]model.AdminProjectCheckedOut{}
	for _, entry := range partA.CheckedOut {
		if entry.Since == "" || entry.UserID == 0 {
			t.Fatalf("checked_out missing since/user_id: %+v", entry)
		}
		byUser[entry.User] = entry
	}
	if byUser["alice"].UserID != aliceID || byUser["alice"].Disabled {
		t.Fatalf("alice checked_out = %+v aliceID=%d", byUser["alice"], aliceID)
	}
	if byUser["bob"].UserID != bobID || !byUser["bob"].Disabled {
		t.Fatalf("bob checked_out = %+v bobID=%d", byUser["bob"], bobID)
	}
	_ = daveID
}

func TestAdminProjectsHTTPPatchAllOrNothingOwnerAndControls(t *testing.T) {
	env := newTestEnv(t)
	configureAdminProjectApprovals(t, env, 0, true)

	alice := adminCreateUserHTTP(t, env, map[string]any{
		"username": "alice", "email": "alice@example.test", "password": "AlicePass1!",
		"role": "manager", "must_change_password": false,
	})
	aliceID := adminCreateUserID(t, alice)
	bob := adminCreateUserHTTP(t, env, map[string]any{
		"username": "bob", "email": "bob@example.test", "password": "BobPass12!",
		"role": "member", "must_change_password": false,
	})
	bobID := adminCreateUserID(t, bob)
	managerAtLimit := adminCreateUserHTTP(t, env, map[string]any{
		"username": "limitmgr", "email": "limitmgr@example.test", "password": "LimitPass1!",
		"role": "manager", "must_change_password": false,
	})
	managerID := adminCreateUserID(t, managerAtLimit)
	dave := adminCreateUserHTTP(t, env, map[string]any{
		"username": "dave", "email": "dave@example.test", "password": "DavePass12!",
		"role": "member", "must_change_password": false,
	})
	daveID := adminCreateUserID(t, dave)
	// Set manager's own limit to 1 and give them one project.
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(managerID), env.token, map[string]any{"project_limit": 1}); rec.Code != http.StatusOK {
		t.Fatalf("set manager limit status=%d body=%s", rec.Code, rec.Body.String())
	}
	managerSession := loginWithPassword(t, env, "limitmgr", "LimitPass1!")
	if rec := env.request(t, http.MethodPost, "/api/v1/projects", managerSession.Token, map[string]any{"slug": "already", "name": "Already"}); rec.Code != http.StatusCreated {
		t.Fatalf("manager project status=%d body=%s", rec.Code, rec.Body.String())
	}
	aliceSession := loginWithPassword(t, env, "alice", "AlicePass1!")
	bobSession := loginWithPassword(t, env, "bob", "BobPass12!")
	if rec := env.request(t, http.MethodPost, "/api/v1/projects", aliceSession.Token, map[string]any{"slug": "work", "name": "Work"}); rec.Code != http.StatusCreated {
		t.Fatalf("create work status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/projects/work/repos", aliceSession.Token, map[string]any{"slug": "part-a"}); rec.Code != http.StatusCreated {
		t.Fatalf("create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	var repoID int64
	{
		rec := env.request(t, http.MethodGet, "/api/v1/projects/work/repos/part-a", aliceSession.Token, nil)
		repoID = decodeRepository(t, rec).ID
	}
	seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "work-seed", []byte("work\n"))
	if rec := env.request(t, http.MethodPost, "/api/v1/users/"+intString(daveID)+"/disable", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("disable dave status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Non-admin owner gets 403 even for their own project.
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/projects/work", aliceSession.Token, map[string]any{"name": "Nope"}); rec.Code != http.StatusForbidden {
		t.Fatalf("owner admin patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Empty request and invalid values.
	for _, body := range []map[string]any{
		{}, {"max_repositories": 0}, {"storage_limit_bytes": -1},
		{"storage_limit_bytes": 1.5}, {"visibility": "secret"}, {"approvals": 0},
	} {
		rec := env.request(t, http.MethodPatch, "/api/v1/admin/projects/work", env.token, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid patch %+v status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	// All or nothing: valid name + disabled new owner rolls back.
	rec := env.request(t, http.MethodPatch, "/api/v1/admin/projects/work", env.token, map[string]any{
		"name": "ShouldNotApply", "owner_id": daveID,
	})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "user_disabled" {
		t.Fatalf("disabled owner patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	if detail := adminProjectDetailHTTP(t, env, "work"); detail.Name != "Work" || detail.Owner.ID != aliceID {
		t.Fatalf("rollback failed: %+v", detail)
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/projects/work", env.token, map[string]any{"owner_id": env.user.ID}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "server_account" {
		t.Fatalf("server account owner status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/projects/work", env.token, map[string]any{"owner_id": 99999}); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "user_not_found" {
		t.Fatalf("missing owner status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/projects/missing", env.token, map[string]any{"name": "x"}); rec.Code != http.StatusNotFound {
		t.Fatalf("missing project patch status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Successful full update: transfer to member bob and clear storage limit.
	rec = env.request(t, http.MethodPatch, "/api/v1/admin/projects/work", env.token, map[string]any{
		"name": "Renamed", "visibility": "internal", "owner_id": bobID,
		"storage_limit_bytes": nil, "max_repositories": 5,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	var updated model.AdminProjectDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil {
		t.Fatalf("decode patch response: %v", err)
	}
	if updated.Name != "Renamed" || updated.Visibility != model.VisibilityInternal || updated.Owner.ID != bobID ||
		updated.StorageLimitBytes != nil || updated.MaxRepositories == nil || *updated.MaxRepositories != 5 {
		t.Fatalf("updated detail = %+v", updated)
	}
	var auditActor int64
	var auditMeta string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT actor_id, metadata_json FROM audit_events WHERE action = 'project.updated' ORDER BY id DESC LIMIT 1`,
	).Scan(&auditActor, &auditMeta); err != nil || auditActor != env.user.ID || !strings.Contains(auditMeta, `"ownerId"`) {
		t.Fatalf("patch audit actor=%d meta=%s err=%v", auditActor, auditMeta, err)
	}

	// New owner can immediately do everything; former owner only via teams.
	if rec := env.request(t, http.MethodPost, "/api/v1/projects/work/repos", bobSession.Token, map[string]any{"slug": "bob-repo"}); rec.Code != http.StatusCreated {
		t.Fatalf("new owner create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/projects/work", aliceSession.Token, map[string]any{"name": "OldOwner"}); rec.Code != http.StatusForbidden {
		t.Fatalf("former owner update status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/projects/work/repos", aliceSession.Token, map[string]any{"slug": "old-repo"}); rec.Code != http.StatusForbidden {
		t.Fatalf("former owner create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Former owner added to read-only product-team keeps only team permissions.
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/work/teams/product-team/members", env.token, map[string]any{"user_ids": []int64{aliceID}}); rec.Code != http.StatusOK {
		t.Fatalf("assign former owner team status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/projects/work/repos/part-a", aliceSession.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("former owner read via team status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/projects/work/repos/part-a", aliceSession.Token, map[string]any{"name": "Nope"}); rec.Code != http.StatusForbidden {
		t.Fatalf("former owner team write status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Member/manager at their project limit can still receive ownership.
	rec = env.request(t, http.MethodPatch, "/api/v1/admin/projects/work", env.token, map[string]any{"owner_id": managerID})
	if rec.Code != http.StatusOK {
		t.Fatalf("manager at limit owner status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Visibility ceiling failure rolls back the rest of the same PATCH.
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "pub", "name": "Public", "visibility": "public",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create pub status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/pub/repos", env.token, map[string]any{"slug": "fixed", "visibility": "public"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create fixed repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/admin/projects/pub", env.token, map[string]any{
		"name": "ShouldRollback", "visibility": "private",
	})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "visibility_exceeds_project" {
		t.Fatalf("visibility ceiling patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	if detail := adminProjectDetailHTTP(t, env, "pub"); detail.Name != "Public" || detail.Visibility != model.VisibilityPublic {
		t.Fatalf("visibility rollback detail = %+v", detail)
	}
}

func TestAdminProjectsHTTPReleaseLocksAndRepositorySizeChanges(t *testing.T) {
	env := newTestEnv(t)
	configureAdminProjectApprovals(t, env, 0, true)
	alice := adminCreateUserHTTP(t, env, map[string]any{
		"username": "alice", "email": "alice@example.test", "password": "AlicePass1!",
		"role": "manager", "must_change_password": false,
	})
	aliceID := adminCreateUserID(t, alice)
	bob := adminCreateUserHTTP(t, env, map[string]any{
		"username": "bob", "email": "bob@example.test", "password": "BobPass12!",
		"role": "member", "must_change_password": false,
	})
	bobID := adminCreateUserID(t, bob)
	aliceSession := loginWithPassword(t, env, "alice", "AlicePass1!")
	bobSession := loginWithPassword(t, env, "bob", "BobPass12!")

	if rec := env.request(t, http.MethodPost, "/api/v1/projects", aliceSession.Token, map[string]any{"slug": "work", "name": "Work"}); rec.Code != http.StatusCreated {
		t.Fatalf("create work status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := env.request(t, http.MethodPost, "/api/v1/projects/work/repos", aliceSession.Token, map[string]any{"slug": "part-a"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create part-a status=%d body=%s", rec.Code, rec.Body.String())
	}
	repoID := decodeRepository(t, rec).ID
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	small := []byte("small content\n")
	mainCommit := seedHTTPMainCommit(t, env, repoID, "docs/small.txt", "small-seed", small)
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/work/teams/mechanical/members", env.token, map[string]any{"user_ids": []int64{bobID}}); rec.Code != http.StatusOK {
		t.Fatalf("assign bob status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, repoPath+"/checkout", bobSession.Token, map[string]any{"paths": []string{"docs/small.txt"}}); rec.Code != http.StatusOK {
		t.Fatalf("bob checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/users/"+intString(bobID)+"/disable", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("disable bob status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail := adminProjectDetailHTTP(t, env, "work")
	if detail.BlockedRepositories != 1 {
		t.Fatalf("blocked repositories before release = %d", detail.BlockedRepositories)
	}
	repoBeforeRelease := findAdminProjectRepository(t, detail, "part-a")
	if len(repoBeforeRelease.CheckedOut) != 1 || !repoBeforeRelease.CheckedOut[0].Disabled {
		t.Fatalf("checked_out before release = %+v", repoBeforeRelease.CheckedOut)
	}

	releasePath := "/api/v1/admin/projects/work/repositories/part-a/release"
	if rec := env.request(t, http.MethodPost, releasePath, aliceSession.Token, map[string]any{"user_id": bobID}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin release status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, releasePath, env.token, map[string]any{"user_id": bobID, "bogus": 1}); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad release field status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, releasePath, env.token, map[string]any{"user_id": 0}); rec.Code != http.StatusBadRequest {
		t.Fatalf("zero user release status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/projects/work/repositories/missing/release", env.token, map[string]any{"user_id": bobID}); rec.Code != http.StatusNotFound {
		t.Fatalf("missing repo release status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, releasePath, env.token, map[string]any{"user_id": bobID})
	if rec.Code != http.StatusOK {
		t.Fatalf("release status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail = adminProjectDetailHTTP(t, env, "work")
	if detail.BlockedRepositories != 0 || len(findAdminProjectRepository(t, detail, "part-a").CheckedOut) != 0 {
		t.Fatalf("detail after release = %+v", detail)
	}
	if rec := env.request(t, http.MethodPost, releasePath, env.token, map[string]any{"user_id": bobID}); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "not_checked_out" {
		t.Fatalf("second release status=%d body=%s", rec.Code, rec.Body.String())
	}
	var releaseActor int64
	var releaseMeta string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT actor_id, metadata_json FROM audit_events WHERE action = 'repo.lock_released' ORDER BY id DESC LIMIT 1`,
	).Scan(&releaseActor, &releaseMeta); err != nil || releaseActor != env.user.ID || !strings.Contains(releaseMeta, `"targetUserId"`) {
		t.Fatalf("release audit actor=%d meta=%s err=%v", releaseActor, releaseMeta, err)
	}
	if _, err := env.objects.Stat(context.Background(), shaHexHTTP(small)); err != nil {
		t.Fatalf("released user's stored file was touched: %v", err)
	}

	// Released active user's next check-in fails with the existing lock error.
	if rec := env.request(t, http.MethodPost, repoPath+"/checkout", aliceSession.Token, map[string]any{"paths": []string{"docs/new.txt"}}); rec.Code != http.StatusOK {
		t.Fatalf("alice checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, releasePath, env.token, map[string]any{"user_id": aliceID}); rec.Code != http.StatusOK {
		t.Fatalf("release alice status=%d body=%s", rec.Code, rec.Body.String())
	}
	newContent := []byte("released checkin attempt\n")
	newDigest := shaHexHTTP(newContent)
	rec = env.request(t, http.MethodPost, repoPath+"/objects", aliceSession.Token, map[string]any{"sha256": newDigest, "size_bytes": len(newContent)})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload target status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Upload object directly through API storage using presigned URL.
	var uploadTarget struct {
		UploadURL string `json:"upload_url"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &uploadTarget); err != nil {
		t.Fatalf("decode upload target: %v", err)
	}
	uploadURL, err := url.Parse(uploadTarget.UploadURL)
	if err != nil {
		t.Fatalf("parse upload url: %v", err)
	}
	if put := rawRequest(env, http.MethodPut, uploadURL.RequestURI(), newContent); put.Code != http.StatusOK {
		t.Fatalf("upload status=%d body=%s", put.Code, put.Body.String())
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkin", aliceSession.Token, map[string]any{
		"base_commit_sha": mainCommit, "idempotency_key": "released-attempt",
		"changes": []map[string]any{{"path": "docs/new.txt", "action": "add", "sha256": newDigest}},
	})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "lock_not_held" {
		t.Fatalf("released checkin status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Size stays right after branch check-in, branch delete, and repository delete.
	if err := env.service.MeasureMarkedRepositories(context.Background()); err != nil {
		t.Fatalf("measure after seed: %v", err)
	}
	detail = adminProjectDetailHTTP(t, env, "work")
	repoMain := findAdminProjectRepository(t, detail, "part-a")
	if repoMain.SizeBytes <= int64(len(small)) {
		t.Fatalf("size after checkin = %d, want > file size %d", repoMain.SizeBytes, len(small))
	}
	beforeBranch := repoMain.SizeBytes
	rec = env.request(t, http.MethodPost, repoPath+"/branches", aliceSession.Token, map[string]any{"name": "feature", "start_point": "main"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create feature branch status=%d body=%s", rec.Code, rec.Body.String())
	}
	big := []byte(strings.Repeat("branch-content-", 300))
	bigDigest := shaHexHTTP(big)
	rec = env.request(t, http.MethodPost, repoPath+"/objects", aliceSession.Token, map[string]any{"sha256": bigDigest, "size_bytes": len(big)})
	if rec.Code != http.StatusOK {
		t.Fatalf("branch upload target status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &uploadTarget); err != nil {
		t.Fatalf("decode branch upload target: %v", err)
	}
	uploadURL, _ = url.Parse(uploadTarget.UploadURL)
	if put := rawRequest(env, http.MethodPut, uploadURL.RequestURI(), big); put.Code != http.StatusOK {
		t.Fatalf("branch upload status=%d body=%s", put.Code, put.Body.String())
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", aliceSession.Token, map[string]any{"branch": "feature", "paths": []string{"docs/big.txt"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("branch checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	var checkoutResponse struct {
		BaseCommitSHA string `json:"base_commit_sha"`
		LockGroupID   string `json:"lock_group_id"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &checkoutResponse); err != nil {
		t.Fatalf("decode branch checkout: %v", err)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkin", aliceSession.Token, map[string]any{
		"branch": "feature", "base_commit_sha": checkoutResponse.BaseCommitSHA, "idempotency_key": "feature-big",
		"changes": []map[string]any{{"path": "docs/big.txt", "action": "add", "sha256": bigDigest}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("feature checkin status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := env.service.MeasureMarkedRepositories(context.Background()); err != nil {
		t.Fatalf("measure with branch: %v", err)
	}
	withBranch := findAdminProjectRepository(t, adminProjectDetailHTTP(t, env, "work"), "part-a").SizeBytes
	if withBranch <= beforeBranch {
		t.Fatalf("size with branch %d <= before %d", withBranch, beforeBranch)
	}
	if rec := env.request(t, http.MethodDelete, repoPath+"/branches/feature", aliceSession.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete feature branch status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := env.service.MeasureMarkedRepositories(context.Background()); err != nil {
		t.Fatalf("measure after branch delete: %v", err)
	}
	afterBranchDelete := findAdminProjectRepository(t, adminProjectDetailHTTP(t, env, "work"), "part-a").SizeBytes
	if afterBranchDelete >= withBranch || afterBranchDelete < beforeBranch {
		t.Fatalf("size after branch delete = %d, want between %d and %d", afterBranchDelete, beforeBranch, withBranch)
	}

	// Second repository contributes to project storage and disappears on delete.
	rec = env.request(t, http.MethodPost, "/api/v1/projects/work/repos", aliceSession.Token, map[string]any{"slug": "part-b"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create part-b status=%d body=%s", rec.Code, rec.Body.String())
	}
	repoB := decodeRepository(t, rec).ID
	contentB := []byte("repository b unique content\n")
	seedHTTPMainCommit(t, env, repoB, "docs/b.txt", "repo-b-seed", contentB)
	beforeDelete := adminProjectDetailHTTP(t, env, "work")
	if beforeDelete.Repositories != 2 || beforeDelete.StorageUsedBytes < int64(len(contentB)) {
		t.Fatalf("detail before repo delete = %+v", beforeDelete)
	}
	if rec := env.request(t, http.MethodDelete, "/api/v1/projects/work/repos/part-b?confirm=true&force=true", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("DeleteRepository part-b status=%d body=%s", rec.Code, rec.Body.String())
	}
	afterDelete := adminProjectDetailHTTP(t, env, "work")
	if afterDelete.Repositories != 1 || len(afterDelete.RepositoryList) != 2 ||
		findAdminProjectRepository(t, afterDelete, "part-a").ID != repoID ||
		afterDelete.StorageUsedBytes >= beforeDelete.StorageUsedBytes ||
		beforeDelete.StorageUsedBytes-afterDelete.StorageUsedBytes < int64(len(contentB)) {
		t.Fatalf("detail after repo delete = %+v", afterDelete)
	}
	_ = repoB
}

func TestAdminProjectsListPerformance500ProjectsWith10Repositories(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := env.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	insertProject, err := tx.PrepareContext(ctx, `INSERT INTO projects
		(slug, name, owner_id, visibility, config_repo_id, degraded_policy, storage_quota_bytes, max_repositories, created_at, last_change_at)
		VALUES (?, ?, ?, 'private', NULL, 0, ?, 50, ?, ?)`)
	if err != nil {
		t.Fatalf("prepare project insert: %v", err)
	}
	insertRepo, err := tx.PrepareContext(ctx, `INSERT INTO repositories
		(project_id, slug, name, description, default_branch, visibility, visibility_follows_project, max_file_bytes, delete_merged_branch, is_config_repo, created_at, git_size_bytes, size_measure_mark, last_change_at)
		VALUES (?, ?, ?, '', 'main', 'private', 0, NULL, 1, 0, ?, 0, 0, ?)`)
	if err != nil {
		t.Fatalf("prepare repo insert: %v", err)
	}
	insertLFS, err := tx.PrepareContext(ctx, `INSERT INTO lfs_objects (repo_id, sha256, size_bytes, storage_key, created_at) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		t.Fatalf("prepare lfs insert: %v", err)
	}
	for p := 0; p < 500; p++ {
		res, err := insertProject.ExecContext(ctx, fmt.Sprintf("proj-%03d", p), fmt.Sprintf("Project %03d", p), env.user.ID, int64(20)*1024*1024*1024, now, now)
		if err != nil {
			t.Fatalf("insert project %d: %v", p, err)
		}
		projectID, _ := res.LastInsertId()
		for r := 0; r < 10; r++ {
			res, err := insertRepo.ExecContext(ctx, projectID, fmt.Sprintf("repo-%02d", r), fmt.Sprintf("Repo %02d", r), now, now)
			if err != nil {
				t.Fatalf("insert repo %d/%d: %v", p, r, err)
			}
			repoID, _ := res.LastInsertId()
			for f := 0; f < 100; f++ {
				sha := fmt.Sprintf("%064x", p*1000+r*100+f+1)
				if _, err := insertLFS.ExecContext(ctx, repoID, sha, 1024, sha[:2]+"/"+sha, now); err != nil {
					t.Fatalf("insert lfs %d/%d/%d: %v", p, r, f, err)
				}
			}
		}
	}
	for _, stmt := range []interface{ Close() error }{insertProject, insertRepo, insertLFS} {
		_ = stmt.Close()
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}
	start := time.Now()
	rec := env.request(t, http.MethodGet, "/api/v1/admin/projects?limit=50", env.token, nil)
	elapsed := time.Since(start)
	if rec.Code != http.StatusOK {
		t.Fatalf("performance list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list model.AdminProjectList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode performance list: %v", err)
	}
	if list.Total != 500 || len(list.Projects) != 50 {
		t.Fatalf("performance list total=%d len=%d", list.Total, len(list.Projects))
	}
	for _, project := range list.Projects {
		if project.StorageUsedBytes != 100*10*1024 {
			t.Fatalf("page project storage_used_bytes=%d want %d", project.StorageUsedBytes, 100*10*1024)
		}
	}
	limit := time.Second
	if raceDetectorEnabled {
		// Race instrumentation slows SQL aggregation substantially; keep a
		// generous bound while still catching accidental per-row Git/storage
		// work in race runs.
		limit = 15 * time.Second
	}
	if elapsed >= limit {
		t.Fatalf("admin project list page 50 of 500x10x100 took %v, want under %s", elapsed, limit)
	}
	t.Logf("admin project list page 50 of 500 projects x 10 repos x 100 files took %v", elapsed)
}
