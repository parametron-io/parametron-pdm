package httpapi

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
)

func configureHTTPLimits(t *testing.T, env testEnv, settings serverconfig.Settings) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 100}))
	manager := serverconfig.Load(context.Background(), t.TempDir(), logger)
	env.service.ConfigureServerSettings(manager)
	if err := env.service.SaveServerSettings(context.Background(), env.user, settings, nil); err != nil {
		t.Fatalf("SaveServerSettings: %v", err)
	}
}

func createUserViaHTTP(t *testing.T, env testEnv, username, role string) model.User {
	t.Helper()
	body := map[string]any{
		"username": username,
		"email":    username + "@example.test",
		"password": "password-123",
	}
	if role != "" {
		body["role"] = role
	}
	rec := env.request(t, http.MethodPost, "/api/v1/users", env.token, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create user %s status=%d body=%s", username, rec.Code, rec.Body.String())
	}
	var user model.User
	if err := json.Unmarshal(rec.Body.Bytes(), &user); err != nil {
		t.Fatalf("decode user %s: %v", username, err)
	}
	return user
}

func loginViaHTTP(t *testing.T, env testEnv, username string) model.UserSession {
	t.Helper()
	rec := env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": username, "password": "password-123",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("login %s status=%d body=%s", username, rec.Code, rec.Body.String())
	}
	var session model.UserSession
	if err := json.Unmarshal(rec.Body.Bytes(), &session); err != nil {
		t.Fatalf("decode session %s: %v", username, err)
	}
	return session
}

func intString(value int64) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}

func TestRoleChangeIsImmediateForSignedInUserAndDemotedManagerKeepsProject(t *testing.T) {
	env := newTestEnv(t)
	manager := createUserViaHTTP(t, env, "manager", "manager")
	session := loginViaHTTP(t, env, "manager")
	rec := env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": "owned", "name": "Owned"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("manager create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(manager.ID), env.token, map[string]any{"role": "member"})
	if rec.Code != http.StatusOK {
		t.Fatalf("demote manager status=%d body=%s", rec.Code, rec.Body.String())
	}
	var updated model.AdminUserUpdateResult
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil || updated.Role != model.RoleMember {
		t.Fatalf("demote response = %+v err=%v", updated, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/auth/me", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("me after role change status=%d body=%s", rec.Code, rec.Body.String())
	}
	var me map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil {
		t.Fatalf("decode me: %v", err)
	}
	if me["role"] != "member" || me["can_create_projects"] != false || me["projects_owned"] != float64(1) {
		t.Fatalf("me after demotion = %+v", me)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": "blocked", "name": "Blocked"})
	if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "project_create_forbidden" {
		t.Fatalf("demoted manager create status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A demoted manager keeps their projects and permissions inside them.
	rec = env.request(t, http.MethodGet, "/api/v1/projects/owned", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("demoted manager get project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/owned/repos", session.Token, map[string]any{"slug": "part-a"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("demoted manager create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestProjectCreationRolesLimitsOwnLimitsAndAdminOwnerHTTP(t *testing.T) {
	env := newTestEnv(t)
	manager := createUserViaHTTP(t, env, "manager", "manager")
	member := createUserViaHTTP(t, env, "member", "member")
	defaultUser := createUserViaHTTP(t, env, "defaultuser", "")
	if manager.Role != model.RoleManager || manager.IsInstanceAdmin || member.Role != model.RoleMember || member.IsInstanceAdmin {
		t.Fatalf("created roles manager=%+v member=%+v", manager, member)
	}
	if defaultUser.Role != model.RoleMember || defaultUser.IsInstanceAdmin {
		t.Fatalf("default user role = %+v, want member", defaultUser)
	}
	memberSession := loginViaHTTP(t, env, "member")
	rec := env.request(t, http.MethodGet, "/api/v1/auth/me", memberSession.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("member me status=%d body=%s", rec.Code, rec.Body.String())
	}
	var memberMe model.AuthMe
	if err := json.Unmarshal(rec.Body.Bytes(), &memberMe); err != nil || memberMe.Role != model.RoleMember ||
		memberMe.CanCreateProjects || memberMe.ProjectsOwned != 0 || memberMe.ProjectLimit == nil || *memberMe.ProjectLimit != 5 {
		t.Fatalf("member me = %+v err=%v", memberMe, err)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", memberSession.Token, map[string]any{"slug": "member-proj", "name": "Member"})
	if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "project_create_forbidden" {
		t.Fatalf("member create project status=%d body=%s", rec.Code, rec.Body.String())
	}

	managerSession := loginViaHTTP(t, env, "manager")
	rec = env.request(t, http.MethodGet, "/api/v1/auth/me", managerSession.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("manager me status=%d body=%s", rec.Code, rec.Body.String())
	}
	var managerMe model.AuthMe
	if err := json.Unmarshal(rec.Body.Bytes(), &managerMe); err != nil || managerMe.Role != model.RoleManager ||
		!managerMe.CanCreateProjects || managerMe.ProjectLimit == nil || *managerMe.ProjectLimit != 5 {
		t.Fatalf("manager me = %+v err=%v", managerMe, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/auth/me", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin me status=%d body=%s", rec.Code, rec.Body.String())
	}
	var adminMe map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &adminMe); err != nil {
		t.Fatalf("decode admin me: %v", err)
	}
	if adminMe["role"] != "admin" || adminMe["can_create_projects"] != true || adminMe["project_limit"] != nil {
		t.Fatalf("admin me = %+v", adminMe)
	}

	rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(manager.ID), env.token, map[string]any{"project_limit": 1})
	if rec.Code != http.StatusOK {
		t.Fatalf("set manager limit status=%d body=%s", rec.Code, rec.Body.String())
	}
	var result model.AdminUserUpdateResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.ID != manager.ID || result.Role != model.RoleManager ||
		result.ProjectLimit == nil || *result.ProjectLimit != 1 || result.ProjectLimitSource != "own" || result.ProjectsOwned != 0 {
		t.Fatalf("set manager limit result = %+v err=%v", result, err)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", managerSession.Token, map[string]any{"slug": "first", "name": "First"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("manager first project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", managerSession.Token, map[string]any{"slug": "second", "name": "Second"})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "project_limit_reached" {
		t.Fatalf("manager second project status=%d body=%s", rec.Code, rec.Body.String())
	}
	var limitEnvelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &limitEnvelope); err != nil ||
		limitEnvelope.Error.Details["limit"] != float64(1) || limitEnvelope.Error.Details["owned"] != float64(1) {
		t.Fatalf("project limit details = %+v err=%v", limitEnvelope.Error.Details, err)
	}
	// Admin can assign a project to a manager who is already at the limit.
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "given", "name": "Given", "owner_id": manager.ID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create for manager status=%d body=%s", rec.Code, rec.Body.String())
	}
	given := decodeProject(t, rec)
	if given.OwnerID != manager.ID {
		t.Fatalf("given project owner = %d, want %d", given.OwnerID, manager.ID)
	}
	var actorID int64
	var metadataJSON string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT actor_id, metadata_json FROM audit_events WHERE action = 'project.created' AND scope_id = ?`, given.ID,
	).Scan(&actorID, &metadataJSON); err != nil {
		t.Fatalf("load project.created audit: %v", err)
	}
	if actorID != env.user.ID {
		t.Fatalf("project.created audit actor = %d, want creator admin %d", actorID, env.user.ID)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataJSON), &metadata); err != nil || metadata["ownerId"] != float64(manager.ID) {
		t.Fatalf("project.created metadata = %s err=%v", metadataJSON, err)
	}

	rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(manager.ID), env.token, map[string]any{"project_limit_default": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("reset limit status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.ProjectLimitSource != "default" ||
		result.ProjectLimit == nil || *result.ProjectLimit != 5 || result.ProjectsOwned != 2 {
		t.Fatalf("reset limit result = %+v err=%v", result, err)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", managerSession.Token, map[string]any{"slug": "third", "name": "third"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("manager create within reset default status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(manager.ID), env.token, map[string]any{"project_limit": nil})
	if rec.Code != http.StatusOK {
		t.Fatalf("set unlimited status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || result.ProjectLimit != nil || result.ProjectLimitSource != "own" {
		t.Fatalf("unlimited result = %+v err=%v", result, err)
	}
	for _, slug := range []string{"fourth", "fifth", "sixth"} {
		rec = env.request(t, http.MethodPost, "/api/v1/projects", managerSession.Token, map[string]any{"slug": slug, "name": slug})
		if rec.Code != http.StatusCreated {
			t.Fatalf("unlimited manager create %s status=%d body=%s", slug, rec.Code, rec.Body.String())
		}
	}
}

func TestProjectLimitCountingArchivedAndDeletedHTTP(t *testing.T) {
	env := newTestEnv(t)
	manager := createUserViaHTTP(t, env, "manager", "manager")
	rec := env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(manager.ID), env.token, map[string]any{"project_limit": 2})
	if rec.Code != http.StatusOK {
		t.Fatalf("set limit status=%d", rec.Code)
	}
	session := loginViaHTTP(t, env, "manager")
	for _, slug := range []string{"p1", "p2"} {
		rec = env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": slug, "name": slug})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create %s status=%d body=%s", slug, rec.Code, rec.Body.String())
		}
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/p1/archive", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive p1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": "p3", "name": "p3"})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "project_limit_reached" {
		t.Fatalf("archived project must still count status=%d body=%s", rec.Code, rec.Body.String())
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil ||
		envelope.Error.Details["limit"] != float64(2) || envelope.Error.Details["owned"] != float64(2) {
		t.Fatalf("limit details = %+v err=%v", envelope.Error.Details, err)
	}
	rec = env.request(t, http.MethodDelete, "/api/v1/projects/p1?confirm=true", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete p1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": "p3", "name": "p3"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("deleted project must not count status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/auth/me", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("me status=%d", rec.Code)
	}
	var me model.AuthMe
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || me.ProjectsOwned != 2 {
		t.Fatalf("owned after delete = %+v err=%v", me, err)
	}
}

func TestAdminUserPatchErrorsLastAdminAndAuditHTTP(t *testing.T) {
	env := newTestEnv(t)
	root := createUserViaHTTP(t, env, "root", "admin")
	manager := createUserViaHTTP(t, env, "manager", "manager")
	member := createUserViaHTTP(t, env, "member", "member")
	if !root.IsInstanceAdmin || root.Role != model.RoleAdmin {
		t.Fatalf("admin user root=%+v", root)
	}
	// role and is_instance_admin must agree on user creation.
	for _, body := range []map[string]any{
		{"username": "bad1", "email": "bad1@example.test", "password": "password-123", "role": "member", "is_instance_admin": true},
		{"username": "bad2", "email": "bad2@example.test", "password": "password-123", "role": "admin", "is_instance_admin": false},
		{"username": "bad3", "email": "bad3@example.test", "password": "password-123", "role": "manager", "is_instance_admin": true},
	} {
		rec := env.request(t, http.MethodPost, "/api/v1/users", env.token, body)
		if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
			t.Fatalf("conflicting create user body=%v status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	rec := env.request(t, http.MethodPost, "/api/v1/users", env.token, map[string]any{
		"username": "agreemanager", "email": "agreemanager@example.test", "password": "password-123", "role": "manager", "is_instance_admin": false,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("agreeing role/admin create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var agreeing model.User
	if err := json.Unmarshal(rec.Body.Bytes(), &agreeing); err != nil || agreeing.Role != model.RoleManager || agreeing.IsInstanceAdmin {
		t.Fatalf("agreeing role/admin user = %+v err=%v", agreeing, err)
	}

	managerSession := loginViaHTTP(t, env, "manager")
	rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(member.ID), managerSession.Token, map[string]any{"role": "admin"})
	if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("non-admin patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(manager.ID), env.token, map[string]any{"project_limit": 3})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch manager limit status=%d body=%s", rec.Code, rec.Body.String())
	}
	var updated model.AdminUserUpdateResult
	if err := json.Unmarshal(rec.Body.Bytes(), &updated); err != nil || updated.ID != manager.ID || updated.Role != model.RoleManager ||
		updated.ProjectLimit == nil || *updated.ProjectLimit != 3 || updated.ProjectLimitSource != "own" || updated.ProjectsOwned != 0 {
		t.Fatalf("patch manager result = %+v err=%v", updated, err)
	}
	var auditActor int64
	var auditMetadata string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT actor_id, metadata_json FROM audit_events WHERE action = 'auth.user_updated' ORDER BY id ASC LIMIT 1`,
	).Scan(&auditActor, &auditMetadata); err != nil {
		t.Fatalf("load auth.user_updated audit: %v", err)
	}
	if auditActor != env.user.ID || !containsJSONNumber(auditMetadata, "projectLimit", 3) {
		t.Fatalf("user update audit actor=%d metadata=%s", auditActor, auditMetadata)
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(manager.ID), env.token, map[string]any{
		"project_limit": 2, "project_limit_default": true,
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("combined limit fields status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(manager.ID), env.token, map[string]any{"project_limit": 0}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("zero project limit status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/99999", env.token, map[string]any{"role": "member"}); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "user_not_found" {
		t.Fatalf("missing user patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/users/"+intString(member.ID)+"/disable", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("disable member status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(member.ID), env.token, map[string]any{"project_limit": 1}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "user_disabled" {
		t.Fatalf("disabled user patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(env.user.ID), env.token, map[string]any{"role": "member"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "server_account" {
		t.Fatalf("built-in server account patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	rootSession := loginViaHTTP(t, env, "root")
	if rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(root.ID), rootSession.Token, map[string]any{"role": "manager"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "self_lockout" {
		t.Fatalf("own role patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	// The last active real admin cannot be demoted or disabled; the built-in
	// bootstrap account does not count as an active real admin.
	if rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(root.ID), env.token, map[string]any{"role": "manager"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "self_lockout" {
		t.Fatalf("last real admin demote status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/users/"+intString(root.ID)+"/disable", env.token, nil); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "self_lockout" {
		t.Fatalf("last real admin disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	root2 := createUserViaHTTP(t, env, "root2", "admin")
	if !root2.IsInstanceAdmin || root2.Role != model.RoleAdmin {
		t.Fatalf("second real admin = %+v", root2)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/users/"+intString(root.ID)+"/disable", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("disable admin with another real admin status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(root.ID), env.token, map[string]any{"project_limit": 1}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "user_disabled" {
		t.Fatalf("disabled admin patch status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func containsJSONNumber(raw, key string, want float64) bool {
	var decoded map[string]any
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return false
	}
	return decoded[key] == want
}

func TestProjectCreationDefaultsQuotaOwnerAndAuthorizationHTTP(t *testing.T) {
	env := newTestEnv(t)
	configureHTTPLimits(t, env, serverconfig.Settings{
		Defaults: serverconfig.Defaults{
			Project: serverconfig.ProjectDefaults{
				Approvals:       1,
				StorageLimitGB:  serverconfig.Limit{Set: true, Value: int64P(1)},
				MaxRepositories: serverconfig.Limit{Set: true, Value: int64P(50)},
			},
		},
	})
	createUserViaHTTP(t, env, "manager", "manager")
	member := createUserViaHTTP(t, env, "member", "member")
	session := loginViaHTTP(t, env, "manager")
	rec := env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": "default", "name": "Default"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("manager default project status=%d body=%s", rec.Code, rec.Body.String())
	}
	project := decodeProject(t, rec)
	if project.StorageQuotaBytes == nil || *project.StorageQuotaBytes != serverconfig.BytesPerGB {
		t.Fatalf("default quota = %v, want 1 GiB", project.StorageQuotaBytes)
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{
		"slug": "manager-quota", "name": "Quota", "storage_quota_bytes": 10,
	}); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("manager quota field status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{
		"slug": "manager-null-quota", "name": "Quota", "storage_quota_bytes": nil,
	}); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("manager null quota field status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{
		"slug": "manager-owner", "name": "Owner", "owner_id": member.ID,
	}); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("manager owner_id status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "admin-quota", "name": "Admin Quota", "storage_quota_bytes": 123,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin quota project status=%d body=%s", rec.Code, rec.Body.String())
	}
	adminQuota := decodeProject(t, rec)
	if adminQuota.StorageQuotaBytes == nil || *adminQuota.StorageQuotaBytes != 123 {
		t.Fatalf("admin quota = %v", adminQuota.StorageQuotaBytes)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "admin-null-quota", "name": "Admin Null", "storage_quota_bytes": nil,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin null quota project status=%d body=%s", rec.Code, rec.Body.String())
	}
	if adminNull := decodeProject(t, rec); adminNull.StorageQuotaBytes != nil {
		t.Fatalf("admin null quota = %v", adminNull.StorageQuotaBytes)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "admin-given", "name": "Given", "owner_id": member.ID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin owner_id member status=%d body=%s", rec.Code, rec.Body.String())
	}
	if given := decodeProject(t, rec); given.OwnerID != member.ID {
		t.Fatalf("given owner = %d", given.OwnerID)
	}
	if rec = env.request(t, http.MethodPatch, "/api/v1/projects/default/storage-quota", session.Token, map[string]any{"storage_quota_bytes": 5}); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("owner quota patch status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodGet, "/api/v1/projects/default/storage-quota", session.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("owner quota get status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Changing defaults later must not change an existing project's quota.
	configureHTTPLimits(t, env, serverconfig.Settings{
		Defaults: serverconfig.Defaults{
			Project: serverconfig.ProjectDefaults{
				Approvals:       1,
				StorageLimitGB:  serverconfig.Limit{Set: true, Value: int64P(2)},
				MaxRepositories: serverconfig.Limit{Set: true, Value: int64P(50)},
			},
		},
	})
	rec = env.request(t, http.MethodGet, "/api/v1/projects/default", session.Token, nil)
	unchanged := decodeProject(t, rec)
	if rec.Code != http.StatusOK || unchanged.StorageQuotaBytes == nil || *unchanged.StorageQuotaBytes != serverconfig.BytesPerGB {
		t.Fatalf("existing project quota changed status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func int64P(value int64) *int64 {
	return &value
}

func TestRepositoryLimitCreateForkArchiveDeleteAndConcurrencyHTTP(t *testing.T) {
	env := newTestEnv(t)
	configureHTTPLimits(t, env, serverconfig.Settings{
		Defaults: serverconfig.Defaults{
			Project: serverconfig.ProjectDefaults{
				Approvals:       1,
				StorageLimitGB:  serverconfig.Limit{Set: true},
				MaxRepositories: serverconfig.Limit{Set: true, Value: int64P(1)},
			},
		},
	})
	createUserViaHTTP(t, env, "manager", "manager")
	session := loginViaHTTP(t, env, "manager")
	rec := env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": "src", "name": "Source"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create source project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/src/repos", session.Token, map[string]any{"slug": "src-repo"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create source repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	sourceRepo := decodeRepository(t, rec)
	allowDirectDefaultBranchForAPI(t, env, "src")
	seedHTTPMainCommit(t, env, sourceRepo.ID, "docs/a.txt", "repo-limit-seed", []byte("base\n"))

	rec = env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": "tgt", "name": "Target"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create target project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/tgt/repos", session.Token, map[string]any{"slug": "first"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create target first repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	targetRepo := decodeRepository(t, rec)
	rec = env.request(t, http.MethodPost, "/api/v1/projects/tgt/repos", session.Token, map[string]any{"slug": "second"})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "repository_limit_reached" {
		t.Fatalf("create second repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	var repositoryLimit errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &repositoryLimit); err != nil || repositoryLimit.Error.Details["limit"] != float64(1) {
		t.Fatalf("repository limit details = %+v err=%v", repositoryLimit.Error.Details, err)
	}
	sourcePath := "/api/v1/repos/" + intString(sourceRepo.ID)
	rec = env.request(t, http.MethodPost, sourcePath+"/fork", session.Token, map[string]any{"project": "tgt", "slug": "forked"})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "repository_limit_reached" {
		t.Fatalf("fork at limit status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/tgt/repos/first/archive", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive first repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/tgt/repos", session.Token, map[string]any{"slug": "third"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "repository_limit_reached" {
		t.Fatalf("archived repo must count status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, sourcePath+"/fork", session.Token, map[string]any{"project": "tgt", "slug": "forked"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "repository_limit_reached" {
		t.Fatalf("archived repo fork must hit limit status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodDelete, "/api/v1/projects/tgt/repos/"+targetRepo.Slug+"?confirm=true", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete first repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, sourcePath+"/fork", session.Token, map[string]any{"project": "tgt", "slug": "forked"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("fork after delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, "/api/v1/projects/tgt/repos", session.Token, map[string]any{"slug": "after-fork"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "repository_limit_reached" {
		t.Fatalf("fork must count status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Two concurrent repository creations cannot both pass the limit.
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "concurrent-repo", "name": "Concurrent Repo"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create concurrent repo project status=%d body=%s", rec.Code, rec.Body.String())
	}
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, slug := range []string{"repo-a", "repo-b"} {
		wg.Add(1)
		go func(index int, name string, t *testing.T) {
			defer wg.Done()
			resp := env.request(t, http.MethodPost, "/api/v1/projects/concurrent-repo/repos", env.token, map[string]any{"slug": name})
			codes[index] = resp.Code
		}(i, slug, t)
	}
	wg.Wait()
	created, limited := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			limited++
		default:
			t.Fatalf("unexpected concurrent repo status: %v", codes)
		}
	}
	if created != 1 || limited != 1 {
		t.Fatalf("concurrent repo statuses = %v, want one 201 and one 409", codes)
	}
}

func TestProjectCreationConcurrencyAtLimitHTTP(t *testing.T) {
	env := newTestEnv(t)
	manager := createUserViaHTTP(t, env, "manager", "manager")
	rec := env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(manager.ID), env.token, map[string]any{"project_limit": 1})
	if rec.Code != http.StatusOK {
		t.Fatalf("set limit status=%d body=%s", rec.Code, rec.Body.String())
	}
	session := loginViaHTTP(t, env, "manager")
	var wg sync.WaitGroup
	codes := make([]int, 2)
	for i, slug := range []string{"race-a", "race-b"} {
		wg.Add(1)
		go func(index int, name string, t *testing.T) {
			defer wg.Done()
			resp := env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": name, "name": name})
			codes[index] = resp.Code
		}(i, slug, t)
	}
	wg.Wait()
	created, limited := 0, 0
	for _, code := range codes {
		switch code {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			limited++
		default:
			t.Fatalf("unexpected concurrent project status: %v", codes)
		}
	}
	if created != 1 || limited != 1 {
		t.Fatalf("concurrent project statuses = %v, want one 201 and one 409", codes)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/auth/me", session.Token, nil)
	var me model.AuthMe
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || me.ProjectsOwned != 1 {
		t.Fatalf("owned after concurrent creation = %+v err=%v", me, err)
	}
}

func TestLegacyStudioClientCompatibilityHTTP(t *testing.T) {
	env := newTestEnv(t)
	manager := createUserViaHTTP(t, env, "legacy-manager", "manager")
	session := loginViaHTTP(t, env, "legacy-manager")
	if session.User.ID != manager.ID || session.User.Role != model.RoleManager {
		t.Fatalf("legacy studio login session = %+v", session)
	}
	rec := env.request(t, http.MethodGet, "/api/v1/projects", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("legacy studio list projects status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": "legacy-proj", "name": "Legacy"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("legacy studio create project status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdminProjectCreationIsUnlimitedHTTP(t *testing.T) {
	env := newTestEnv(t)
	createUserViaHTTP(t, env, "adminuser", "admin")
	session := loginViaHTTP(t, env, "adminuser")
	for _, slug := range []string{"a1", "a2", "a3", "a4", "a5", "a6"} {
		rec := env.request(t, http.MethodPost, "/api/v1/projects", session.Token, map[string]any{"slug": slug, "name": slug})
		if rec.Code != http.StatusCreated {
			t.Fatalf("admin create %s beyond default limit status=%d body=%s", slug, rec.Code, rec.Body.String())
		}
	}
	rec := env.request(t, http.MethodGet, "/api/v1/auth/me", session.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin me status=%d body=%s", rec.Code, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode admin me: %v", err)
	}
	if raw["projects_owned"] != float64(6) || raw["can_create_projects"] != true || raw["project_limit"] != nil {
		t.Fatalf("admin me after six projects = %+v", raw)
	}
	if _, ok := raw["project_limit"]; !ok {
		t.Fatalf("admin me missing project_limit field: %+v", raw)
	}
}
