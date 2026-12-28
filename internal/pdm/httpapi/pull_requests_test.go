package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
)

func commitHTTPBranchFile(t *testing.T, env testEnv, token string, repoID int64, branch, path, key string, content []byte, action string) string {
	t.Helper()
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	digest := shaHexHTTP(content)
	rec := env.request(t, http.MethodPost, repoPath+"/objects", token, map[string]any{
		"sha256": digest, "size_bytes": len(content),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload target status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var target uploadTargetHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &target); err != nil {
		t.Fatalf("decode upload target: %v", err)
	}
	uploadURL, err := url.Parse(target.UploadURL)
	if err != nil {
		t.Fatalf("parse upload url: %v", err)
	}
	if put := rawRequest(env, http.MethodPut, uploadURL.RequestURI(), content); put.Code != http.StatusOK {
		t.Fatalf("presigned PUT status = %d", put.Code)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", token, map[string]any{"branch": branch, "paths": []string{path}})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkout checkoutResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode checkout: %v", err)
	}
	change := map[string]any{"path": path, "action": action}
	if action != "delete" {
		change["sha256"] = digest
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkin", token, map[string]any{
		"branch": branch, "base_commit_sha": checkout.BaseCommitSHA, "idempotency_key": key,
		"changes": []map[string]any{change},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkin status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkin checkinResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkin); err != nil {
		t.Fatalf("decode checkin: %v", err)
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+checkout.LockGroupID, token, nil); rec.Code != http.StatusOK {
		t.Fatalf("release lock status = %d", rec.Code)
	}
	return checkin.CommitSHA
}

func TestPullRequestHTTPFlowAndConfigGating(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	users := map[string]model.User{}
	for _, username := range []string{"alice", "bob", "carol", "dave"} {
		user, err := env.st.CreateUser(ctx, username, username+"@example.test", false)
		if err != nil {
			t.Fatalf("CreateUser(%s): %v", username, err)
		}
		users[username] = user
		tokens[username+"-token"] = user
	}
	alice, bob, carol, dave := users["alice"], users["bob"], users["carol"], users["dave"]
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	for team, userID := range map[string]int64{"mechanical": alice.ID, "product-team": bob.ID, "managers": carol.ID} {
		if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/"+team+"/members", env.token, map[string]any{
			"user_ids": []int64{userID},
		}); rec.Code != http.StatusOK {
			t.Fatalf("assign %s: %d %s", team, rec.Code, rec.Body.String())
		}
	}
	_ = seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "main-seed", []byte("alpha\n"))
	if rec := env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{"name": "feature"}); rec.Code != http.StatusCreated {
		t.Fatalf("create feature branch: %d %s", rec.Code, rec.Body.String())
	}
	featureHead1 := commitHTTPBranchFile(t, env, env.token, repoID, "feature", "docs/feature.txt", "api-feature-1", []byte("feature\n"), "add")

	// Create PR through dedicated endpoint as mechanical member.
	rec := env.request(t, http.MethodPost, repoPath+"/pull-requests", "alice-token", map[string]any{
		"title": "Feature PR", "body": "body", "source_branch": "feature", "target_branch": "main", "labels": []string{"bug"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create PR status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != repoPath+"/pull-requests/1" {
		t.Fatalf("PR Location = %q", loc)
	}
	var pr model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil {
		t.Fatalf("decode PR: %v", err)
	}
	if pr.Number != 1 || pr.Kind != "pr" || pr.State != "open" || pr.SourceBranch != "feature" ||
		pr.TargetBranch != "main" || pr.HeadSHA != featureHead1 || pr.AuthorID != alice.ID {
		t.Fatalf("unexpected PR: %+v", pr)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/pull-requests", "bob-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("bob list PRs status = %d", rec.Code)
	}
	var prList struct {
		WorkItems []model.WorkItem `json:"work_items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &prList); err != nil || len(prList.WorkItems) != 1 || prList.WorkItems[0].Number != 1 {
		t.Fatalf("PR list = %+v err=%v", prList, err)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/pull-requests/1", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave get PR status = %d, want 403", rec.Code)
	}

	// Head tracking reflects new source branch commits.
	featureHead2 := commitHTTPBranchFile(t, env, env.token, repoID, "feature", "docs/feature2.txt", "api-feature-2", []byte("feature2\n"), "add")
	rec = env.request(t, http.MethodGet, repoPath+"/pull-requests/1", "bob-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get PR status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil || pr.HeadSHA != featureHead2 {
		t.Fatalf("tracked PR head = %+v err=%v, want %q", pr, err, featureHead2)
	}

	// Reviews: RBAC, validation, list, events.
	if rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/1/reviews", "alice-token", map[string]any{"status": "approved"}); rec.Code != http.StatusForbidden {
		t.Fatalf("alice review status = %d, want 403", rec.Code)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/1/reviews", "carol-token", map[string]any{"status": "approved", "body": "lgtm"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("carol review status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var review model.WorkItemReview
	if err := json.Unmarshal(rec.Body.Bytes(), &review); err != nil || review.Status != "approved" ||
		review.CommitSHA != featureHead2 || review.ReviewerUsername != "carol" || review.Body != "lgtm" {
		t.Fatalf("review = %+v err=%v", review, err)
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/1/reviews", "carol-token", map[string]any{"status": "lgtm"}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_review" {
		t.Fatalf("invalid review status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, repoPath+"/pull-requests/1/reviews", "bob-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list reviews status = %d", rec.Code)
	}
	var reviewList struct {
		Reviews []model.WorkItemReview `json:"reviews"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reviewList); err != nil || len(reviewList.Reviews) != 1 {
		t.Fatalf("review list = %+v err=%v", reviewList, err)
	}

	// Close/reopen via work-items endpoints.
	if rec = env.request(t, http.MethodPost, repoPath+"/work-items/1/close", "alice-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("close PR status = %d", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/work-items/1/reopen", "alice-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("reopen PR status = %d", rec.Code)
	}

	// Conflict flow: diverged main/conflict branch text adds require resolution.
	if rec = env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{"name": "conflict"}); rec.Code != http.StatusCreated {
		t.Fatalf("create conflict branch: %d", rec.Code)
	}
	_ = commitHTTPBranchFile(t, env, env.token, repoID, "conflict", "docs/a.txt", "branch-conflict-a", []byte("branch-a\n"), "modify")
	rec = env.request(t, http.MethodPost, repoPath+"/pull-requests", env.token, map[string]any{
		"title": "Conflict PR", "source_branch": "conflict", "target_branch": "main",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create conflict PR status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	// Advance main through an approved PR (direct default-branch check-in is
	// blocked under the default needed: 1 approval policy).
	if rec = env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{"name": "main-advance"}); rec.Code != http.StatusCreated {
		t.Fatalf("create main-advance branch: %d", rec.Code)
	}
	_ = commitHTTPBranchFile(t, env, env.token, repoID, "main-advance", "docs/a.txt", "main-conflict-a", []byte("main-a\n"), "modify")
	if rec = env.request(t, http.MethodPost, repoPath+"/pull-requests", env.token, map[string]any{
		"title": "Advance main", "source_branch": "main-advance", "target_branch": "main",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create main-advance PR status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/3/reviews", "carol-token", map[string]any{"status": "approved"}); rec.Code != http.StatusCreated {
		t.Fatalf("main-advance PR approval status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/3/release", env.token, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("main-advance PR release status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/2/reviews", env.token, map[string]any{"status": "approved"}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "self_review_not_allowed" {
		t.Fatalf("author self-approval status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/2/release", env.token, map[string]any{})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "approval_required" {
		t.Fatalf("release before approval status=%d body=%s", rec.Code, rec.Body.String())
	}
	var approvalEnvelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &approvalEnvelope); err != nil || approvalEnvelope.Error.Details["required"] != float64(1) || approvalEnvelope.Error.Details["valid"] != float64(0) {
		t.Fatalf("approval_required details = %+v err=%v", approvalEnvelope.Error.Details, err)
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/2/reviews", "carol-token", map[string]any{"status": "approved"}); rec.Code != http.StatusCreated {
		t.Fatalf("conflict PR approval status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/2/release", env.token, map[string]any{}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "merge_conflict" {
		t.Fatalf("conflict release status=%d body=%s", rec.Code, rec.Body.String())
	}
	var conflictEnvelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &conflictEnvelope); err != nil || conflictEnvelope.Error.Details["conflicts"] == nil {
		t.Fatalf("missing conflicts details: %+v err=%v", conflictEnvelope, err)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/2/release", env.token, map[string]any{"resolution": "source"})
	if rec.Code != http.StatusOK {
		t.Fatalf("resolved release status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var conflictPR model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &conflictPR); err != nil || conflictPR.State != "released" {
		t.Fatalf("conflict PR release = %+v err=%v", conflictPR, err)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/branches/conflict", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("conflict source branch get status = %d, want 404", rec.Code)
	}

	// Release feature PR: forbidden for manager carol (no check-in permission); allowed for alice (check-in permission).
	if rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/1/release", "carol-token", map[string]any{}); rec.Code != http.StatusForbidden {
		t.Fatalf("carol release status = %d, want 403", rec.Code)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/1/release", "alice-token", map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("alice release status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var released model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &released); err != nil || released.State != "released" ||
		released.HeadSHA != featureHead2 || len(released.Reviews) != 1 {
		t.Fatalf("released PR = %+v err=%v", released, err)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/branches/feature", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("feature branch get status = %d, want 404 (cleanup)", rec.Code)
	}

	// Config repository gating over HTTP.
	rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-a", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get project status = %d", rec.Code)
	}
	project := decodeProject(t, rec)
	if project.ConfigRepoID <= 0 {
		t.Fatalf("missing config repo id: %+v", project)
	}
	configPath := "/api/v1/repos/" + strconv.FormatInt(project.ConfigRepoID, 10)
	rec = env.request(t, http.MethodGet, configPath+"/branches/main", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("config main branch status = %d", rec.Code)
	}
	var configMain model.Branch
	if err := json.Unmarshal(rec.Body.Bytes(), &configMain); err != nil || configMain.HeadCommitSHA == "" {
		t.Fatalf("config main branch = %+v err=%v", configMain, err)
	}
	badDigest := shaHexHTTP([]byte("direct"))
	if rec = env.request(t, http.MethodPost, configPath+"/checkin", env.token, map[string]any{
		"base_commit_sha": configMain.HeadCommitSHA, "idempotency_key": "direct-config",
		"changes": []map[string]any{{"path": "policies/lock.yaml", "action": "modify", "sha256": badDigest}},
	}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "config_repo_pr_required" {
		t.Fatalf("direct config checkin status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, configPath+"/branches", env.token, map[string]any{"name": "cfg-feature", "start_point": "main"}); rec.Code != http.StatusCreated {
		t.Fatalf("create config branch status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	defaultFiles, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	lockPolicy := strings.Replace(string(defaultFiles["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 48", 1)
	if lockPolicy == string(defaultFiles["policies/lock.yaml"]) {
		t.Fatal("failed to change lock policy fixture")
	}
	configCommit := commitHTTPBranchFile(t, env, env.token, project.ConfigRepoID, "cfg-feature", "policies/lock.yaml", "config-feature-1", []byte(lockPolicy), "modify")
	rec = env.request(t, http.MethodPost, configPath+"/pull-requests", env.token, map[string]any{
		"title": "Config update", "source_branch": "cfg-feature", "target_branch": "main",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create config PR status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var configPR model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &configPR); err != nil || configPR.Number != 1 || configPR.Kind != "pr" {
		t.Fatalf("config PR = %+v err=%v", configPR, err)
	}
	// Config PR needs approved policy-admin review before release.
	if rec = env.request(t, http.MethodPost, configPath+"/pull-requests/1/release", env.token, map[string]any{}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "approval_required" {
		t.Fatalf("config release without approval status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, configPath+"/pull-requests/1/reviews", "carol-token", map[string]any{"status": "approved"}); rec.Code != http.StatusForbidden {
		t.Fatalf("carol config review status = %d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, configPath+"/pull-requests/1/reviews", env.token, map[string]any{"status": "approved"}); rec.Code != http.StatusCreated {
		t.Fatalf("owner config review status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, configPath+"/pull-requests/1/release", env.token, map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("config release status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var configReleased model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &configReleased); err != nil || configReleased.State != "released" {
		t.Fatalf("config release = %+v err=%v", configReleased, err)
	}
	if rec = env.request(t, http.MethodGet, configPath+"/branches/cfg-feature", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("config source branch cleanup status = %d", rec.Code)
	}
	rec = env.request(t, http.MethodGet, configPath+"/branches/main", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("config main branch after release status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &configMain); err != nil || configMain.HeadCommitSHA != configCommit {
		t.Fatalf("config main head = %q want %q err=%v", configMain.HeadCommitSHA, configCommit, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/customer-a", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get project after config release status = %d", rec.Code)
	}
	loadedProject := decodeProject(t, rec)
	if loadedProject.DegradedPolicy {
		t.Fatalf("project degraded after valid config PR release: %+v", loadedProject)
	}
	// Events include pr.opened/pr.review_submitted/pr.approved/pr.merged.
	var eventCount int
	if err := env.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action IN ('pr.opened','pr.review_submitted','pr.approved','pr.merged')`,
	).Scan(&eventCount); err != nil || eventCount < 7 {
		t.Fatalf("PR event count = %d err=%v, want >= 7", eventCount, err)
	}
	_ = dave
}
