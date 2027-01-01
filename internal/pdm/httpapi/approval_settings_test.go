package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func TestProjectTeamsAndApprovalSettingsHTTP(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	owner, err := env.st.CreateUserWithRole(ctx, "owner", "owner@example.test", model.RoleManager)
	if err != nil {
		t.Fatalf("CreateUser owner: %v", err)
	}
	alice, err := env.st.CreateUser(ctx, "alice", "alice@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	dave, err := env.st.CreateUser(ctx, "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["owner-token"] = owner
	tokens["alice-token"] = alice
	tokens["dave-token"] = dave

	rec := env.request(t, http.MethodPost, "/api/v1/projects", "owner-token", map[string]any{"slug": "work", "name": "Work"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	project := decodeProject(t, rec)
	if project.ConfigRepoID <= 0 {
		t.Fatalf("missing config repo: %+v", project)
	}
	rec = env.request(t, http.MethodPut, "/api/v1/projects/work/teams/mechanical/members", "owner-token", map[string]any{
		"user_ids": []int64{alice.ID},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("assign alice status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Teams: authenticated project access, safe fields, deterministic order.
	for _, path := range []string{
		"/api/v1/projects/work/teams",
		"/api/v1/projects/work/settings/approval",
	} {
		if rec := env.request(t, http.MethodGet, path, "", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("GET %s unauth status=%d", path, rec.Code)
		}
		if rec := env.request(t, http.MethodGet, path, "dave-token", nil); rec.Code != http.StatusForbidden {
			t.Fatalf("GET %s outsider status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		if rec := env.request(t, http.MethodGet, path, "owner-token", nil); rec.Code != http.StatusOK {
			t.Fatalf("GET %s owner status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		if rec := env.request(t, http.MethodGet, "/api/v1/projects/missing/teams", "owner-token", nil); rec.Code != http.StatusNotFound {
			t.Fatalf("GET missing teams status=%d", rec.Code)
		}
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/teams", "alice-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("member teams status=%d body=%s", rec.Code, rec.Body.String())
	}
	var teams service.ProjectTeamsResult
	if err := json.Unmarshal(rec.Body.Bytes(), &teams); err != nil {
		t.Fatalf("decode teams: %v", err)
	}
	if teams.ProjectSlug != "work" || len(teams.Teams) != 3 ||
		teams.Teams[0].Slug != "managers" || teams.Teams[1].Slug != "mechanical" || teams.Teams[2].Slug != "product-team" ||
		teams.Teams[0].Name == "" || teams.Teams[1].Name == "" || teams.Teams[2].Name == "" {
		t.Fatalf("unexpected teams: %+v", teams)
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/projects/work/teams", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("outsider teams status=%d", rec.Code)
	}

	// Approval settings GET returns resolved EffectiveApprovalPolicy.
	rec = env.request(t, http.MethodGet, "/api/v1/projects/work/settings/approval", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET approval settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	var settings service.ApprovalSettingsUpdateInput
	var rawSettings map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &rawSettings); err != nil {
		t.Fatalf("decode settings raw: %v", err)
	}
	if rawSettings["team"] != "managers" || rawSettings["needed"] != float64(1) || rawSettings["ask_again"] != true ||
		rawSettings["defaulted"] != false {
		t.Fatalf("unexpected default approval settings: %+v", rawSettings)
	}
	_ = settings
	if rec := env.request(t, http.MethodGet, "/api/v1/projects/missing/settings/approval", "owner-token", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("GET missing approval settings status=%d", rec.Code)
	}

	// Default config main branch head must stay unchanged across PUT.
	configPath := "/api/v1/repos/" + strconv.FormatInt(project.ConfigRepoID, 10)
	rec = env.request(t, http.MethodGet, configPath+"/branches/main", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("config main branch status=%d body=%s", rec.Code, rec.Body.String())
	}
	var mainBefore model.Branch
	if err := json.Unmarshal(rec.Body.Bytes(), &mainBefore); err != nil || mainBefore.HeadCommitSHA == "" {
		t.Fatalf("decode config main branch: %+v err=%v", mainBefore, err)
	}

	rec = env.request(t, http.MethodPut, "/api/v1/projects/work/settings/approval", "owner-token", map[string]any{
		"team": "managers", "needed": 0, "ask_again": false,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT approval settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	var first service.ApprovalSettingsUpdateResult
	if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil {
		t.Fatalf("decode update result: %v", err)
	}
	if !first.Created || first.Updated || first.Number <= 0 || first.Branch == "" || first.TargetBranch != "main" ||
		first.PullRequest.Number != first.Number || first.PullRequest.Branch != first.Branch || first.State != "open" {
		t.Fatalf("unexpected update result: %+v", first)
	}
	rec = env.request(t, http.MethodGet, configPath+"/branches/main", "owner-token", nil)
	var mainAfter model.Branch
	if err := json.Unmarshal(rec.Body.Bytes(), &mainAfter); err != nil || mainAfter.HeadCommitSHA != mainBefore.HeadCommitSHA {
		t.Fatalf("default branch mutated directly: before=%s after=%+v err=%v", mainBefore.HeadCommitSHA, mainAfter, err)
	}
	rec = env.request(t, http.MethodGet, configPath+"/pull-requests/"+strconv.Itoa(first.Number), "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get approval settings PR status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pr model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil || pr.State != "open" || pr.SourceBranch != first.Branch || pr.TargetBranch != "main" {
		t.Fatalf("approval settings PR = %+v err=%v", pr, err)
	}
	rec = env.request(t, http.MethodGet, configPath+"/branches/"+first.Branch, "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("approval settings branch status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Second PUT updates the same open PR/branch (needed 2, ask_again true).
	rec = env.request(t, http.MethodPut, "/api/v1/projects/work/settings/approval", "owner-token", map[string]any{
		"team": "managers", "needed": 2, "ask_again": true,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("second PUT status=%d body=%s", rec.Code, rec.Body.String())
	}
	var second service.ApprovalSettingsUpdateResult
	if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil {
		t.Fatalf("decode second update: %v", err)
	}
	if second.Created || !second.Updated || second.Number != first.Number || second.Branch != first.Branch {
		t.Fatalf("second update did not reuse PR/branch: %+v", second)
	}
	// Third PUT with needed 3 succeeds as well.
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/work/settings/approval", "owner-token", map[string]any{
		"team": "managers", "needed": 3, "ask_again": true,
	}); rec.Code != http.StatusOK {
		t.Fatalf("needed 3 PUT status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Validation and authorization errors.
	for _, tc := range []struct {
		name   string
		token  string
		body   map[string]any
		status int
		code   string
	}{
		{"missing auth", "", map[string]any{"team": "managers", "needed": 1, "ask_again": true}, http.StatusUnauthorized, ""},
		{"mechanical forbidden", "alice-token", map[string]any{"team": "managers", "needed": 1, "ask_again": true}, http.StatusForbidden, "forbidden"},
		{"outsider forbidden", "dave-token", map[string]any{"team": "managers", "needed": 1, "ask_again": true}, http.StatusForbidden, "forbidden"},
		{"unknown team", "owner-token", map[string]any{"team": "missing", "needed": 1, "ask_again": true}, http.StatusBadRequest, "invalid_team"},
		{"empty team", "owner-token", map[string]any{"team": "", "needed": 1, "ask_again": true}, http.StatusBadRequest, "invalid_team"},
		{"needed high", "owner-token", map[string]any{"team": "managers", "needed": 4, "ask_again": true}, http.StatusBadRequest, "invalid_needed"},
		{"needed negative", "owner-token", map[string]any{"team": "managers", "needed": -1, "ask_again": true}, http.StatusBadRequest, "invalid_needed"},
	} {
		rec := env.request(t, http.MethodPut, "/api/v1/projects/work/settings/approval", tc.token, tc.body)
		if rec.Code != tc.status || (tc.code != "" && decodeErrorCode(t, rec) != tc.code) {
			t.Fatalf("%s status=%d code=%q body=%s", tc.name, rec.Code, decodeErrorCode(t, rec), rec.Body.String())
		}
	}
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/missing/settings/approval", "owner-token", map[string]any{
		"team": "managers", "needed": 1, "ask_again": true,
	}); rec.Code != http.StatusNotFound {
		t.Fatalf("missing project PUT status=%d body=%s", rec.Code, rec.Body.String())
	}
}
