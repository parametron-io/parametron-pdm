package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
)

func TestRequestReviewHTTPDismissesOldChangesRequestedAndKeepsReviews(t *testing.T) {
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
	tokens["carol-token"] = carol
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/managers/members", env.token, map[string]any{
		"user_ids": []int64{carol.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("assign carol managers status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "http-rr-main", []byte("a\n"))
	if rec := env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{
		"name": "feature", "start_point": "main",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create feature branch status=%d body=%s", rec.Code, rec.Body.String())
	}
	head1 := commitHTTPBranchFile(t, env, env.token, repoID, "feature", "docs/feature.txt", "http-rr-feature-1", []byte("one\n"), "add")
	rec := env.request(t, http.MethodPost, repoPath+"/pull-requests", env.token, map[string]any{
		"title": "Request review PR", "source_branch": "feature", "target_branch": "main",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create PR status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pr model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil || pr.Number <= 0 || pr.HeadSHA != head1 {
		t.Fatalf("decode PR = %+v err=%v", pr, err)
	}
	prPath := repoPath + "/pull-requests/" + strconv.Itoa(pr.Number)
	if rec = env.request(t, http.MethodPost, prPath+"/reviews", "carol-token", map[string]any{"status": "changes_requested"}); rec.Code != http.StatusCreated {
		t.Fatalf("carol changes_requested status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, prPath+"/request-review", env.token, map[string]any{})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "new_commit_required" {
		t.Fatalf("request review without new commit status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, prPath+"/request-review", "carol-token", map[string]any{}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-author request-review status=%d body=%s", rec.Code, rec.Body.String())
	}
	head2 := commitHTTPBranchFile(t, env, env.token, repoID, "feature", "docs/feature-2.txt", "http-rr-feature-2", []byte("two\n"), "add")
	rec = env.request(t, http.MethodPost, prPath+"/request-review", env.token, map[string]any{})
	if rec.Code != http.StatusOK {
		t.Fatalf("request review status=%d body=%s", rec.Code, rec.Body.String())
	}
	var result model.PullRequestReviewRequest
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.DismissedCount != 1 || result.SourceHead != head2 ||
		len(result.DismissedReviewIDs) != 1 || result.RequestedBy != env.user.ID {
		t.Fatalf("request-review result = %+v err=%v", result, err)
	}
	rec = env.request(t, http.MethodGet, prPath+"/reviews", "carol-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list reviews status=%d", rec.Code)
	}
	var reviewList struct {
		Reviews []model.WorkItemReview `json:"reviews"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reviewList); err != nil || len(reviewList.Reviews) != 1 ||
		reviewList.Reviews[0].Status != "changes_requested" || reviewList.Reviews[0].CommitSHA != head1 {
		t.Fatalf("review history = %+v err=%v", reviewList, err)
	}
	if rec = env.request(t, http.MethodPost, prPath+"/release", env.token, map[string]any{}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "approval_required" {
		t.Fatalf("release after request review status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, prPath+"/reviews", "carol-token", map[string]any{"status": "approved"}); rec.Code != http.StatusCreated {
		t.Fatalf("carol current-head approval status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, prPath+"/release", env.token, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("release after approval status=%d body=%s", rec.Code, rec.Body.String())
	}
}
