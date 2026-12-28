package httpapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
)

func TestDefaultBranchCheckinHTTPGuardDetailsAndNoPreparedIntent(t *testing.T) {
	env := newTestEnv(t)
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	mainCommit := seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "http-guard-first", []byte("a\n"))

	content := []byte("b\n")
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
	checkinBody := map[string]any{
		"base_commit_sha": mainCommit, "idempotency_key": "http-guard-second",
		"changes": []map[string]any{{"path": "docs/b.txt", "action": "add", "sha256": digest}},
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{"paths": []string{"docs/b.txt"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	var checkout checkoutResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil || checkout.LockGroupID == "" {
		t.Fatalf("decode checkout = %+v err=%v", checkout, err)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkin", env.token, checkinBody)
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "default_branch_checkin_blocked" {
		t.Fatalf("blocked default checkin status=%d body=%s", rec.Code, rec.Body.String())
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v", err)
	}
	details := envelope.Error.Details
	if details["repoId"] != float64(repoID) || details["branch"] != "main" || details["defaultBranch"] != "main" ||
		details["needed"] != float64(1) || details["defaulted"] != false {
		t.Fatalf("unexpected blocked details: %+v", details)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/branches/main", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get main branch status=%d", rec.Code)
	}
	var branch model.Branch
	if err := json.Unmarshal(rec.Body.Bytes(), &branch); err != nil || branch.HeadCommitSHA != mainCommit {
		t.Fatalf("main branch after rejection = %+v err=%v, want %s", branch, err, mainCommit)
	}
	var intents int
	if err := env.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM checkin_intents WHERE repo_id = ? AND idempotency_key = 'http-guard-second'`, repoID).Scan(&intents); err != nil || intents != 0 {
		t.Fatalf("blocked checkin intent count = %d err=%v, want 0", intents, err)
	}

	// Rejected request left no prepared intent; same key succeeds once needed becomes 0.
	allowDirectDefaultBranchForAPI(t, env, "customer-a")
	rec = env.request(t, http.MethodPost, repoPath+"/checkin", env.token, checkinBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("needed-zero retry status=%d body=%s", rec.Code, rec.Body.String())
	}
	var checkin checkinResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkin); err != nil || checkin.BaseCommitSHA != mainCommit || checkin.CommitSHA == mainCommit {
		t.Fatalf("needed-zero retry checkin = %+v err=%v", checkin, err)
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+checkout.LockGroupID, env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("release lock status=%d body=%s", rec.Code, rec.Body.String())
	}
}
