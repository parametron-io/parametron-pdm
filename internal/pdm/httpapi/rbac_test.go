package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func TestRBACEnforcementThroughHTTPAPI(t *testing.T) {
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
	bob, err := env.st.CreateUser(ctx, "bob", "bob@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	dave, err := env.st.CreateUser(ctx, "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["owner-token"] = owner
	tokens["alice-token"] = alice
	tokens["bob-token"] = bob
	tokens["dave-token"] = dave

	if rec := env.request(t, http.MethodGet, "/api/v1/projects", "unknown-token", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown token status = %d, want 401", rec.Code)
	}

	rec := env.request(t, http.MethodPost, "/api/v1/projects", "owner-token", map[string]any{
		"slug": "work", "name": "Work",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("owner create project status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	project := decodeProject(t, rec)
	if project.OwnerID != owner.ID || project.ConfigRepoID <= 0 {
		t.Fatalf("unexpected project: %+v", project)
	}

	rec = env.request(t, http.MethodPost, "/api/v1/projects/work/repos", "owner-token", map[string]any{"slug": "part-x"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("owner create repo status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	repo := decodeRepository(t, rec)

	// Owner assigns team memberships through the HTTP API.
	rec = env.request(t, http.MethodPut, "/api/v1/projects/work/teams/mechanical/members", "owner-token", map[string]any{
		"user_ids": []int64{alice.ID},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("owner assign mechanical status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var membersResult service.TeamMembersResult
	if err := json.Unmarshal(rec.Body.Bytes(), &membersResult); err != nil {
		t.Fatalf("decode members result: %v", err)
	}
	if len(membersResult.Members) != 1 || membersResult.Members[0].UserID != alice.ID {
		t.Fatalf("unexpected members result: %+v", membersResult)
	}
	rec = env.request(t, http.MethodPut, "/api/v1/projects/work/teams/product-team/members", "owner-token", map[string]any{
		"usernames": []string{bob.Username},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("owner assign product-team status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPut, "/api/v1/projects/work/teams/mechanical/members", "bob-token", map[string]any{}); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("bob membership update status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/teams/mechanical/members", "alice-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("alice membership read status = %d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/teams/mechanical/members", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave membership read status = %d, want 403", rec.Code)
	}

	// Read access vs workspace write permissions.
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/repos/part-x", "bob-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("bob get repo status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/repos/.parametron", "bob-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("bob read config repo status = %d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/repos/part-x", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave get private repo status = %d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/repos/.parametron", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave read config repo status = %d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/repos/"+itoa(repo.ID)+"/checkout", "bob-token", map[string]any{"paths": []string{"docs/a.txt"}}); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("bob checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/repos/"+itoa(repo.ID)+"/checkout", "alice-token", map[string]any{"paths": []string{"docs/a.txt"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("alice checkout status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var checkout checkoutResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode checkout: %v", err)
	}
	if rec = env.request(t, http.MethodDelete, "/api/v1/repos/"+itoa(repo.ID)+"/locks/"+checkout.LockGroupID, "alice-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("alice release lock status = %d", rec.Code)
	}

	// Policy admin endpoints and audit queries are restricted.
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/work/policy/validate", "alice-token", map[string]any{}); rec.Code != http.StatusForbidden {
		t.Fatalf("alice policy validate status = %d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/work/policy/validate", "owner-token", map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("owner policy validate status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/audit-events", "alice-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("alice audit status = %d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/audit-events", "owner-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("owner audit status = %d", rec.Code)
	}

	// Project list visibility filtering.
	rec = env.request(t, http.MethodGet, "/api/v1/projects", "dave-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("dave list projects status = %d", rec.Code)
	}
	var daveProjects struct {
		Projects []model.Project `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &daveProjects); err != nil {
		t.Fatalf("decode dave projects: %v", err)
	}
	if len(daveProjects.Projects) != 0 {
		t.Fatalf("dave projects = %+v, want empty", daveProjects.Projects)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/projects", "owner-token", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner list projects status = %d", rec.Code)
	}
	var ownerProjects struct {
		Projects []model.Project `json:"projects"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &ownerProjects); err != nil {
		t.Fatalf("decode owner projects: %v", err)
	}
	if len(ownerProjects.Projects) != 1 || ownerProjects.Projects[0].Slug != "work" {
		t.Fatalf("owner projects = %+v", ownerProjects.Projects)
	}

	// Workflow narrowing: in-revision hides from product-team; done is read-only.
	if err := env.st.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
		RepoID: repo.ID, FieldKey: "status", ValueJSON: `"in-revision"`,
		UpdatedBy: owner.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("set in-revision: %v", err)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/repos/part-x", "bob-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("bob in-revision repo status = %d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work/repos/part-x", "alice-token", nil); rec.Code != http.StatusOK {
		t.Fatalf("alice in-revision repo status = %d", rec.Code)
	}

	if err := env.st.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
		RepoID: repo.ID, FieldKey: "status", ValueJSON: `"done"`,
		UpdatedBy: owner.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("set done: %v", err)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/repos/"+itoa(repo.ID)+"/checkout", "alice-token", map[string]any{"paths": []string{"docs/a.txt"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("alice done checkout status = %d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/repos/"+itoa(repo.ID)+"/checkout", "owner-token", map[string]any{"paths": []string{"docs/a.txt"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("owner done checkout status = %d, want 403", rec.Code)
	}
	// Instance admin keeps bootstrap identity behavior and bypasses narrowing.
	rec = env.request(t, http.MethodPost, "/api/v1/repos/"+itoa(repo.ID)+"/checkout", env.token, map[string]any{"paths": []string{"docs/admin.txt"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("admin done checkout status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &checkout); err != nil {
		t.Fatalf("decode admin checkout: %v", err)
	}
	if rec = env.request(t, http.MethodDelete, "/api/v1/repos/"+itoa(repo.ID)+"/locks/"+checkout.LockGroupID, env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("admin release lock status = %d", rec.Code)
	}
	// Admin retains access to the private project while dave stays blocked.
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("admin project get status = %d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/work", "dave-token", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave project get status = %d, want 403", rec.Code)
	}
}

func itoa(value int64) string {
	return strconv.FormatInt(value, 10)
}
