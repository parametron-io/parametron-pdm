package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
)

func TestChangesRequestedReleaseHTTPBlockerSelfReviewAndResolution(t *testing.T) {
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
	_ = seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "http-cr-main", []byte("a\n"))
	if rec := env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{
		"name": "feature", "start_point": "main",
	}); rec.Code != http.StatusCreated {
		t.Fatalf("create feature branch status=%d body=%s", rec.Code, rec.Body.String())
	}
	head := commitHTTPBranchFile(t, env, env.token, repoID, "feature", "docs/feature.txt", "http-cr-feature", []byte("feature\n"), "add")
	rec := env.request(t, http.MethodPost, repoPath+"/pull-requests", env.token, map[string]any{
		"title": "CR PR", "source_branch": "feature", "target_branch": "main",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create PR status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pr model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil || pr.Number <= 0 || pr.HeadSHA != head {
		t.Fatalf("decode PR = %+v err=%v", pr, err)
	}
	prPath := repoPath + "/pull-requests/" + strconv.Itoa(pr.Number)

	// Author cannot submit changes_requested.
	if rec = env.request(t, http.MethodPost, prPath+"/reviews", env.token, map[string]any{"status": "changes_requested"}); rec.Code != http.StatusBadRequest ||
		decodeErrorCode(t, rec) != "self_review_not_allowed" {
		t.Fatalf("author changes_requested status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, prPath+"/reviews", "carol-token", map[string]any{"status": "changes_requested", "body": "fix it"}); rec.Code != http.StatusCreated {
		t.Fatalf("carol changes_requested status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, prPath+"/release", env.token, map[string]any{})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "changes_requested_blocked" {
		t.Fatalf("blocked release status=%d body=%s", rec.Code, rec.Body.String())
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	blockers, ok := envelope.Error.Details["blockers"].([]any)
	if !ok || len(blockers) != 1 || envelope.Error.Details["sourceHead"] != head {
		t.Fatalf("changes_requested_blocked details = %+v", envelope.Error.Details)
	}
	blocker, ok := blockers[0].(map[string]any)
	if !ok || blocker["reviewerId"] != float64(carol.ID) || blocker["reviewerUsername"] != "carol" || blocker["commitSha"] != head {
		t.Fatalf("unexpected blocker = %#v", blockers[0])
	}
	rec = env.request(t, http.MethodGet, prPath, "carol-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get blocked PR status=%d", rec.Code)
	}
	var openPR model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &openPR); err != nil || openPR.State != "open" {
		t.Fatalf("blocked PR = %+v err=%v", openPR, err)
	}
	if rec = env.request(t, http.MethodPost, prPath+"/reviews", "carol-token", map[string]any{"status": "commented", "body": "still note"}); rec.Code != http.StatusCreated {
		t.Fatalf("carol commented status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, prPath+"/release", env.token, map[string]any{}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "changes_requested_blocked" {
		t.Fatalf("commented release status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, prPath+"/reviews", "carol-token", map[string]any{"status": "approved", "body": "addressed"}); rec.Code != http.StatusCreated {
		t.Fatalf("carol resolving approval status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, prPath+"/release", env.token, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("release after resolution status=%d body=%s", rec.Code, rec.Body.String())
	}
}
