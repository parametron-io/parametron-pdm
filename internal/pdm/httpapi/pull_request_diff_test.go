package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
)

func binaryPRContent(seed byte) []byte {
	content := make([]byte, 256)
	for i := range content {
		content[i] = byte(i)
	}
	content[0] = 0
	content[1] = seed
	content[255] = seed
	return content
}

func TestPullRequestDiffHTTPMergeBaseBinaryFilterPaginationAndErrors(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	users := map[string]model.User{}
	for _, username := range []string{"alice", "bob", "dave"} {
		user, err := env.st.CreateUser(ctx, username, username+"@example.test", false)
		if err != nil {
			t.Fatalf("CreateUser(%s): %v", username, err)
		}
		users[username] = user
		tokens[username+"-token"] = user
	}
	alice, bob := users["alice"], users["bob"]
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	for team, userID := range map[string]int64{"mechanical": alice.ID, "product-team": bob.ID} {
		if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/"+team+"/members", env.token, map[string]any{
			"user_ids": []int64{userID},
		}); rec.Code != http.StatusOK {
			t.Fatalf("assign %s status=%d body=%s", team, rec.Code, rec.Body.String())
		}
	}
	mainCommit := seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "pr-diff-main", []byte("alpha\n"))
	if rec := env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{"name": "feature"}); rec.Code != http.StatusCreated {
		t.Fatalf("create feature status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = commitHTTPBranchFile(t, env, env.token, repoID, "feature", "docs/a.txt", "pr-diff-a", []byte("alpha changed\n"), "modify")
	_ = commitHTTPBranchFile(t, env, env.token, repoID, "feature", "docs/feature.txt", "pr-diff-feature", []byte("feature\n"), "add")
	_ = commitHTTPBranchFile(t, env, env.token, repoID, "feature", "docs/z.txt", "pr-diff-z", []byte("z\n"), "add")
	binaryContent := binaryPRContent(9)
	featureHead := commitHTTPBranchFile(t, env, env.token, repoID, "feature", "parts/cad.FCStd", "pr-diff-binary", binaryContent, "add")
	rec := env.request(t, http.MethodPost, repoPath+"/pull-requests", "alice-token", map[string]any{
		"title": "Diff PR", "source_branch": "feature", "target_branch": "main",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create PR status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Fatalf("decode PR: %v", err)
	}
	diffPath := repoPath + "/pull-requests/" + strconv.Itoa(created.Number) + "/diff"

	// Unauthenticated/forbidden/not-found statuses.
	if rec := env.request(t, http.MethodGet, diffPath, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, diffPath, "unknown-token", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown token status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, diffPath, "dave-token", nil); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("forbidden status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/repos/999999/pull-requests/1/diff", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, repoPath+"/pull-requests/999/diff", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing PR status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Full open PR diff with binary summary and deterministic order.
	rec = env.request(t, http.MethodGet, diffPath, "bob-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("diff status=%d body=%s", rec.Code, rec.Body.String())
	}
	var diff model.RepoDiffResult
	if err := json.Unmarshal(rec.Body.Bytes(), &diff); err != nil {
		t.Fatalf("decode diff: %v", err)
	}
	if diff.RepoID != repoID || diff.BaseSHA != mainCommit || diff.CommitSHA != featureHead || diff.Total != 4 || len(diff.Files) != 4 {
		t.Fatalf("unexpected diff: %+v", diff)
	}
	wantPaths := []string{"docs/a.txt", "docs/feature.txt", "docs/z.txt", "parts/cad.FCStd"}
	for i, path := range wantPaths {
		if diff.Files[i].Path != path {
			t.Fatalf("diff file[%d] = %q, want %q", i, diff.Files[i].Path, path)
		}
	}
	if !strings.Contains(diff.Files[0].Diff, "-alpha") || !strings.Contains(diff.Files[0].Diff, "+alpha changed") {
		t.Fatalf("unexpected text diff: %+v", diff.Files[0])
	}
	binary := diff.Files[3]
	if !binary.Binary || binary.BinarySummary != "binary file added" || binary.Diff != "" ||
		binary.NewSHA256 == "" || binary.NewSizeBytes != int64(len(binaryContent)) {
		t.Fatalf("unexpected binary diff: %+v", binary)
	}
	if strings.Contains(rec.Body.String(), "\u0000") {
		t.Fatalf("raw binary content leaked into diff response")
	}
	recRepeat := env.request(t, http.MethodGet, diffPath, "bob-token", nil)
	var repeat model.RepoDiffResult
	if err := json.Unmarshal(recRepeat.Body.Bytes(), &repeat); err != nil || !reflect.DeepEqual(diff, repeat) {
		t.Fatalf("diff not deterministic: repeat=%+v err=%v", repeat, err)
	}

	// Optional exact path filter and pagination.
	rec = env.request(t, http.MethodGet, diffPath+"?path="+url.QueryEscape("parts/cad.FCStd"), "bob-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("filtered diff status=%d body=%s", rec.Code, rec.Body.String())
	}
	var filtered model.RepoDiffResult
	if err := json.Unmarshal(rec.Body.Bytes(), &filtered); err != nil || filtered.Total != 1 || len(filtered.Files) != 1 || filtered.Files[0].Path != "parts/cad.FCStd" {
		t.Fatalf("filtered diff=%+v err=%v", filtered, err)
	}
	rec = env.request(t, http.MethodGet, diffPath+"?limit=2&offset=1", "bob-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("paged diff status=%d body=%s", rec.Code, rec.Body.String())
	}
	var page model.RepoDiffResult
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || page.Total != 4 || page.Limit != 2 || page.Offset != 1 ||
		len(page.Files) != 2 || page.Files[0].Path != "docs/feature.txt" || page.Files[1].Path != "docs/z.txt" {
		t.Fatalf("paged diff=%+v err=%v", page, err)
	}

	// Target branch advances after PR creation: merge-base and diff must remain
	// based on the original common ancestor.
	allowDirectDefaultBranchForAPI(t, env, "customer-a")
	_ = commitHTTPBranchFile(t, env, env.token, repoID, "main", "docs/main-only.txt", "pr-diff-main-advance", []byte("main advanced\n"), "add")
	rec = env.request(t, http.MethodGet, diffPath, "bob-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("diff after target advance status=%d body=%s", rec.Code, rec.Body.String())
	}
	var advanced model.RepoDiffResult
	if err := json.Unmarshal(rec.Body.Bytes(), &advanced); err != nil {
		t.Fatalf("decode advanced diff: %v", err)
	}
	if advanced.BaseSHA != mainCommit || advanced.CommitSHA != featureHead || advanced.Total != 4 {
		t.Fatalf("merge-base after target advance=%+v", advanced)
	}
	for _, file := range advanced.Files {
		if file.Path == "docs/main-only.txt" {
			t.Fatalf("target-only file leaked into PR diff: %+v", advanced.Files)
		}
	}
}
