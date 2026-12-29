package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
)

func TestRepoScopeCheckoutHTTPAcceptsNoPathsAndCoversRepository(t *testing.T) {
	env := newTestEnv(t)
	repoID := createRepoForAPI(t, env)
	allowDirectDefaultBranchForAPI(t, env, "customer-a")
	mainCommit := seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "repo-lock-http-seed", []byte("alpha\n"))
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)

	rec := env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{"scope": "repo"})
	if rec.Code != http.StatusOK {
		t.Fatalf("repo checkout status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkout checkoutFullHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode repo checkout: %v", err)
	}
	if checkout.LockScope != "repo" || checkout.LockGroupID == "" || checkout.BaseCommitSHA != mainCommit {
		t.Fatalf("unexpected repo checkout: %+v", checkout)
	}
	if len(checkout.Files) != 1 || !checkout.Files[0].Locked || !checkout.Files[0].Writable ||
		checkout.Files[0].LockID == nil || checkout.Files[0].LockGroupID != checkout.LockGroupID {
		t.Fatalf("repo checkout must mark tree files locked/writable: %+v", checkout.Files)
	}

	rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+checkout.LockGroupID, env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("release repo lock status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var count int
	if err := env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM file_locks WHERE repo_id = ?`, repoID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("repo lock rows after release = %d err=%v", count, err)
	}
}
