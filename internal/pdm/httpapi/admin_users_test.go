package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
)

func adminCreateUserHTTP(t *testing.T, env testEnv, body map[string]any) map[string]any {
	t.Helper()
	rec := env.request(t, http.MethodPost, "/api/v1/admin/users", env.token, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("admin create user status=%d body=%s", rec.Code, rec.Body.String())
	}
	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode admin create user: %v body=%s", err, rec.Body.String())
	}
	return payload
}

func adminCreateUserID(t *testing.T, payload map[string]any) int64 {
	t.Helper()
	id, ok := payload["id"].(float64)
	if !ok || id <= 0 {
		t.Fatalf("created user missing id: %+v", payload)
	}
	return int64(id)
}

func configureHTTPServerEmail(t *testing.T, env testEnv, transport service.EmailTransport) {
	t.Helper()
	env.service.ConfigureServerEmail(service.ServerEmailConfig{
		Host: "smtp.example.test", Port: 587, From: "pdm@example.test",
		Username: "pdm", Password: "server-smtp-password", UseTLS: true,
	})
	env.service.SetNotificationEmailTransport(transport)
}

func allowDirectHTTPCheckins(t *testing.T, env testEnv) {
	t.Helper()
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 0
	if err := env.service.SaveServerSettings(context.Background(), env.user, settings, nil); err != nil {
		t.Fatalf("SaveServerSettings approvals 0: %v", err)
	}
}

func loginWithPassword(t *testing.T, env testEnv, username, password string) model.UserSession {
	t.Helper()
	rec := env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": username, "password": password,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("login %s status=%d body=%s", username, rec.Code, rec.Body.String())
	}
	var session model.UserSession
	if err := json.Unmarshal(rec.Body.Bytes(), &session); err != nil {
		t.Fatalf("decode login %s: %v", username, err)
	}
	return session
}

func TestAdminUsersHTTPListDetailPermissionsAndSummaryFields(t *testing.T) {
	env := newTestEnv(t)
	allowDirectHTTPCheckins(t, env)

	alicePayload := adminCreateUserHTTP(t, env, map[string]any{
		"username": "alice", "email": "alice@example.test", "password": "AlicePass1!",
		"role": "manager", "must_change_password": false,
	})
	aliceID := adminCreateUserID(t, alicePayload)
	bobID := adminCreateUserID(t, adminCreateUserHTTP(t, env, map[string]any{
		"username": "bob", "email": "bob@example.test", "password": "BobPass12!",
		"role": "member", "must_change_password": false,
	}))

	aliceSession := loginWithPassword(t, env, "alice", "AlicePass1!")
	// Alice owns alpha and checks out files in two repositories.
	rec := env.request(t, http.MethodPost, "/api/v1/projects", aliceSession.Token, map[string]any{
		"slug": "alpha", "name": "Alpha", "visibility": "internal",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create alpha status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/alpha/repos", aliceSession.Token, map[string]any{"slug": "part-x"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create part-x status=%d body=%s", rec.Code, rec.Body.String())
	}
	repoX := decodeRepository(t, rec).ID
	seedHTTPMainCommit(t, env, repoX, "docs/a.txt", "admin-detail-seed-a", []byte("a\n"))
	seedHTTPMainCommit(t, env, repoX, "docs/b.txt", "admin-detail-seed-b", []byte("b\n"))
	rec = env.request(t, http.MethodPost, "/api/v1/repos/"+strconv.FormatInt(repoX, 10)+"/checkout", aliceSession.Token, map[string]any{
		"paths": []string{"docs/a.txt", "docs/b.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("alice checkout x status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/alpha/repos", aliceSession.Token, map[string]any{"slug": "part-y"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create part-y status=%d body=%s", rec.Code, rec.Body.String())
	}
	repoY := decodeRepository(t, rec).ID
	seedHTTPMainCommit(t, env, repoY, "docs/c.txt", "admin-detail-seed-c", []byte("c\n"))
	rec = env.request(t, http.MethodPost, "/api/v1/repos/"+strconv.FormatInt(repoY, 10)+"/checkout", aliceSession.Token, map[string]any{
		"paths": []string{"docs/c.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("alice checkout y status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Bob is a team member of alpha and owns archived project beta.
	rec = env.request(t, http.MethodPut, "/api/v1/projects/alpha/teams/mechanical/members", env.token, map[string]any{
		"user_ids": []int64{bobID},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("assign bob team status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{
		"slug": "beta", "name": "Beta", "owner_id": bobID,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create beta status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/beta/archive", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("archive beta status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Permissions and query validation.
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/users", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth admin users status=%d", rec.Code)
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/users", aliceSession.Token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("manager admin users status=%d", rec.Code)
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/users?bogus=1", env.token, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("bad query status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec = env.request(t, http.MethodGet, "/api/v1/admin/users?limit=10&offset=0", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list model.AdminUserList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode admin list: %v", err)
	}
	if list.Total != 3 || len(list.Users) != 3 {
		t.Fatalf("admin list total=%d users=%+v", list.Total, list.Users)
	}
	var alice, bob, server *model.AdminUserSummary
	for i := range list.Users {
		if i > 0 && list.Users[i].Username < list.Users[i-1].Username {
			t.Fatalf("admin users not sorted: %+v", list.Users)
		}
		switch list.Users[i].Username {
		case "alice":
			alice = &list.Users[i]
		case "bob":
			bob = &list.Users[i]
		case "admin":
			server = &list.Users[i]
		}
	}
	if alice == nil || bob == nil || server == nil {
		t.Fatalf("missing expected users: %+v", list.Users)
	}
	if alice.ID != aliceID || alice.Role != model.RoleManager || alice.ProjectLimit == nil || *alice.ProjectLimit != 5 ||
		alice.ProjectLimitSource != "default" || alice.ProjectsOwned != 1 || alice.ProjectsCount != 1 ||
		alice.LastSignInAt == nil || alice.Sessions != 1 || alice.Disabled || alice.MustChangePassword || alice.ServerAccount ||
		alice.CreatedAt == "" {
		t.Fatalf("alice summary = %+v", alice)
	}
	if bob.Role != model.RoleMember || bob.ProjectsOwned != 1 || bob.ProjectsCount != 2 ||
		bob.LastSignInAt != nil || bob.Sessions != 0 || bob.ServerAccount {
		t.Fatalf("bob summary = %+v", bob)
	}
	if !server.ServerAccount || server.ID != env.user.ID {
		t.Fatalf("server account summary = %+v", server)
	}

	// Detail includes projects/teams and one checked_out entry per repository.
	rec = env.request(t, http.MethodGet, "/api/v1/admin/users/"+intString(aliceID), env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	var aliceDetail model.AdminUserDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &aliceDetail); err != nil {
		t.Fatalf("decode alice detail: %v", err)
	}
	if aliceDetail.ID != aliceID || len(aliceDetail.Projects) != 1 ||
		aliceDetail.Projects[0].Slug != "alpha" || !aliceDetail.Projects[0].Owner || aliceDetail.Projects[0].Archived ||
		len(aliceDetail.CheckedOut) != 2 ||
		aliceDetail.CheckedOut[0].Project != "alpha" || aliceDetail.CheckedOut[0].Repository != "part-x" ||
		aliceDetail.CheckedOut[1].Repository != "part-y" || aliceDetail.CheckedOut[0].Since == "" {
		t.Fatalf("alice detail = %+v", aliceDetail)
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/users/"+intString(bobID), aliceSession.Token, nil); rec.Code != http.StatusForbidden {
		t.Fatalf("manager detail status=%d", rec.Code)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/admin/users/"+intString(bobID), env.token, nil)
	var bobDetail model.AdminUserDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &bobDetail); err != nil {
		t.Fatalf("decode bob detail: %v", err)
	}
	if len(bobDetail.Projects) != 2 {
		t.Fatalf("bob projects = %+v", bobDetail.Projects)
	}
	alphaProject := bobDetail.Projects[0]
	betaProject := bobDetail.Projects[1]
	if alphaProject.Slug != "alpha" || alphaProject.Owner || len(alphaProject.Teams) != 1 ||
		alphaProject.Teams[0].Slug != "mechanical" || alphaProject.Teams[0].Name == "" {
		t.Fatalf("bob alpha project = %+v", alphaProject)
	}
	if betaProject.Slug != "beta" || !betaProject.Owner || !betaProject.Archived || len(betaProject.Teams) != 0 {
		t.Fatalf("bob beta project = %+v", betaProject)
	}
	if len(bobDetail.CheckedOut) != 0 {
		t.Fatalf("bob checked_out = %+v", bobDetail.CheckedOut)
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/users/99999", env.token, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("missing admin user status=%d", rec.Code)
	}
}

func TestAdminUsersHTTPCreateDefaultsEmailAndSecrets(t *testing.T) {
	env := newTestEnv(t)
	var logBuffer bytes.Buffer
	env.handler = configuredHandler(env, func(cfg *Config) {
		cfg.Logger = slog.New(slog.NewJSONHandler(&logBuffer, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})

	created := adminCreateUserHTTP(t, env, map[string]any{
		"username": "temp", "email": "temp@example.test", "password": "TempPass123!",
		"role": "member",
	})
	if created["email"] != "not_requested" || created["must_change_password"] != true {
		t.Fatalf("created result = %+v", created)
	}
	tempSession := loginWithPassword(t, env, "temp", "TempPass123!")
	if !tempSession.MustChangePassword || tempSession.MinPasswordLength != 8 {
		t.Fatalf("temp login fields = %+v", tempSession)
	}
	rec := env.request(t, http.MethodGet, "/api/v1/auth/me", tempSession.Token, nil)
	var me map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &me)
	if rec.Code != http.StatusOK || me["must_change_password"] != true || me["min_password_length"] != float64(8) {
		t.Fatalf("temp me = %+v status=%d", me, rec.Code)
	}

	// Setting false changes omitted default; explicit true overrides.
	settings := serverconfig.BuiltinSettings()
	falseValue := false
	settings.Defaults.User.ChangeTemporaryPassword = &falseValue
	if err := env.service.SaveServerSettings(context.Background(), env.user, settings, nil); err != nil {
		t.Fatalf("save change_temporary_password false: %v", err)
	}
	auto := adminCreateUserHTTP(t, env, map[string]any{
		"username": "auto", "email": "auto@example.test", "password": "AutoPass123!",
	})
	if auto["must_change_password"] != false {
		t.Fatalf("auto create = %+v want false", auto)
	}
	explicit := adminCreateUserHTTP(t, env, map[string]any{
		"username": "explicit", "email": "explicit@example.test", "password": "Explicit123!",
		"must_change_password": true,
	})
	if explicit["must_change_password"] != true {
		t.Fatalf("explicit create = %+v want true", explicit)
	}

	// send_email without email configured refuses before creating.
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users", env.token, map[string]any{
		"username": "nomail", "email": "nomail@example.test", "password": "NoMailPass1!",
		"send_email": true, "server_address": "https://pdm.example.test:8443",
	})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "email_not_set_up" {
		t.Fatalf("send_email unset status=%d body=%s", rec.Code, rec.Body.String())
	}
	var count int
	_ = env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM users WHERE username = 'nomail'`).Scan(&count)
	if count != 0 {
		t.Fatal("email_not_set_up must not create user")
	}

	transport := &fakeServerEmailTransport{}
	configureHTTPServerEmail(t, env, transport)
	invalidAddresses := []string{"", "ftp://pdm.example.test:21", "https://user:pw@pdm.example.test:8443",
		"https://pdm.example.test:8443/path", "https://pdm.example.test:8443/seg", "https://pdm.example.test:8443?x=1",
		"https://pdm.example.test:"}
	for i, address := range invalidAddresses {
		rec = env.request(t, http.MethodPost, "/api/v1/admin/users", env.token, map[string]any{
			"username": fmt.Sprintf("bad%d", i), "email": fmt.Sprintf("bad%d@example.test", i),
			"password": "BadAddress1!", "send_email": true, "server_address": address,
		})
		if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
			t.Fatalf("invalid server_address %q status=%d body=%s", address, rec.Code, rec.Body.String())
		}
	}
	_ = env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM users WHERE username LIKE 'bad%'`).Scan(&count)
	if count != 0 {
		t.Fatal("invalid server_address must not create users")
	}

	temporary := "TempOnlySecret9!"
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users", env.token, map[string]any{
		"username": "mailed", "email": "mailed@example.test", "password": temporary,
		"role": "member", "send_email": true, "server_address": "https://pdm.example.test:8443",
	})
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"email":"sent"`) {
		t.Fatalf("mailed create status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), temporary) {
		t.Fatal("response leaked temporary password")
	}
	transport.mu.Lock()
	if len(transport.sent) != 1 || transport.sent[0].To != "mailed@example.test" ||
		!strings.Contains(transport.sent[0].Body, "https://pdm.example.test:8443") ||
		!strings.Contains(transport.sent[0].Body, "mailed") ||
		!strings.Contains(transport.sent[0].Body, temporary) {
		t.Fatalf("sent email = %+v", transport.sent)
	}
	transport.mu.Unlock()

	// Without a port, the address is accepted and the email uses it as provided.
	noPortTemp := "NoPortSecret5!"
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users", env.token, map[string]any{
		"username": "mailnoport", "email": "mailnoport@example.test", "password": noPortTemp,
		"send_email": true, "server_address": "https://pdm.example.test",
	})
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"email":"sent"`) {
		t.Fatalf("no-port mailed create status=%d body=%s", rec.Code, rec.Body.String())
	}
	transport.mu.Lock()
	if len(transport.sent) != 2 || !strings.Contains(transport.sent[1].Body, "https://pdm.example.test\n") ||
		strings.Contains(transport.sent[1].Body, "pdm.example.test:") {
		t.Fatalf("no-port sent email = %+v", transport.sent)
	}
	transport.mu.Unlock()

	// Failed email keeps user and leaks no secret anywhere.
	transport.mu.Lock()
	transport.err = errors.New("smtp failed for " + temporary)
	transport.mu.Unlock()
	failedTemp := "FailedMailSecret7!"
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users", env.token, map[string]any{
		"username": "mailfail", "email": "mailfail@example.test", "password": failedTemp,
		"send_email": true, "server_address": "https://pdm.example.test:8443",
	})
	if rec.Code != http.StatusCreated || !strings.Contains(rec.Body.String(), `"email":"failed"`) {
		t.Fatalf("failed mail create status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM users WHERE username = 'mailfail'`).Scan(&count)
	if count != 1 {
		t.Fatal("failed email must not undo user creation")
	}
	var auditBlob string
	rows, err := env.db.QueryContext(context.Background(), `SELECT metadata_json FROM audit_events`)
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	for rows.Next() {
		var metadata string
		_ = rows.Scan(&metadata)
		auditBlob += metadata
	}
	rows.Close()
	combined := rec.Body.String() + logBuffer.String() + auditBlob
	for _, secret := range []string{temporary, noPortTemp, failedTemp} {
		if strings.Contains(combined, secret) {
			t.Fatalf("temporary password %q leaked in response/log/audit", secret)
		}
	}
	var createdActor int64
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT actor_id FROM audit_events WHERE action = 'auth.user_created' ORDER BY id DESC LIMIT 1`,
	).Scan(&createdActor); err != nil || createdActor != env.user.ID {
		t.Fatalf("auth.user_created actor=%d err=%v", createdActor, err)
	}
}

func TestAdminUsersHTTPPasswordResetSignOutAndReleaseLocks(t *testing.T) {
	env := newTestEnv(t)
	allowDirectHTTPCheckins(t, env)
	targetID := adminCreateUserID(t, adminCreateUserHTTP(t, env, map[string]any{
		"username": "target", "email": "target@example.test", "password": "InitialPass1!",
		"role": "manager", "must_change_password": false,
	}))
	admin2ID := adminCreateUserID(t, adminCreateUserHTTP(t, env, map[string]any{
		"username": "admin2", "email": "admin2@example.test", "password": "Admin2Pass1!",
		"role": "admin", "must_change_password": false,
	}))
	admin2Session := loginWithPassword(t, env, "admin2", "Admin2Pass1!")
	targetSession1 := loginWithPassword(t, env, "target", "InitialPass1!")
	targetSession2 := loginWithPassword(t, env, "target", "InitialPass1!")
	rec := env.request(t, http.MethodPost, "/api/v1/auth/tokens", targetSession1.Token, map[string]any{"name": "target-token"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("issue target token status=%d body=%s", rec.Code, rec.Body.String())
	}
	var issued model.IssuedAPIToken
	_ = json.Unmarshal(rec.Body.Bytes(), &issued)

	// Guard errors for password reset.
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(admin2ID)+"/password", admin2Session.Token, map[string]any{"password": "AnotherPass2!"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "self_lockout" {
		t.Fatalf("self reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(env.user.ID)+"/password", admin2Session.Token, map[string]any{"password": "AnotherPass2!"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "server_account" {
		t.Fatalf("server account reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(targetID)+"/password", targetSession1.Token, map[string]any{"password": "AnotherPass2!"}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/users/99999/password", env.token, map[string]any{"password": "AnotherPass2!"}); rec.Code != http.StatusNotFound {
		t.Fatalf("missing reset status=%d", rec.Code)
	}
	disabledID := adminCreateUserID(t, adminCreateUserHTTP(t, env, map[string]any{
		"username": "disableduser", "email": "disabled@example.test", "password": "DisabledPass1!",
		"must_change_password": false,
	}))
	if rec := env.request(t, http.MethodPost, "/api/v1/users/"+intString(disabledID)+"/disable", env.token, map[string]any{}); rec.Code != http.StatusOK {
		t.Fatalf("disable for reset test status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(disabledID)+"/password", env.token, map[string]any{"password": "AnotherPass2!"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "user_disabled" {
		t.Fatalf("disabled reset status=%d body=%s", rec.Code, rec.Body.String())
	}

	// send_email without server email changes nothing.
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(targetID)+"/password", admin2Session.Token, map[string]any{
		"password": "NoEmailChange1!", "send_email": true, "server_address": "https://pdm.example.test:8443",
	})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "email_not_set_up" {
		t.Fatalf("reset without email status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/auth/me", targetSession1.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("failed no-email reset revoked session: %d", rec.Code)
	}

	// Reset with no email: revokes sessions/tokens and forces change.
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(targetID)+"/password", admin2Session.Token, map[string]any{
		"password": "ResetPass123!",
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"email":"not_requested"`) {
		t.Fatalf("reset no email status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "ResetPass123!") {
		t.Fatal("reset response leaked password")
	}
	for _, token := range []string{targetSession1.Token, targetSession2.Token, issued.Token} {
		if rec := env.request(t, http.MethodGet, "/api/v1/auth/me", token, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("old target token status=%d want 401", rec.Code)
		}
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{"username": "target", "password": "InitialPass1!"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old password login status=%d", rec.Code)
	}
	resetSession := loginWithPassword(t, env, "target", "ResetPass123!")
	if !resetSession.MustChangePassword {
		t.Fatalf("reset session must_change_password false: %+v", resetSession)
	}
	var resetActor int64
	var resetMeta string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT actor_id, metadata_json FROM audit_events WHERE action = 'auth.user_password_reset' ORDER BY id DESC LIMIT 1`,
	).Scan(&resetActor, &resetMeta); err != nil || resetActor != admin2ID || strings.Contains(resetMeta, "ResetPass123!") {
		t.Fatalf("password reset audit actor=%d metadata=%s err=%v", resetActor, resetMeta, err)
	}

	// Email reset success/failure does not undo password change; no password leaks.
	transport := &fakeServerEmailTransport{}
	configureHTTPServerEmail(t, env, transport)
	var logBuffer bytes.Buffer
	env.handler = configuredHandler(env, func(cfg *Config) {
		cfg.Logger = slog.New(slog.NewJSONHandler(&logBuffer, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	mailTemp := "MailResetSecret8!"
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(targetID)+"/password", env.token, map[string]any{
		"password": mailTemp, "send_email": true, "server_address": "https://pdm.example.test:8443",
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"email":"sent"`) || strings.Contains(rec.Body.String(), mailTemp) {
		t.Fatalf("email reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	transport.mu.Lock()
	if len(transport.sent) != 1 || !strings.Contains(transport.sent[0].Body, mailTemp) ||
		!strings.Contains(transport.sent[0].Body, "target") || !strings.Contains(transport.sent[0].Body, "https://pdm.example.test:8443") {
		t.Fatalf("reset email = %+v", transport.sent)
	}
	transport.mu.Unlock()
	transport.mu.Lock()
	transport.err = errors.New("mail failed " + mailTemp)
	transport.mu.Unlock()
	failTemp := "MailFailSecret6!"
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(targetID)+"/password", env.token, map[string]any{
		"password": failTemp, "send_email": true, "server_address": "https://pdm.example.test:8443",
	})
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"email":"failed"`) {
		t.Fatalf("failed email reset status=%d body=%s", rec.Code, rec.Body.String())
	}
	loginWithPassword(t, env, "target", failTemp)
	if strings.Contains(logBuffer.String(), mailTemp) || strings.Contains(logBuffer.String(), failTemp) {
		t.Fatalf("log leaked temporary password: %s", logBuffer.String())
	}

	// Sign-out counts and guards.
	signoutID := adminCreateUserID(t, adminCreateUserHTTP(t, env, map[string]any{
		"username": "signout", "email": "signout@example.test", "password": "SignOutPass1!",
		"must_change_password": false,
	}))
	signSession1 := loginWithPassword(t, env, "signout", "SignOutPass1!")
	signSession2 := loginWithPassword(t, env, "signout", "SignOutPass1!")
	rec = env.request(t, http.MethodPost, "/api/v1/auth/tokens", signSession1.Token, map[string]any{"name": "signout-token"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("signout token issue status=%d", rec.Code)
	}
	// Add expired rows; sign-out counts only what was still valid.
	nowText := time.Now().UTC().Format(time.RFC3339Nano)
	expiredText := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)
	if _, err := env.db.ExecContext(context.Background(),
		`INSERT INTO user_sessions (user_id, token_hash, expires_at, created_at) VALUES (?, 'expired-session', ?, ?)`,
		signoutID, expiredText, expiredText); err != nil {
		t.Fatalf("insert expired session: %v", err)
	}
	if _, err := env.db.ExecContext(context.Background(),
		`INSERT INTO user_api_tokens (user_id, name, token_prefix, token_hash, expires_at, created_at) VALUES (?, 'expired', 'pdp_api_exp', 'expired-token', ?, ?)`,
		signoutID, expiredText, nowText); err != nil {
		t.Fatalf("insert expired token: %v", err)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(signoutID)+"/sign-out", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("signout status=%d body=%s", rec.Code, rec.Body.String())
	}
	var signResult service.AdminSignOutResult
	if err := json.Unmarshal(rec.Body.Bytes(), &signResult); err != nil || signResult.Sessions != 2 || signResult.Tokens != 1 {
		t.Fatalf("signout result=%+v err=%v body=%s", signResult, err, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/auth/me", signSession1.Token, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("signed-out session status=%d", rec.Code)
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/auth/me", signSession2.Token, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("signed-out second session status=%d", rec.Code)
	}
	var signAudit string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT metadata_json FROM audit_events WHERE action = 'auth.user_signed_out' ORDER BY id DESC LIMIT 1`,
	).Scan(&signAudit); err != nil || !strings.Contains(signAudit, `"revokedSessions":2`) || !strings.Contains(signAudit, `"revokedApiTokens":1`) {
		t.Fatalf("signout audit metadata = %s err=%v", signAudit, err)
	}
	rec = env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(signoutID)+"/sign-out", env.token, nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &signResult)
	if rec.Code != http.StatusOK || signResult.Sessions != 0 || signResult.Tokens != 0 {
		t.Fatalf("second signout status=%d result=%+v", rec.Code, signResult)
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(admin2ID)+"/sign-out", admin2Session.Token, nil); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "self_lockout" {
		t.Fatalf("self signout status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/admin/users/"+intString(env.user.ID)+"/sign-out", env.token, nil); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "server_account" {
		t.Fatalf("server account signout status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Disable with release_locks releases all checked-out locks in the same change.
	workerID := adminCreateUserID(t, adminCreateUserHTTP(t, env, map[string]any{
		"username": "worker", "email": "worker@example.test", "password": "WorkerPass1!",
		"role": "manager", "must_change_password": false,
	}))
	workerSession := loginWithPassword(t, env, "worker", "WorkerPass1!")
	rec = env.request(t, http.MethodPost, "/api/v1/projects", workerSession.Token, map[string]any{
		"slug": "worker-proj", "name": "Worker Proj",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("worker create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/worker-proj/repos", workerSession.Token, map[string]any{"slug": "part-w"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("worker create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	workerRepo := decodeRepository(t, rec).ID
	seedHTTPMainCommit(t, env, workerRepo, "docs/w.txt", "worker-seed-w", []byte("w\n"))
	rec = env.request(t, http.MethodPost, "/api/v1/repos/"+strconv.FormatInt(workerRepo, 10)+"/checkout", workerSession.Token, map[string]any{
		"paths": []string{"docs/w.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("worker checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	lockCount := func() int {
		var n int
		if err := env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM file_locks WHERE owner_id = ?`, workerID).Scan(&n); err != nil {
			t.Fatalf("count locks: %v", err)
		}
		return n
	}
	if lockCount() == 0 {
		t.Fatal("worker checkout created no locks")
	}
	// Empty body works as today (does not release locks).
	if rec := env.request(t, http.MethodPost, "/api/v1/users/"+intString(workerID)+"/disable", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("disable empty body status=%d body=%s", rec.Code, rec.Body.String())
	}
	if lockCount() == 0 {
		t.Fatal("disable without release_locks unexpectedly released locks")
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/users/"+intString(workerID)+"/enable", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("re-enable worker status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/users/"+intString(workerID)+"/disable", env.token, map[string]any{
		"release_locks": true, "bogus": true,
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("disable unknown field status=%d body=%s", rec.Code, rec.Body.String())
	}
	if lockCount() == 0 {
		t.Fatal("rejected disable changed locks")
	}
	rec = env.request(t, http.MethodPost, "/api/v1/users/"+intString(workerID)+"/disable", env.token, map[string]any{"release_locks": true})
	if rec.Code != http.StatusOK {
		t.Fatalf("disable release_locks status=%d body=%s", rec.Code, rec.Body.String())
	}
	if lockCount() != 0 {
		t.Fatalf("locks left after release_locks disable: %d", lockCount())
	}
	var disableMeta string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT metadata_json FROM audit_events WHERE action = 'auth.user_disabled' ORDER BY id DESC LIMIT 1`,
	).Scan(&disableMeta); err != nil || !strings.Contains(disableMeta, `"releasedLocks":`) {
		t.Fatalf("disable audit metadata = %s err=%v", disableMeta, err)
	}
}

func TestAdminUsersHTTPPatchUsernameEmailHistoryConflictAndServerAccount(t *testing.T) {
	env := newTestEnv(t)
	oldID := adminCreateUserID(t, adminCreateUserHTTP(t, env, map[string]any{
		"username": "oldname", "email": "old@example.test", "password": "OldPass123!",
		"role": "manager", "must_change_password": false,
	}))
	otherID := adminCreateUserID(t, adminCreateUserHTTP(t, env, map[string]any{
		"username": "other", "email": "other@example.test", "password": "OtherPass1!",
		"role": "member", "must_change_password": false,
	}))
	oldSession := loginWithPassword(t, env, "oldname", "OldPass123!")

	rec := env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(oldID), env.token, map[string]any{
		"username": "newname", "email": "new@example.test",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("rename status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, "/api/v1/admin/users/"+intString(oldID), env.token, nil)
	var detail model.AdminUserDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil || detail.Username != "newname" || detail.Email != "new@example.test" {
		t.Fatalf("renamed detail=%+v err=%v", detail, err)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/auth/me", oldSession.Token, nil)
	var me model.AuthMe
	if err := json.Unmarshal(rec.Body.Bytes(), &me); err != nil || rec.Code != http.StatusOK || me.ID != oldID || me.Username != "newname" {
		t.Fatalf("old session after rename status=%d me=%+v err=%v", rec.Code, me, err)
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{"username": "oldname", "password": "OldPass123!"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old username login status=%d", rec.Code)
	}
	newSession := loginWithPassword(t, env, "newname", "OldPass123!")
	if newSession.User.ID != oldID {
		t.Fatalf("new username login identity = %+v", newSession.User)
	}
	// Old history keeps the old name; the change audit records old and new.
	var createMeta string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT metadata_json FROM audit_events WHERE action = 'auth.user_created' AND actor_id = ? ORDER BY id ASC LIMIT 1`, env.user.ID,
	).Scan(&createMeta); err != nil || !strings.Contains(createMeta, `"username":"oldname"`) {
		t.Fatalf("old creation audit = %s err=%v", createMeta, err)
	}
	var updateMeta string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT metadata_json FROM audit_events WHERE action = 'auth.user_updated' ORDER BY id DESC LIMIT 1`,
	).Scan(&updateMeta); err != nil || !strings.Contains(updateMeta, `"oldUsername":"oldname"`) || !strings.Contains(updateMeta, `"changedUsername":"newname"`) {
		t.Fatalf("rename audit = %s err=%v", updateMeta, err)
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(oldID), env.token, map[string]any{"username": "other"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "user_exists" {
		t.Fatalf("duplicate username status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(oldID), env.token, map[string]any{"email": "other@example.test"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "user_exists" {
		t.Fatalf("duplicate email status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(otherID), env.token, map[string]any{"username": "bad name"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid username status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(otherID), env.token, map[string]any{"email": "bad-email"}); rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid email status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(env.user.ID), env.token, map[string]any{"username": "renamed-admin", "email": "a@example.test"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "server_account" {
		t.Fatalf("server account rename status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/users/"+intString(oldID), newSession.Token, map[string]any{"username": "nope"}); rec.Code != http.StatusForbidden {
		t.Fatalf("non-admin rename status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPatch, "/api/v1/admin/users/99999", env.token, map[string]any{"username": "nope"}); rec.Code != http.StatusNotFound {
		t.Fatalf("missing rename status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestLegacyCreateUserRejectsAdminOnlyFieldsHTTP(t *testing.T) {
	env := newTestEnv(t)
	for i, field := range []string{"must_change_password", "send_email", "server_address"} {
		body := map[string]any{
			"username": fmt.Sprintf("legacybad%d", i), "email": fmt.Sprintf("legacybad%d@example.test", i),
			"password": "LegacyPass1!",
		}
		body[field] = true
		if field == "server_address" {
			body[field] = "https://pdm.example.test"
		}
		rec := env.request(t, http.MethodPost, "/api/v1/users", env.token, body)
		if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
			t.Fatalf("legacy create with %s status=%d body=%s", field, rec.Code, rec.Body.String())
		}
	}
	var count int
	_ = env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM users WHERE username LIKE 'legacybad%'`).Scan(&count)
	if count != 0 {
		t.Fatalf("legacy rejected requests created %d users", count)
	}
	rec := env.request(t, http.MethodPost, "/api/v1/users", env.token, map[string]any{
		"username": "legacyok", "email": "legacyok@example.test", "password": "LegacyPass1!",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("legacy valid create status=%d body=%s", rec.Code, rec.Body.String())
	}
	var created model.User
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.ID == 0 || created.Username != "legacyok" {
		t.Fatalf("decode legacy user: %+v err=%v", created, err)
	}
	session := loginWithPassword(t, env, "legacyok", "LegacyPass1!")
	if session.MustChangePassword {
		t.Fatalf("legacy create must_change_password = true, want old behavior false")
	}
}

func TestAuthPasswordChangeAndMustChangeRouteGateHTTP(t *testing.T) {
	env := newTestEnv(t)
	userID := adminCreateUserID(t, adminCreateUserHTTP(t, env, map[string]any{
		"username": "pwduser", "email": "pwduser@example.test", "password": "CurrentPass1!",
		"role": "manager", "must_change_password": false,
	}))
	sessionA := loginWithPassword(t, env, "pwduser", "CurrentPass1!")
	sessionB := loginWithPassword(t, env, "pwduser", "CurrentPass1!")

	rec := env.request(t, http.MethodPost, "/api/v1/auth/tokens", sessionA.Token, map[string]any{"name": "stay-token"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("issue api token before password change status=%d body=%s", rec.Code, rec.Body.String())
	}
	var apiToken model.IssuedAPIToken
	if err := json.Unmarshal(rec.Body.Bytes(), &apiToken); err != nil {
		t.Fatalf("decode issued api token: %v", err)
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/auth/password", sessionA.Token, map[string]any{
		"current_password": "wrong-password", "new_password": "NewPass123!",
	}); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "wrong_password" {
		t.Fatalf("wrong current password status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/auth/password", sessionA.Token, map[string]any{
		"current_password": "CurrentPass1!", "new_password": "CurrentPass1!",
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "password_unchanged" {
		t.Fatalf("unchanged password status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/auth/password", sessionA.Token, map[string]any{
		"current_password": "CurrentPass1!", "new_password": "short",
	}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_password" {
		t.Fatalf("short new password status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/auth/password", sessionA.Token, map[string]any{
		"current_password": "CurrentPass1!", "new_password": "NewPass123!",
	}); rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "NewPass123!") {
		t.Fatalf("change password status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/auth/me", sessionA.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("current session after password change status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/auth/me", sessionB.Token, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("other session after password change status=%d want 401", rec.Code)
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/auth/me", apiToken.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("api token after self password change status=%d body=%s, want unaffected", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{"username": "pwduser", "password": "CurrentPass1!"}); rec.Code != http.StatusUnauthorized {
		t.Fatalf("old password login status=%d", rec.Code)
	}
	loginWithPassword(t, env, "pwduser", "NewPass123!")
	var changedActor int64
	var changedMeta string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT actor_id, metadata_json FROM audit_events WHERE action = 'auth.password_changed' ORDER BY id DESC LIMIT 1`,
	).Scan(&changedActor, &changedMeta); err != nil || changedActor != userID || strings.Contains(changedMeta, "NewPass123!") {
		t.Fatalf("password changed audit actor=%d meta=%s err=%v", changedActor, changedMeta, err)
	}

	// Must-change gate over authenticated routes and allowed/public surface.
	adminCreateUserHTTP(t, env, map[string]any{
		"username": "gated", "email": "gated@example.test", "password": "TempPass123!",
		"role": "manager", "must_change_password": true,
	})
	gated := loginWithPassword(t, env, "gated", "TempPass123!")
	if !gated.MustChangePassword || gated.MinPasswordLength != 8 {
		t.Fatalf("gated login = %+v", gated)
	}
	rec = env.request(t, http.MethodGet, "/api/v1/auth/me", gated.Token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("gated me status=%d body=%s", rec.Code, rec.Body.String())
	}
	var gatedMe model.AuthMe
	if err := json.Unmarshal(rec.Body.Bytes(), &gatedMe); err != nil || !gatedMe.MustChangePassword || gatedMe.MinPasswordLength != 8 {
		t.Fatalf("gated me = %+v err=%v", gatedMe, err)
	}
	blocked := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/auth/tokens"},
		{http.MethodGet, "/api/v1/auth/tokens"},
		{http.MethodDelete, "/api/v1/auth/tokens/1"},
		{http.MethodPost, "/api/v1/auth/bootstrap/rotate"},
		{http.MethodPost, "/api/v1/auth/bootstrap/disable"},
		{http.MethodPost, "/api/v1/users"},
		{http.MethodGet, "/api/v1/users"},
		{http.MethodGet, "/api/v1/users/1"},
		{http.MethodGet, "/api/v1/admin/users"},
		{http.MethodGet, "/api/v1/admin/users/1"},
		{http.MethodPost, "/api/v1/admin/users"},
		{http.MethodPatch, "/api/v1/admin/users/1"},
		{http.MethodPost, "/api/v1/admin/users/1/password"},
		{http.MethodPost, "/api/v1/admin/users/1/sign-out"},
		{http.MethodGet, "/api/v1/admin/server"},
		{http.MethodPost, "/api/v1/admin/server/storage/test"},
		{http.MethodPost, "/api/v1/admin/server/email/test"},
		{http.MethodGet, "/api/v1/admin/settings"},
		{http.MethodPut, "/api/v1/admin/settings"},
		{http.MethodPut, "/api/v1/admin/settings/logo"},
		{http.MethodDelete, "/api/v1/admin/settings/logo"},
		{http.MethodPost, "/api/v1/users/1/disable"},
		{http.MethodPost, "/api/v1/users/1/enable"},
		{http.MethodGet, "/api/v1/projects"},
		{http.MethodPost, "/api/v1/projects"},
		{http.MethodGet, "/api/v1/projects/p"},
		{http.MethodPatch, "/api/v1/projects/p"},
		{http.MethodDelete, "/api/v1/projects/p"},
		{http.MethodPost, "/api/v1/projects/p/archive"},
		{http.MethodPost, "/api/v1/projects/p/unarchive"},
		{http.MethodGet, "/api/v1/projects/p/storage-quota"},
		{http.MethodPatch, "/api/v1/projects/p/storage-quota"},
		{http.MethodPost, "/api/v1/projects/p/policy/validate"},
		{http.MethodPost, "/api/v1/projects/p/repos"},
		{http.MethodGet, "/api/v1/projects/p/repos"},
		{http.MethodGet, "/api/v1/projects/p/repos/r"},
		{http.MethodPatch, "/api/v1/projects/p/repos/r"},
		{http.MethodDelete, "/api/v1/projects/p/repos/r"},
		{http.MethodPost, "/api/v1/projects/p/repos/r/archive"},
		{http.MethodPost, "/api/v1/projects/p/repos/r/unarchive"},
		{http.MethodGet, "/api/v1/projects/p/teams"},
		{http.MethodGet, "/api/v1/projects/p/teams/t/members"},
		{http.MethodGet, "/api/v1/projects/p/settings/approval"},
		{http.MethodPut, "/api/v1/projects/p/settings/approval"},
		{http.MethodPut, "/api/v1/projects/p/teams/t/members"},
		{http.MethodGet, "/api/v1/projects/p/users"},
		{http.MethodGet, "/api/v1/notifications"},
		{http.MethodPost, "/api/v1/notifications/read"},
		{http.MethodGet, "/api/v1/notifications/stream"},
		{http.MethodGet, "/api/v1/repos/1/metadata"},
		{http.MethodPatch, "/api/v1/repos/1/metadata"},
		{http.MethodGet, "/api/v1/repos/1/branches"},
		{http.MethodPost, "/api/v1/repos/1/branches"},
		{http.MethodPost, "/api/v1/repos/1/fork"},
		{http.MethodPost, "/api/v1/repos/1/sync/preview"},
		{http.MethodPost, "/api/v1/repos/1/sync/apply"},
		{http.MethodGet, "/api/v1/repos/1/sync/plans/1"},
		{http.MethodGet, "/api/v1/repos/1/branches/main"},
		{http.MethodDelete, "/api/v1/repos/1/branches/main"},
		{http.MethodGet, "/api/v1/repos/1/tree"},
		{http.MethodGet, "/api/v1/repos/1/files/a.txt"},
		{http.MethodGet, "/api/v1/repos/1/file-download?path=a.txt"},
		{http.MethodGet, "/api/v1/repos/1/commits"},
		{http.MethodGet, "/api/v1/repos/1/commits/abc"},
		{http.MethodGet, "/api/v1/repos/1/commits/abc/changes"},
		{http.MethodGet, "/api/v1/repos/1/commits/abc/diff"},
		{http.MethodGet, "/api/v1/repos/1/diff"},
		{http.MethodGet, "/api/v1/repos/1/work-items"},
		{http.MethodPost, "/api/v1/repos/1/work-items"},
		{http.MethodGet, "/api/v1/repos/1/work-items/1"},
		{http.MethodPatch, "/api/v1/repos/1/work-items/1"},
		{http.MethodPost, "/api/v1/repos/1/work-items/1/close"},
		{http.MethodPost, "/api/v1/repos/1/work-items/1/reopen"},
		{http.MethodGet, "/api/v1/repos/1/work-items/1/comments"},
		{http.MethodPost, "/api/v1/repos/1/work-items/1/comments"},
		{http.MethodPost, "/api/v1/repos/1/work-items/1/relations"},
		{http.MethodDelete, "/api/v1/repos/1/work-items/1/relations/type/2"},
		{http.MethodGet, "/api/v1/repos/1/work-items/1/linked-paths"},
		{http.MethodPut, "/api/v1/repos/1/work-items/1/linked-paths"},
		{http.MethodGet, "/api/v1/repos/1/work-items/1/attachments"},
		{http.MethodPost, "/api/v1/repos/1/work-items/1/attachments"},
		{http.MethodPost, "/api/v1/repos/1/work-items/1/attachments/upload-target"},
		{http.MethodGet, "/api/v1/repos/1/work-items/1/attachments/1"},
		{http.MethodGet, "/api/v1/repos/1/work-items/1/attachments/1/download"},
		{http.MethodDelete, "/api/v1/repos/1/work-items/1/attachments/1"},
		{http.MethodGet, "/api/v1/repos/1/pull-requests"},
		{http.MethodPost, "/api/v1/repos/1/pull-requests"},
		{http.MethodGet, "/api/v1/repos/1/pull-requests/1"},
		{http.MethodGet, "/api/v1/repos/1/pull-requests/1/diff"},
		{http.MethodGet, "/api/v1/repos/1/pull-requests/1/reviews"},
		{http.MethodPost, "/api/v1/repos/1/pull-requests/1/reviews"},
		{http.MethodPost, "/api/v1/repos/1/pull-requests/1/release"},
		{http.MethodPost, "/api/v1/repos/1/pull-requests/1/request-review"},
		{http.MethodPut, "/api/v1/repos/1/dependency-graph"},
		{http.MethodGet, "/api/v1/repos/1/dependency-graph"},
		{http.MethodPost, "/api/v1/repos/1/checkout"},
		{http.MethodPost, "/api/v1/repos/1/checkout/append"},
		{http.MethodPost, "/api/v1/repos/1/checkin"},
		{http.MethodPost, "/api/v1/repos/1/objects"},
		{http.MethodGet, "/api/v1/repos/1/locks"},
		{http.MethodPost, "/api/v1/repos/1/locks/heartbeat"},
		{http.MethodPost, "/api/v1/repos/1/locks/1/transfer"},
		{http.MethodDelete, "/api/v1/repos/1/locks/group"},
		{http.MethodPost, "/api/v1/repos/1/jobs"},
		{http.MethodGet, "/api/v1/jobs/1"},
		{http.MethodPost, "/api/v1/jobs/1/cancel"},
		{http.MethodPost, "/api/v1/jobs/1/retry"},
		{http.MethodGet, "/api/v1/runners"},
		{http.MethodPost, "/api/v1/runners"},
		{http.MethodPost, "/api/v1/runners/join-keys"},
		{http.MethodGet, "/api/v1/runners/1"},
		{http.MethodPost, "/api/v1/runners/1/join-key"},
		{http.MethodPost, "/api/v1/runners/1/check"},
		{http.MethodPost, "/api/v1/runners/1/credentials/rotate"},
		{http.MethodGet, "/api/v1/runners/1/credentials"},
		{http.MethodDelete, "/api/v1/runners/1/credentials"},
		{http.MethodPost, "/api/v1/runners/1/revoke"},
		{http.MethodGet, "/api/v1/projects/p/audit-events"},
		{http.MethodGet, "/api/v1/projects/p/audit-events/export"},
		{http.MethodGet, "/api/v1/projects/p/notification-outbox"},
		{http.MethodGet, "/api/v1/projects/p/notification-deliveries"},
		{http.MethodGet, "/api/v1/projects/p/webhooks"},
		{http.MethodPost, "/api/v1/projects/p/webhooks"},
		{http.MethodGet, "/api/v1/projects/p/webhooks/s"},
		{http.MethodPatch, "/api/v1/projects/p/webhooks/s"},
		{http.MethodDelete, "/api/v1/projects/p/webhooks/s"},
		{http.MethodGet, "/api/v1/projects/p/views/repo"},
		{http.MethodGet, "/api/v1/projects/p/views/work-items"},
		{http.MethodGet, "/api/v1/projects/p/records"},
		{http.MethodGet, "/api/v1/repos/1/records"},
		{http.MethodGet, "/api/v1/repos/1/records/1"},
		{http.MethodGet, "/api/v1/repos/1/record-packages"},
		{http.MethodGet, "/api/v1/repos/1/record-packages/1"},
		{http.MethodGet, "/api/v1/jobs/1/record-package"},
	}
	for _, route := range blocked {
		rec := env.request(t, route.method, route.path, gated.Token, nil)
		if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "password_change_required" {
			t.Fatalf("must-change route %s %s status=%d body=%s", route.method, route.path, rec.Code, rec.Body.String())
		}
	}
	// Allowed authenticated routes and public requests work while must-change is set.
	if rec := env.request(t, http.MethodPost, "/api/v1/auth/logout", gated.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("allowed logout status=%d body=%s", rec.Code, rec.Body.String())
	}
	gated2 := loginWithPassword(t, env, "gated", "TempPass123!")
	if rec := env.request(t, http.MethodPost, "/api/v1/auth/password", gated2.Token, map[string]any{
		"current_password": "wrong", "new_password": "ChangedPass1!",
	}); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "wrong_password" {
		t.Fatalf("allowed auth/password status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/auth/password", gated2.Token, map[string]any{
		"current_password": "TempPass123!", "new_password": "ChangedPass1!",
	}); rec.Code != http.StatusOK {
		t.Fatalf("final gated password change status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodGet, "/api/v1/projects", gated2.Token, nil); rec.Code != http.StatusOK {
		t.Fatalf("projects after clearing must-change status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, publicPath := range []string{"/healthz", "/readyz", "/metrics"} {
		if rec := env.request(t, http.MethodGet, publicPath, "", nil); rec.Code != http.StatusOK {
			t.Fatalf("public %s status=%d", publicPath, rec.Code)
		}
	}
}
