package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
)

func TestPullRequestMergeabilityHTTPDetailListGuardAndReleaseMatch(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	carol, err := env.st.CreateUser(ctx, "carol", "carol@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser carol: %v", err)
	}
	bob, err := env.st.CreateUser(ctx, "bob", "bob@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	tokens["carol-token"] = carol
	tokens["bob-token"] = bob
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	for team, userID := range map[string]int64{"managers": carol.ID, "product-team": bob.ID} {
		if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/"+team+"/members", env.token, map[string]any{
			"user_ids": []int64{userID},
		}); rec.Code != http.StatusOK {
			t.Fatalf("assign %s status=%d body=%s", team, rec.Code, rec.Body.String())
		}
	}
	_ = seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "http-merge-main", []byte("alpha\n"))
	if rec := env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{
		"name": "feature", "start_point": "main",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create feature branch status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = commitHTTPBranchFile(t, env, env.token, repoID, "feature", "docs/feature.txt", "http-merge-feature", []byte("feature\n"), "add")
	rec := env.request(t, http.MethodPost, repoPath+"/pull-requests", env.token, map[string]any{
		"title": "Mergeability PR", "source_branch": "feature", "target_branch": "main",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create PR status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pr model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil || pr.Number <= 0 {
		t.Fatalf("decode PR = %+v err=%v", pr, err)
	}
	prPath := repoPath + "/pull-requests/" + strconv.Itoa(pr.Number)
	if rec = env.request(t, http.MethodPost, prPath+"/reviews", "carol-token", map[string]any{"status": "approved"}); rec.Code != http.StatusCreated {
		t.Fatalf("carol approval status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPatch, repoPath+"/metadata", env.token, map[string]any{"status": "in-review"}); rec.Code != http.StatusOK {
		t.Fatalf("set in-review status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{"paths": []string{"docs/a.txt"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout for lock status=%d body=%s", rec.Code, rec.Body.String())
	}
	var lockCheckout checkoutResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &lockCheckout); err != nil || lockCheckout.LockGroupID == "" {
		t.Fatalf("decode lock checkout = %+v err=%v", lockCheckout, err)
	}

	// Detail response includes viewer-specific mergeability with ordered blockers.
	rec = env.request(t, http.MethodGet, prPath, env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get PR detail status=%d", rec.Code)
	}
	var detail model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || detail.Mergeability == nil {
		t.Fatalf("detail mergeability = %+v err=%v", detail.Mergeability, err)
	}
	var workflowBlocker *model.PullRequestBlocker
	for i := range detail.Mergeability.Blockers {
		if detail.Mergeability.Blockers[i].Code == "workflow_guard_failed" {
			workflowBlocker = &detail.Mergeability.Blockers[i]
		}
	}
	if workflowBlocker == nil || workflowBlocker.Details["workflow"] != "repo-lifecycle" || workflowBlocker.Details["event"] != "pr.merged" ||
		workflowBlocker.Details["rule"] != "approve-release" || workflowBlocker.Details["guard"] != "locks_empty" {
		t.Fatalf("workflow mergeability blocker = %+v", workflowBlocker)
	}
	// Another viewer who can see the PR sees forbidden as an additional blocker.
	rec = env.request(t, http.MethodGet, prPath, "bob-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob get PR detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	var viewerDetail model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &viewerDetail); err != nil || viewerDetail.Mergeability == nil {
		t.Fatalf("viewer detail mergeability = %+v err=%v", viewerDetail.Mergeability, err)
	}
	hasForbidden := false
	for _, blocker := range viewerDetail.Mergeability.Blockers {
		if blocker.Code == "forbidden" {
			hasForbidden = true
		}
	}
	if !hasForbidden {
		t.Fatalf("viewer without merge permission missing forbidden blocker: %+v", viewerDetail.Mergeability)
	}

	// List responses never include mergeability/conflict computation.
	rec = env.request(t, http.MethodGet, repoPath+"/pull-requests", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list PRs status=%d", rec.Code)
	}
	var listRaw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &listRaw); err != nil {
		t.Fatalf("decode list raw: %v", err)
	}
	items, ok := listRaw["work_items"].([]any)
	if !ok || len(items) != 1 {
		t.Fatalf("list items = %#v", listRaw["work_items"])
	}
	itemMap, ok := items[0].(map[string]any)
	if !ok {
		t.Fatalf("list item type = %T", items[0])
	}
	if _, present := itemMap["mergeability"]; present {
		t.Fatalf("PR list item must not include mergeability: %#v", itemMap)
	}

	// HTTP release fails with 409 workflow_guard_failed and full rule/guard context.
	rec = env.request(t, http.MethodPost, prPath+"/release", env.token, map[string]any{})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "workflow_guard_failed" {
		t.Fatalf("guard release status=%d body=%s", rec.Code, rec.Body.String())
	}
	var guardEnvelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &guardEnvelope); err != nil {
		t.Fatalf("decode guard error: %v", err)
	}
	details := guardEnvelope.Error.Details
	if details["guard"] != "locks_empty" || details["rule"] != "approve-release" || details["workflow"] != "repo-lifecycle" ||
		details["event"] != "pr.merged" || details["failedGuards"] == nil {
		t.Fatalf("HTTP workflow_guard_failed details = %+v", details)
	}
	if rec = env.request(t, http.MethodPost, prPath+"/release", "bob-token", map[string]any{}); rec.Code != http.StatusForbidden {
		t.Fatalf("unauthorized viewer release status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+lockCheckout.LockGroupID, env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("release lock status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, prPath, env.token, nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || detail.Mergeability == nil || !detail.Mergeability.Mergeable || len(detail.Mergeability.Blockers) != 0 {
		t.Fatalf("mergeability after lock release = %+v err=%v", detail.Mergeability, err)
	}
	if rec = env.request(t, http.MethodPost, prPath+"/release", env.token, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("release after lock release status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Unauthorized users get the same forbidden response for open/merged/
	// missing PR numbers because access is checked before reading the PR.
	for _, target := range []string{prPath, repoPath + "/pull-requests/9999"} {
		rec = env.request(t, http.MethodPost, target+"/release", "bob-token", map[string]any{})
		if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
			t.Fatalf("bob release %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
}
