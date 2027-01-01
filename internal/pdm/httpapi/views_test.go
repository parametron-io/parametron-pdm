package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func viewHTTPRaw(t *testing.T, value any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal view raw: %v", err)
	}
	return data
}

func TestProjectManagerViewsHTTPBoardTableRoadmapFiltersAndRBAC(t *testing.T) {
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
	bob, err := env.st.CreateUser(ctx, "bob", "bob@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	dave, err := env.st.CreateUser(ctx, "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["owner-token"] = owner
	tokens["bob-token"] = bob
	tokens["dave-token"] = dave
	project, err := env.service.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "portfolio", Name: "Portfolio"}, service.RequestMeta{Origin: "api", IPAddress: "127.0.0.1"})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	assignTeam := func(team string, userID int64) {
		t.Helper()
		if _, err := env.service.ReplaceTeamMembers(ctx, owner, "portfolio", team, service.ReplaceTeamMembersInput{UserIDs: []int64{userID}}, service.RequestMeta{Origin: "api", IPAddress: "127.0.0.1"}); err != nil {
			t.Fatalf("assign %s: %v", team, err)
		}
	}
	assignTeam("product-team", bob.ID)
	repoA, err := env.service.CreateRepository(ctx, owner, "portfolio", service.CreateRepositoryInput{Slug: "part-a"}, service.RequestMeta{Origin: "api", IPAddress: "127.0.0.1"})
	if err != nil {
		t.Fatalf("CreateRepository part-a: %v", err)
	}
	repoB, err := env.service.CreateRepository(ctx, owner, "portfolio", service.CreateRepositoryInput{Slug: "part-b"}, service.RequestMeta{Origin: "api", IPAddress: "127.0.0.1"})
	if err != nil {
		t.Fatalf("CreateRepository part-b: %v", err)
	}
	seedHTTPMainCommit(t, env, repoA.ID, "docs/a.txt", "views-http-seed-a", []byte("a\n"))
	seedHTTPMainCommit(t, env, repoB.ID, "docs/b.txt", "views-http-seed-b", []byte("b\n"))
	if _, err := env.service.UpdateRepositoryMetadata(ctx, owner, repoA.ID, service.UpdateRepositoryMetadataInput{Fields: map[string]json.RawMessage{
		"priority": viewHTTPRaw(t, "high"), "target_date": viewHTTPRaw(t, "2026-02-01"),
	}}, service.RequestMeta{Origin: "api", IPAddress: "127.0.0.1"}); err != nil {
		t.Fatalf("repoA metadata: %v", err)
	}
	if err := env.st.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
		RepoID: repoB.ID, FieldKey: "status", ValueJSON: `"in-revision"`, UpdatedBy: owner.ID,
		Origin: "api", IPAddress: "127.0.0.1", Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("repoB status: %v", err)
	}
	_, err = env.service.CreateIssue(ctx, owner, repoA.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "Visible issue", Labels: []string{"bug"},
		Fields: map[string]json.RawMessage{
			"priority": viewHTTPRaw(t, "high"), "due_date": viewHTTPRaw(t, "2026-03-01"),
		},
	}, service.RequestMeta{Origin: "api", IPAddress: "127.0.0.1"})
	if err != nil {
		t.Fatalf("CreateIssue repoA: %v", err)
	}
	_, err = env.service.CreateIssue(ctx, owner, repoB.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "Hidden issue",
	}, service.RequestMeta{Origin: "api", IPAddress: "127.0.0.1"})
	if err != nil {
		t.Fatalf("CreateIssue repoB: %v", err)
	}
	_ = project

	// Repository board/table/roadmap HTTP payloads.
	rec := env.request(t, http.MethodGet, "/api/v1/projects/portfolio/views/repo?view=board", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("repo board status=%d body=%s", rec.Code, rec.Body.String())
	}
	var view model.ProjectViewResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.Level != "repo" || view.View != "board" ||
		view.GroupField != "status" || view.Total != 2 || len(view.Columns) != 5 || view.Summary.Repositories != 2 {
		t.Fatalf("repo board view = %+v err=%v", view, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/portfolio/views/repo/table?limit=1&offset=1", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("repo table status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.View != "table" || view.Total != 2 || len(view.Rows) != 1 || view.Rows[0].RepoSlug != "part-b" {
		t.Fatalf("repo table view = %+v err=%v", view, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/portfolio/views/repo/roadmap?date_from=2026-02-01", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("repo roadmap status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.View != "roadmap" || view.DateField != "target_date" || view.Total != 1 || view.Items[0].RepoSlug != "part-a" {
		t.Fatalf("repo roadmap view = %+v err=%v", view, err)
	}

	// Work-item views, filters, pagination, path-style view selection.
	rec = env.request(t, http.MethodGet, "/api/v1/projects/portfolio/views/work-items?view=board&issue_type=defect&limit=1&offset=0", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("work board status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.Level != "work-items" || view.View != "board" ||
		view.GroupField != "card_status" || view.Total != 2 || view.Summary.WorkItems != 2 {
		t.Fatalf("work board view = %+v err=%v", view, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/portfolio/views/work-items/roadmap?due_date=noop", "owner-token", nil)
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_view_filter" {
		t.Fatalf("unknown query filter status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/portfolio/views/work-items?view=table&priority=high", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("work table filter status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.View != "table" || view.Total != 1 || view.Rows[0].Title != "Visible issue" {
		t.Fatalf("work table filtered = %+v err=%v", view, err)
	}
	// Invalid filters/views fail deterministically.
	for _, path := range []string{
		"/api/v1/projects/portfolio/views/repo?view=bogus",
		"/api/v1/projects/portfolio/views/repo?view=board&status=bogus",
		"/api/v1/projects/portfolio/views/repo?view=board&date_from=2026-01-01",
		"/api/v1/projects/portfolio/views/repo?view=board&repo_id=99999",
		"/api/v1/projects/portfolio/views/bogus?view=board",
		"/api/v1/projects/portfolio/views/work-items?view=table&kind=bogus",
		"/api/v1/projects/portfolio/views/work-items?view=table&assignee=nobody",
		"/api/v1/projects/portfolio/views/work-items?view=roadmap&date_from=bad",
		"/api/v1/projects/portfolio/views/work-items?view=table&limit=0",
	} {
		rec = env.request(t, http.MethodGet, path, "owner-token", nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("path %s status=%d body=%s, want 400", path, rec.Code, rec.Body.String())
		}
	}
	// RBAC/visibility: bob excludes hidden in-revision part-b; dave outsider forbidden; unauth 401.
	rec = env.request(t, http.MethodGet, "/api/v1/projects/portfolio/views/work-items?view=table", "bob-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob work view status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.Total != 1 || view.Rows[0].RepoSlug != "part-a" {
		t.Fatalf("bob filtered work view = %+v err=%v", view, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects/portfolio/views/repo?view=table", "bob-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bob repo view status=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || view.Total != 1 || view.Rows[0].RepoSlug != "part-a" {
		t.Fatalf("bob filtered repo view = %+v err=%v", view, err)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/portfolio/views/repo?view=board", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave repo view status=%d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/portfolio/views/work-items?view=board", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave work view status=%d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/portfolio/views/repo?view=board", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthorized view status=%d", rec.Code)
	}
	_ = strconv.Itoa
}
