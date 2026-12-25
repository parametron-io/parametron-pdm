package httpapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
)

func seedHTTPMainCommit(t *testing.T, env testEnv, repoID int64, path, key string, content []byte) string {
	t.Helper()
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	digest := shaHexHTTP(content)
	rec := env.request(t, http.MethodPost, repoPath+"/objects", env.token, map[string]any{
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
		t.Fatalf("presigned PUT status = %d (body=%s)", put.Code, put.Body.String())
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{"paths": []string{path}})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkout checkoutResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode checkout: %v", err)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkin", env.token, map[string]any{
		"base_commit_sha": checkout.BaseCommitSHA, "idempotency_key": key,
		"changes": []map[string]any{{"path": path, "action": "add", "sha256": digest}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkin status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkin checkinResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkin); err != nil {
		t.Fatalf("decode checkin: %v", err)
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+checkout.LockGroupID, env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("release status = %d", rec.Code)
	}
	return checkin.CommitSHA
}

func TestBranchAPIsCheckoutCheckinAndBranchJobs(t *testing.T) {
	env := newTestEnv(t)
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	mainCommit := seedHTTPMainCommit(t, env, repoID, "docs/main.txt", "main-seed", []byte("main\n"))

	// Default branch is listed and gettable.
	rec := env.request(t, http.MethodGet, repoPath+"/branches", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list branches status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var list serviceBranchList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode branches: %v", err)
	}
	if len(list.Branches) != 1 || list.Branches[0].Name != "main" || list.Branches[0].HeadCommitSHA != mainCommit || !list.Branches[0].Default {
		t.Fatalf("unexpected initial branches: %+v", list.Branches)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/branches/main", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get main branch status = %d", rec.Code)
	}
	var branch model.Branch
	if err := json.Unmarshal(rec.Body.Bytes(), &branch); err != nil || branch.Name != "main" || branch.HeadCommitSHA != mainCommit || !branch.Default {
		t.Fatalf("get main branch = %+v err=%v", branch, err)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/branches/missing", env.token, nil); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "branch_not_found" {
		t.Fatalf("get missing branch status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Create branch and slash-named branch, duplicates, and invalid starts.
	rec = env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{"name": "feature"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create feature status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != repoPath+"/branches/feature" {
		t.Fatalf("create feature Location = %q", loc)
	}
	var feature model.Branch
	if err := json.Unmarshal(rec.Body.Bytes(), &feature); err != nil || feature.Name != "feature" ||
		feature.HeadCommitSHA != mainCommit || feature.Default {
		t.Fatalf("create feature = %+v err=%v", feature, err)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{"name": "release/1.0"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create release/1.0 status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, repoPath+"/branches/release/1.0", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get slash branch status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &branch); err != nil || branch.Name != "release/1.0" || branch.HeadCommitSHA != mainCommit {
		t.Fatalf("get slash branch = %+v err=%v", branch, err)
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{"name": "feature"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "branch_exists" {
		t.Fatalf("duplicate branch status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{"name": "bad", "start_point": "missing"}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_branch_start" {
		t.Fatalf("invalid start status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{"name": "bad name"}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_branch_name" {
		t.Fatalf("invalid name status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/branches/main", env.token, nil); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "default_branch_protected" {
		t.Fatalf("delete default status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Branch-aware checkout/check-in on feature.
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{
		"branch": "feature", "paths": []string{"docs/feature.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("feature checkout status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkout checkoutResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode feature checkout: %v", err)
	}
	if checkout.Branch != "feature" || checkout.BaseCommitSHA != mainCommit {
		t.Fatalf("unexpected feature checkout: %+v", checkout)
	}
	featureContent := []byte("feature via api\n")
	featureDigest := shaHexHTTP(featureContent)
	rec = env.request(t, http.MethodPost, repoPath+"/objects", env.token, map[string]any{
		"sha256": featureDigest, "size_bytes": len(featureContent),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("feature upload target status = %d", rec.Code)
	}
	var target uploadTargetHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &target); err != nil {
		t.Fatalf("decode target: %v", err)
	}
	uploadURL, _ := url.Parse(target.UploadURL)
	if put := rawRequest(env, http.MethodPut, uploadURL.RequestURI(), featureContent); put.Code != http.StatusOK {
		t.Fatalf("feature upload status = %d", put.Code)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkin", env.token, map[string]any{
		"branch": "feature", "base_commit_sha": mainCommit, "idempotency_key": "api-feature-1",
		"changes": []map[string]any{{"path": "docs/feature.txt", "action": "add", "sha256": featureDigest}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("feature checkin status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var featureCheckin checkinResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &featureCheckin); err != nil {
		t.Fatalf("decode feature checkin: %v", err)
	}
	if featureCheckin.Branch != "feature" || featureCheckin.CommitSHA == "" || featureCheckin.CommitSHA == mainCommit {
		t.Fatalf("unexpected feature checkin: %+v", featureCheckin)
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+checkout.LockGroupID, env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("feature release status = %d", rec.Code)
	}

	// Branch list reflects independent heads in deterministic order.
	rec = env.request(t, http.MethodGet, repoPath+"/branches", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list branches after feature status = %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode branches after feature: %v", err)
	}
	if len(list.Branches) != 3 || list.Branches[0].Name != "feature" || list.Branches[0].HeadCommitSHA != featureCheckin.CommitSHA ||
		list.Branches[1].Name != "main" || list.Branches[1].HeadCommitSHA != mainCommit ||
		list.Branches[2].Name != "release/1.0" || list.Branches[2].HeadCommitSHA != mainCommit {
		t.Fatalf("unexpected branches: %+v", list.Branches)
	}

	// Jobs can target any branch head.
	rec = env.request(t, http.MethodPost, repoPath+"/jobs", env.token, map[string]any{
		"branch": "feature", "required_engine_version": "dev", "required_adapters": []string{"freecad"},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("feature job status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var job model.Job
	if err := json.Unmarshal(rec.Body.Bytes(), &job); err != nil || job.CommitSHA != featureCheckin.CommitSHA {
		t.Fatalf("feature job = %+v err=%v", job, err)
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/jobs", env.token, map[string]any{"branch": "missing"}); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "branch_not_found" {
		t.Fatalf("missing branch job status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{"branch": "missing", "paths": []string{"x.txt"}}); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "branch_not_found" {
		t.Fatalf("missing branch checkout status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Delete non-default branch with CAS; missing and repeated deletes return 404.
	rec = env.request(t, http.MethodDelete, repoPath+"/branches/feature", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete feature status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var deleted struct {
		RepoID                int64  `json:"repo_id"`
		Name                  string `json:"name"`
		Deleted               bool   `json:"deleted"`
		PreviousHeadCommitSHA string `json:"previous_head_commit_sha"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &deleted); err != nil || !deleted.Deleted || deleted.Name != "feature" ||
		deleted.PreviousHeadCommitSHA != featureCheckin.CommitSHA {
		t.Fatalf("delete feature result = %+v err=%v", deleted, err)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/branches/feature", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted branch get status = %d", rec.Code)
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/branches/feature", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("repeat delete status = %d", rec.Code)
	}
}

type serviceBranchList struct {
	RepoID   int64          `json:"repo_id"`
	Branches []model.Branch `json:"branches"`
}
