package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
)

func TestCheckoutCreateBranchHTTPMechanicalPermissionAndErrors(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	alice, err := env.st.CreateUser(ctx, "alice", "alice@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := env.st.CreateUser(ctx, "bob", "bob@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	tokens["alice-token"] = alice
	tokens["bob-token"] = bob
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	for team, userID := range map[string]int64{"mechanical": alice.ID, "product-team": bob.ID} {
		if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/"+team+"/members", env.token, map[string]any{
			"user_ids": []int64{userID},
		}); rec.Code != http.StatusOK {
			t.Fatalf("assign %s status=%d body=%s", team, rec.Code, rec.Body.String())
		}
	}
	mainCommit := seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "http-branch-main", []byte("alpha\n"))

	rec := env.request(t, http.MethodPost, repoPath+"/checkout", "alice-token", map[string]any{
		"branch": "http-feature", "create_branch": true, "paths": []string{"docs/a.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("mechanical create-branch checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	var checkout serviceCheckoutResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode checkout: %v", err)
	}
	if checkout.Branch != "http-feature" || checkout.BaseCommitSHA != mainCommit || checkout.LockGroupID == "" {
		t.Fatalf("unexpected create-branch checkout: %+v", checkout)
	}
	branch, err := env.service.GetBranch(ctx, alice, repoID, "http-feature")
	if err != nil || branch.HeadCommitSHA != mainCommit {
		t.Fatalf("created branch = %+v err=%v", branch, err)
	}

	// Read-only viewer is rejected and no branch is created.
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", "bob-token", map[string]any{
		"branch": "http-denied", "create_branch": true, "paths": []string{"docs/a.txt"},
	})
	if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("read-only create-branch status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := env.service.GetBranch(ctx, alice, repoID, "http-denied"); model.Code(err) != "branch_not_found" {
		t.Fatalf("denied branch should not exist, err=%v", err)
	}

	// Existing branch and invalid name deterministic errors.
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", "alice-token", map[string]any{
		"branch": "http-feature", "create_branch": true, "paths": []string{"docs/a.txt"},
	})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "branch_exists" {
		t.Fatalf("existing branch create status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", "alice-token", map[string]any{
		"branch": "bad name", "create_branch": true, "paths": []string{"docs/a.txt"},
	})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_branch_name" {
		t.Fatalf("invalid branch name status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+checkout.LockGroupID, "alice-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("release branch checkout lock status=%d body=%s", rec.Code, rec.Body.String())
	}
}

type serviceCheckoutResponse struct {
	Branch        string `json:"branch"`
	BaseCommitSHA string `json:"base_commit_sha"`
	LockGroupID   string `json:"lock_group_id"`
}
