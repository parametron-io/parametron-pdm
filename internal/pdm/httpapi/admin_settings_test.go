package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/serverconfig"
)

func adminSettingsMap() map[string]any {
	return map[string]any{
		"version": 1,
		"company": map[string]any{"name": "Acme Machinery", "time_zone": "UTC"},
		"defaults": map[string]any{
			"project": map[string]any{
				"approvals":        1,
				"storage_limit_gb": 20,
				"max_repositories": 50,
				"visibility":       "private",
				"ask_again":        true,
			},
			"user": map[string]any{
				"role":                      "member",
				"max_projects":              5,
				"min_password_length":       8,
				"session_hours":             12,
				"change_temporary_password": true,
			},
			"repository": map[string]any{
				"visibility":           "project",
				"main_branch":          "main",
				"max_file_mb":          500,
				"delete_merged_branch": true,
			},
		},
	}
}

func cloneSettingsMap(t *testing.T, input map[string]any) map[string]any {
	t.Helper()
	data, err := json.Marshal(input)
	if err != nil {
		t.Fatalf("marshal settings clone: %v", err)
	}
	var cloned map[string]any
	if err := json.Unmarshal(data, &cloned); err != nil {
		t.Fatalf("unmarshal settings clone: %v", err)
	}
	return cloned
}

func getAdminSettingsHTTP(t *testing.T, env testEnv, token string) (adminSettingsResponse, map[string]any) {
	t.Helper()
	rec := env.request(t, http.MethodGet, "/api/v1/admin/settings", token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET admin settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp adminSettingsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode admin settings: %v body=%s", err, rec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("decode admin settings map: %v", err)
	}
	settingsMap, _ := raw["settings"].(map[string]any)
	return resp, settingsMap
}

func putAdminSettingsHTTP(t *testing.T, env testEnv, token string, revision *string, settings map[string]any) *http.Response {
	t.Helper()
	rec := env.request(t, http.MethodPut, "/api/v1/admin/settings", token, map[string]any{
		"revision": revision, "settings": settings,
	})
	return rec.Result()
}

func putAdminSettingsRecorder(t *testing.T, env testEnv, token string, revision *string, settings map[string]any) *httpRecorderResult {
	t.Helper()
	rec := env.request(t, http.MethodPut, "/api/v1/admin/settings", token, map[string]any{
		"revision": revision, "settings": settings,
	})
	return &httpRecorderResult{code: rec.Code, body: rec.Body.String()}
}

type httpRecorderResult struct {
	code int
	body string
}

func decodeAdminResponse(t *testing.T, rec *httpRecorderResult) adminSettingsResponse {
	t.Helper()
	if rec.code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.code, rec.body)
	}
	var resp adminSettingsResponse
	if err := json.Unmarshal([]byte(rec.body), &resp); err != nil {
		t.Fatalf("decode admin response: %v body=%s", err, rec.body)
	}
	return resp
}

func decodeSettingsError(t *testing.T, rec *httpRecorderResult) (string, string) {
	t.Helper()
	var envelope errorEnvelope
	if err := json.Unmarshal([]byte(rec.body), &envelope); err != nil {
		t.Fatalf("decode error envelope: %v body=%s", err, rec.body)
	}
	field, _ := envelope.Error.Details["field"].(string)
	reason, _ := envelope.Error.Details["reason"].(string)
	return field, reason
}

func TestAdminSettingsHTTPAuthGetPutNoopStaleAndAudit(t *testing.T) {
	env := newTestEnv(t)
	manager := createUserViaHTTP(t, env, "manager", "manager")
	managerSession := loginViaHTTP(t, env, "manager")
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/settings", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET admin settings status=%d", rec.Code)
	}
	for _, request := range []struct {
		method string
		path   string
		body   any
	}{
		{http.MethodGet, "/api/v1/admin/settings", nil},
		{http.MethodPut, "/api/v1/admin/settings", map[string]any{"revision": nil, "settings": adminSettingsMap()}},
		{http.MethodPut, "/api/v1/admin/settings/logo", map[string]any{"revision": nil, "logo_base64": base64.StdEncoding.EncodeToString(setupTestPNG(t))}},
		{http.MethodDelete, "/api/v1/admin/settings/logo", nil},
	} {
		rec := env.request(t, request.method, request.path, managerSession.Token, request.body)
		if rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
			t.Fatalf("non-admin %s %s status=%d body=%s", request.method, request.path, rec.Code, rec.Body.String())
		}
	}
	_ = manager

	initial, initialMap := getAdminSettingsHTTP(t, env, env.token)
	if initial.Revision != nil || initial.HasLogo {
		t.Fatalf("initial admin settings = %+v", initial)
	}
	if initial.Settings.Version != 1 || initial.Settings.Company != nil ||
		initial.Settings.Defaults.Project.Approvals != 1 ||
		initial.Settings.Defaults.Project.StorageLimitGB == nil || *initial.Settings.Defaults.Project.StorageLimitGB != 20 ||
		initial.Settings.Defaults.Project.MaxRepositories == nil || *initial.Settings.Defaults.Project.MaxRepositories != 50 ||
		initial.Settings.Defaults.Project.Visibility != "private" || !initial.Settings.Defaults.Project.AskAgain ||
		initial.Settings.Defaults.User.Role != "member" || initial.Settings.Defaults.User.MaxProjects == nil || *initial.Settings.Defaults.User.MaxProjects != 5 ||
		initial.Settings.Defaults.User.MinPasswordLength != 8 || initial.Settings.Defaults.User.SessionHours != 12 ||
		!initial.Settings.Defaults.User.ChangeTemporaryPassword ||
		initial.Settings.Defaults.Repository.Visibility != "project" || initial.Settings.Defaults.Repository.MainBranch != "main" ||
		initial.Settings.Defaults.Repository.MaxFileMB == nil || *initial.Settings.Defaults.Repository.MaxFileMB != 500 ||
		!initial.Settings.Defaults.Repository.DeleteMergedBranch {
		t.Fatalf("initial settings = %+v", initial.Settings)
	}
	for _, want := range []string{"version: 1", "visibility: private", "ask_again: true", "min_password_length: 8", "session_hours: 12", "change_temporary_password: true", "visibility: project", "main_branch: main", "max_file_mb: 500", "delete_merged_branch: true"} {
		if !strings.Contains(initial.Text, want) {
			t.Fatalf("initial text missing %q: %s", want, initial.Text)
		}
	}

	updatedMap := cloneSettingsMap(t, initialMap)
	updatedMap["company"] = map[string]any{"name": "Acme Machinery", "time_zone": "UTC"}
	project := updatedMap["defaults"].(map[string]any)["project"].(map[string]any)
	user := updatedMap["defaults"].(map[string]any)["user"].(map[string]any)
	repository := updatedMap["defaults"].(map[string]any)["repository"].(map[string]any)
	project["approvals"] = 2
	project["storage_limit_gb"] = nil
	project["max_repositories"] = 7
	project["visibility"] = "internal"
	project["ask_again"] = false
	user["role"] = "manager"
	user["max_projects"] = nil
	user["min_password_length"] = 12
	user["session_hours"] = 168
	user["change_temporary_password"] = false
	repository["visibility"] = "private"
	repository["main_branch"] = "trunk"
	repository["max_file_mb"] = nil
	repository["delete_merged_branch"] = false
	firstRec := putAdminSettingsRecorder(t, env, env.token, nil, updatedMap)
	first := decodeAdminResponse(t, firstRec)
	if first.Revision == nil || first.Revision == initial.Revision || first.HasLogo ||
		first.Settings.Defaults.Project.Approvals != 2 ||
		first.Settings.Defaults.Project.StorageLimitGB != nil ||
		first.Settings.Defaults.Project.MaxRepositories == nil || *first.Settings.Defaults.Project.MaxRepositories != 7 ||
		first.Settings.Defaults.Project.Visibility != "internal" || first.Settings.Defaults.Project.AskAgain ||
		first.Settings.Defaults.User.Role != "manager" || first.Settings.Defaults.User.MaxProjects != nil ||
		first.Settings.Defaults.User.MinPasswordLength != 12 || first.Settings.Defaults.User.SessionHours != 168 ||
		first.Settings.Defaults.User.ChangeTemporaryPassword ||
		first.Settings.Defaults.Repository.Visibility != "private" || first.Settings.Defaults.Repository.MainBranch != "trunk" ||
		first.Settings.Defaults.Repository.MaxFileMB != nil || first.Settings.Defaults.Repository.DeleteMergedBranch {
		t.Fatalf("updated settings = %+v", first)
	}
	text := first.Text
	for _, want := range []string{"storage_limit_gb: none", "max_repositories: 7", "visibility: internal", "ask_again: false", "max_projects: none", "min_password_length: 12", "session_hours: 168", "change_temporary_password: false", "name: Acme Machinery", "main_branch: trunk", "max_file_mb: none", "delete_merged_branch: false"} {
		if !strings.Contains(text, want) {
			t.Fatalf("updated text missing %q: %s", want, text)
		}
	}
	rev1 := *first.Revision
	repoDir := serverconfig.RepoPath(env.dataDir)
	head1, exists, err := gitstore.Head(context.Background(), repoDir, "main")
	if err != nil || !exists || head1 != rev1 {
		t.Fatalf("Head = %q exists=%v err=%v, want %s", head1, exists, err, rev1)
	}
	content, err := gitstore.FileContentAtCommit(context.Background(), repoDir, rev1, serverconfig.SettingsFile)
	if err != nil || string(content) != text {
		t.Fatalf("saved server.yaml mismatch err=%v saved=%q text=%q", err, content, text)
	}
	commit, err := gitstore.GetCommit(context.Background(), repoDir, rev1)
	if err != nil || commit.AuthorName != env.user.Username || commit.AuthorEmail != env.user.Email {
		t.Fatalf("commit author = %+v err=%v", commit, err)
	}
	var auditActor int64
	var auditMetadata string
	if err := env.db.QueryRowContext(context.Background(),
		`SELECT actor_id, metadata_json FROM audit_events WHERE action = 'server.settings_updated' ORDER BY id DESC LIMIT 1`,
	).Scan(&auditActor, &auditMetadata); err != nil {
		t.Fatalf("load server.settings_updated audit: %v", err)
	}
	if auditActor != env.user.ID {
		t.Fatalf("audit actor = %d, want %d", auditActor, env.user.ID)
	}
	for _, want := range []string{"defaults.project.approvals", "defaults.project.storage_limit_gb", "defaults.user.session_hours", "defaults.user.change_temporary_password", "defaults.repository.main_branch", "defaults.repository.max_file_mb", `"old":1`, `"new":2`} {
		if !strings.Contains(auditMetadata, want) {
			t.Fatalf("audit metadata missing %q: %s", want, auditMetadata)
		}
	}
	if strings.Contains(auditMetadata, "\"password\"") || strings.Contains(auditMetadata, "logo_base64") {
		t.Fatalf("audit metadata leaked secret material: %s", auditMetadata)
	}

	sameRec := putAdminSettingsRecorder(t, env, env.token, &rev1, updatedMap)
	same := decodeAdminResponse(t, sameRec)
	if same.Revision == nil || *same.Revision != rev1 {
		t.Fatalf("same value revision = %v, want %s", same.Revision, rev1)
	}
	if head, _, _ := gitstore.Head(context.Background(), repoDir, "main"); head != rev1 {
		t.Fatalf("same value save created commit: %s != %s", head, rev1)
	}
	var auditCount int
	if err := env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit_events WHERE action = 'server.settings_updated'`).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("same value audit count = %d err=%v", auditCount, err)
	}

	nextMap := cloneSettingsMap(t, updatedMap)
	nextMap["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 3
	next := decodeAdminResponse(t, putAdminSettingsRecorder(t, env, env.token, &rev1, nextMap))
	if next.Revision == nil || *next.Revision == rev1 {
		t.Fatalf("second save did not advance revision: %+v", next)
	}
	rev2 := *next.Revision
	staleMap := cloneSettingsMap(t, updatedMap)
	staleMap["defaults"].(map[string]any)["user"].(map[string]any)["session_hours"] = 720
	staleRec := putAdminSettingsRecorder(t, env, env.token, &rev1, staleMap)
	if staleRec.code != http.StatusConflict || !strings.Contains(staleRec.body, `"settings_changed"`) {
		t.Fatalf("stale save status=%d body=%s", staleRec.code, staleRec.body)
	}
	afterStale, _ := getAdminSettingsHTTP(t, env, env.token)
	if afterStale.Revision == nil || *afterStale.Revision != rev2 || afterStale.Settings.Defaults.Project.Approvals != 3 ||
		afterStale.Settings.Defaults.User.SessionHours != 168 || afterStale.Text != next.Text {
		t.Fatalf("stale save changed state: %+v", afterStale)
	}
}

func TestAdminSettingsHTTPWrongValuesLeaveStateUnchanged(t *testing.T) {
	env := newTestEnv(t)
	_, initialMap := getAdminSettingsHTTP(t, env, env.token)
	baseMap := cloneSettingsMap(t, initialMap)
	baseMap["company"] = map[string]any{"name": "Acme Machinery", "time_zone": "UTC"}
	baseMap["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 2
	baseRec := putAdminSettingsRecorder(t, env, env.token, nil, baseMap)
	base := decodeAdminResponse(t, baseRec)
	baseRev := *base.Revision
	before, _ := getAdminSettingsHTTP(t, env, env.token)
	headBefore, _, _ := gitstore.Head(context.Background(), serverconfig.RepoPath(env.dataDir), "main")

	cases := []struct {
		name   string
		mutate func(map[string]any)
		field  string
	}{
		{"approvals too high", func(s map[string]any) { s["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 4 }, "defaults.project.approvals"},
		{"approvals fractional", func(s map[string]any) { s["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 1.5 }, "defaults.project.approvals"},
		{"approvals string", func(s map[string]any) { s["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = "1" }, "defaults.project.approvals"},
		{"storage limit fractional", func(s map[string]any) {
			s["defaults"].(map[string]any)["project"].(map[string]any)["storage_limit_gb"] = 1.5
		}, "defaults.project.storage_limit_gb"},
		{"storage limit zero", func(s map[string]any) {
			s["defaults"].(map[string]any)["project"].(map[string]any)["storage_limit_gb"] = 0
		}, "defaults.project.storage_limit_gb"},
		{"max repositories fractional", func(s map[string]any) {
			s["defaults"].(map[string]any)["project"].(map[string]any)["max_repositories"] = 2.5
		}, "defaults.project.max_repositories"},
		{"max repositories zero", func(s map[string]any) {
			s["defaults"].(map[string]any)["project"].(map[string]any)["max_repositories"] = 0
		}, "defaults.project.max_repositories"},
		{"visibility public", func(s map[string]any) {
			s["defaults"].(map[string]any)["project"].(map[string]any)["visibility"] = "public"
		}, "defaults.project.visibility"},
		{"visibility empty", func(s map[string]any) { s["defaults"].(map[string]any)["project"].(map[string]any)["visibility"] = "" }, "defaults.project.visibility"},
		{"ask again non-bool", func(s map[string]any) {
			s["defaults"].(map[string]any)["project"].(map[string]any)["ask_again"] = "yes"
		}, "defaults.project.ask_again"},
		{"ask again null", func(s map[string]any) { s["defaults"].(map[string]any)["project"].(map[string]any)["ask_again"] = nil }, "defaults.project.ask_again"},
		{"role admin", func(s map[string]any) { s["defaults"].(map[string]any)["user"].(map[string]any)["role"] = "admin" }, "defaults.user.role"},
		{"role empty", func(s map[string]any) { s["defaults"].(map[string]any)["user"].(map[string]any)["role"] = "" }, "defaults.user.role"},
		{"max projects fractional", func(s map[string]any) { s["defaults"].(map[string]any)["user"].(map[string]any)["max_projects"] = 1.5 }, "defaults.user.max_projects"},
		{"max projects zero", func(s map[string]any) { s["defaults"].(map[string]any)["user"].(map[string]any)["max_projects"] = 0 }, "defaults.user.max_projects"},
		{"min password low", func(s map[string]any) {
			s["defaults"].(map[string]any)["user"].(map[string]any)["min_password_length"] = 7
		}, "defaults.user.min_password_length"},
		{"min password high", func(s map[string]any) {
			s["defaults"].(map[string]any)["user"].(map[string]any)["min_password_length"] = 65
		}, "defaults.user.min_password_length"},
		{"min password fractional", func(s map[string]any) {
			s["defaults"].(map[string]any)["user"].(map[string]any)["min_password_length"] = 12.5
		}, "defaults.user.min_password_length"},
		{"session hours unsupported", func(s map[string]any) { s["defaults"].(map[string]any)["user"].(map[string]any)["session_hours"] = 24 }, "defaults.user.session_hours"},
		{"session hours fractional", func(s map[string]any) {
			s["defaults"].(map[string]any)["user"].(map[string]any)["session_hours"] = 12.5
		}, "defaults.user.session_hours"},
		{"change temporary password non-bool", func(s map[string]any) {
			s["defaults"].(map[string]any)["user"].(map[string]any)["change_temporary_password"] = "yes"
		}, "defaults.user.change_temporary_password"},
		{"repository visibility internal", func(s map[string]any) {
			s["defaults"].(map[string]any)["repository"].(map[string]any)["visibility"] = "internal"
		}, "defaults.repository.visibility"},
		{"repository visibility empty", func(s map[string]any) {
			s["defaults"].(map[string]any)["repository"].(map[string]any)["visibility"] = ""
		}, "defaults.repository.visibility"},
		{"repository main branch invalid", func(s map[string]any) {
			s["defaults"].(map[string]any)["repository"].(map[string]any)["main_branch"] = "bad branch"
		}, "defaults.repository.main_branch"},
		{"repository max file fractional", func(s map[string]any) {
			s["defaults"].(map[string]any)["repository"].(map[string]any)["max_file_mb"] = 1.5
		}, "defaults.repository.max_file_mb"},
		{"repository max file zero", func(s map[string]any) {
			s["defaults"].(map[string]any)["repository"].(map[string]any)["max_file_mb"] = 0
		}, "defaults.repository.max_file_mb"},
		{"repository delete merged non-bool", func(s map[string]any) {
			s["defaults"].(map[string]any)["repository"].(map[string]any)["delete_merged_branch"] = "yes"
		}, "defaults.repository.delete_merged_branch"},
		{"company empty name", func(s map[string]any) { s["company"].(map[string]any)["name"] = "   " }, "company.name"},
		{"company bad zone", func(s map[string]any) { s["company"].(map[string]any)["time_zone"] = "Local" }, "company.time_zone"},
		{"version wrong", func(s map[string]any) { s["version"] = 2 }, "version"},
		{"unknown project key", func(s map[string]any) { s["defaults"].(map[string]any)["project"].(map[string]any)["extra"] = true }, "defaults.project.extra"},
		{"logo inside settings", func(s map[string]any) { s["company"].(map[string]any)["logo"] = "logo.png" }, "company.logo"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			settings := cloneSettingsMap(t, baseMap)
			tc.mutate(settings)
			rec := putAdminSettingsRecorder(t, env, env.token, &baseRev, settings)
			if rec.code != http.StatusBadRequest || !strings.Contains(rec.body, `"invalid_settings"`) {
				t.Fatalf("status=%d body=%s", rec.code, rec.body)
			}
			field, reason := decodeSettingsError(t, rec)
			if field != tc.field || reason == "" {
				t.Fatalf("details field=%q reason=%q, want field %q and non-empty reason", field, reason, tc.field)
			}
		})
	}
	after, _ := getAdminSettingsHTTP(t, env, env.token)
	if after.Revision == nil || *after.Revision != baseRev || after.Text != before.Text {
		t.Fatalf("failed saves changed state: before=%+v after=%+v", before, after)
	}
	if head, _, _ := gitstore.Head(context.Background(), serverconfig.RepoPath(env.dataDir), "main"); head != headBefore {
		t.Fatalf("failed saves changed head: %s != %s", head, headBefore)
	}
}

func TestAdminSettingsHTTPConcurrentSavesOneWins(t *testing.T) {
	env := newTestEnv(t)
	_, initialMap := getAdminSettingsHTTP(t, env, env.token)
	baseMap := cloneSettingsMap(t, initialMap)
	baseMap["company"] = map[string]any{"name": "Acme Machinery", "time_zone": "UTC"}
	baseMap["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 2
	base := decodeAdminResponse(t, putAdminSettingsRecorder(t, env, env.token, nil, baseMap))
	baseRev := *base.Revision
	createUserViaHTTP(t, env, "admin2", "admin")
	admin2Session := loginViaHTTP(t, env, "admin2")

	mapA := cloneSettingsMap(t, baseMap)
	mapA["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 3
	mapB := cloneSettingsMap(t, baseMap)
	mapB["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 4
	mapB["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 3
	// Use distinct but valid values so whichever wins is observable.
	mapA["defaults"].(map[string]any)["user"].(map[string]any)["session_hours"] = 168
	mapB["defaults"].(map[string]any)["user"].(map[string]any)["session_hours"] = 720

	var wg sync.WaitGroup
	results := make([]*httpRecorderResult, 2)
	tokens := []string{env.token, admin2Session.Token}
	maps := []map[string]any{mapA, mapB}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			rec := env.request(t, http.MethodPut, "/api/v1/admin/settings", tokens[index], map[string]any{
				"revision": baseRev, "settings": maps[index],
			})
			results[index] = &httpRecorderResult{code: rec.Code, body: rec.Body.String()}
		}(i)
	}
	wg.Wait()
	successes, conflicts := 0, 0
	for _, result := range results {
		switch result.code {
		case http.StatusOK:
			successes++
		case http.StatusConflict:
			conflicts++
			if !strings.Contains(result.body, `"settings_changed"`) {
				t.Fatalf("conflict body = %s", result.body)
			}
		default:
			t.Fatalf("unexpected concurrent status=%d body=%s", result.code, result.body)
		}
	}
	if successes != 1 || conflicts != 1 {
		t.Fatalf("concurrent results = %d success %d conflict", successes, conflicts)
	}
	final, _ := getAdminSettingsHTTP(t, env, env.token)
	if final.Revision == nil || *final.Revision == baseRev {
		t.Fatalf("final revision not updated: %+v", final.Revision)
	}
	if final.Settings.Defaults.User.SessionHours != 168 && final.Settings.Defaults.User.SessionHours != 720 {
		t.Fatalf("winning session_hours = %d", final.Settings.Defaults.User.SessionHours)
	}
}

func TestAdminSettingsHTTPLogoFlowAndErrors(t *testing.T) {
	env := newTestEnv(t)
	_, initialMap := getAdminSettingsHTTP(t, env, env.token)
	pngBytes := setupTestPNG(t)
	settings := cloneSettingsMap(t, initialMap)
	settings["company"] = map[string]any{"name": "Acme Machinery", "time_zone": "UTC"}
	base := decodeAdminResponse(t, putAdminSettingsRecorder(t, env, env.token, nil, settings))
	rev1 := *base.Revision
	pngBase64 := base64.StdEncoding.EncodeToString(pngBytes)
	hugeBase64 := base64.StdEncoding.EncodeToString(setupHugePNGHeader(t))
	oversizedBase64 := base64.StdEncoding.EncodeToString(make([]byte, serverconfig.MaxLogoBytes+1))

	badLogos := []struct {
		name  string
		value string
	}{
		{"empty", ""},
		{"invalid base64", "%%%not-base64"},
		{"not image", base64.StdEncoding.EncodeToString([]byte("not an image"))},
		{"huge dimensions", hugeBase64},
		{"oversized", oversizedBase64},
	}
	for _, tc := range badLogos {
		t.Run(tc.name, func(t *testing.T) {
			rec := env.request(t, http.MethodPut, "/api/v1/admin/settings/logo", env.token, map[string]any{
				"revision": rev1, "logo_base64": tc.value,
			})
			if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
			var envelope errorEnvelope
			if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Error.Details["field"] != "company.logo_base64" ||
				!strings.Contains(envelope.Error.Message, "1 MiB") || !strings.Contains(envelope.Error.Message, "4096 x 4096 pixels") {
				t.Fatalf("logo error = %+v err=%v", envelope.Error, err)
			}
		})
	}
	afterBad, _ := getAdminSettingsHTTP(t, env, env.token)
	if afterBad.HasLogo || afterBad.Revision == nil || *afterBad.Revision != rev1 {
		t.Fatalf("bad logo changed state: %+v", afterBad)
	}
	stale := "deadbeef"
	rec := env.request(t, http.MethodPut, "/api/v1/admin/settings/logo", env.token, map[string]any{
		"revision": stale, "logo_base64": pngBase64,
	})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "settings_changed" {
		t.Fatalf("stale logo upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	createdRec := env.request(t, http.MethodPut, "/api/v1/admin/settings/logo", env.token, map[string]any{
		"revision": rev1, "logo_base64": pngBase64,
	})
	if createdRec.Code != http.StatusOK {
		t.Fatalf("logo upload status=%d body=%s", createdRec.Code, createdRec.Body.String())
	}
	var created adminSettingsResponse
	if err := json.Unmarshal(createdRec.Body.Bytes(), &created); err != nil || !created.HasLogo || created.Revision == nil || *created.Revision == rev1 {
		t.Fatalf("logo upload response = %+v err=%v", created, err)
	}
	if !strings.Contains(created.Text, "logo: logo.png") || created.Settings.Defaults.Project.Approvals != base.Settings.Defaults.Project.Approvals {
		t.Fatalf("logo upload text/settings = %+v", created)
	}
	rev2 := *created.Revision
	sameRec := env.request(t, http.MethodPut, "/api/v1/admin/settings/logo", env.token, map[string]any{
		"revision": rev2, "logo_base64": pngBase64,
	})
	var same adminSettingsResponse
	_ = json.Unmarshal(sameRec.Body.Bytes(), &same)
	if sameRec.Code != http.StatusOK || same.Revision == nil || *same.Revision != rev2 {
		t.Fatalf("same logo upload = %+v body=%s", same, sameRec.Body.String())
	}
	// Settings update preserves the logo.
	changedSettings := cloneSettingsMap(t, settings)
	changedSettings["company"].(map[string]any)["name"] = "Acme Renamed"
	settingsRec := putAdminSettingsRecorder(t, env, env.token, &rev2, changedSettings)
	changed := decodeAdminResponse(t, settingsRec)
	if !changed.HasLogo || changed.Revision == nil || *changed.Revision == rev2 || !strings.Contains(changed.Text, "logo: logo.png") {
		t.Fatalf("settings update with logo = %+v", changed)
	}
	rev3 := *changed.Revision
	// Changing logo format deletes the old file and updates company.logo.
	jpegBase64 := base64.StdEncoding.EncodeToString(setupTestJPEG(t))
	jpegRec := env.request(t, http.MethodPut, "/api/v1/admin/settings/logo", env.token, map[string]any{
		"revision": rev3, "logo_base64": jpegBase64,
	})
	var jpegResp adminSettingsResponse
	_ = json.Unmarshal(jpegRec.Body.Bytes(), &jpegResp)
	if jpegRec.Code != http.StatusOK || !jpegResp.HasLogo || !strings.Contains(jpegResp.Text, "logo: logo.jpg") || jpegResp.Revision == nil || *jpegResp.Revision == rev3 {
		t.Fatalf("jpeg logo update = %+v body=%s", jpegResp, jpegRec.Body.String())
	}
	rev4 := *jpegResp.Revision
	// DELETE revision is in the query.
	if rec := env.request(t, http.MethodDelete, "/api/v1/admin/settings/logo?revision=deadbeef", env.token, nil); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "settings_changed" {
		t.Fatalf("stale logo delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodDelete, "/api/v1/admin/settings/logo?revision="+rev4+"&extra=1", env.token, nil); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
		t.Fatalf("unknown logo delete query status=%d body=%s", rec.Code, rec.Body.String())
	}
	deleteRec := env.request(t, http.MethodDelete, "/api/v1/admin/settings/logo?revision="+rev4, env.token, nil)
	var deleted adminSettingsResponse
	_ = json.Unmarshal(deleteRec.Body.Bytes(), &deleted)
	if deleteRec.Code != http.StatusOK || deleted.HasLogo || strings.Contains(deleted.Text, "logo:") || deleted.Revision == nil || *deleted.Revision == rev4 {
		t.Fatalf("logo delete = %+v body=%s", deleted, deleteRec.Body.String())
	}
	rev5 := *deleted.Revision
	deleteAgain := env.request(t, http.MethodDelete, "/api/v1/admin/settings/logo?revision="+rev5, env.token, nil)
	var deletedAgain adminSettingsResponse
	_ = json.Unmarshal(deleteAgain.Body.Bytes(), &deletedAgain)
	if deleteAgain.Code != http.StatusOK || deletedAgain.Revision == nil || *deletedAgain.Revision != rev5 {
		t.Fatalf("same logo delete = %+v body=%s", deletedAgain, deleteAgain.Body.String())
	}
	var logoAuditCount int
	if err := env.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit_events WHERE action IN ('server.logo_updated','server.logo_deleted')`).Scan(&logoAuditCount); err != nil || logoAuditCount != 3 {
		t.Fatalf("logo audit count = %d err=%v, want 3", logoAuditCount, err)
	}
	if rec := env.request(t, http.MethodPut, "/api/v1/admin/settings/logo", env.token, strings.Repeat("x", (2<<20)+1)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized logo body status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestAdminSettingsHTTPMissingKeysAreInvalid(t *testing.T) {
	env := newTestEnv(t)
	_, initialMap := getAdminSettingsHTTP(t, env, env.token)
	baseMap := cloneSettingsMap(t, initialMap)
	baseMap["company"] = map[string]any{"name": "Acme Machinery", "time_zone": "UTC"}
	baseMap["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 2
	base := decodeAdminResponse(t, putAdminSettingsRecorder(t, env, env.token, nil, baseMap))
	baseRev := *base.Revision
	before, _ := getAdminSettingsHTTP(t, env, env.token)
	headBefore, _, _ := gitstore.Head(context.Background(), serverconfig.RepoPath(env.dataDir), "main")

	remove := func(root map[string]any, path ...string) {
		current := root
		for _, segment := range path[:len(path)-1] {
			current = current[segment].(map[string]any)
		}
		delete(current, path[len(path)-1])
	}
	keys := []struct {
		field string
		path  []string
	}{
		{"version", []string{"version"}},
		{"company", []string{"company"}},
		{"company.name", []string{"company", "name"}},
		{"company.time_zone", []string{"company", "time_zone"}},
		{"defaults", []string{"defaults"}},
		{"defaults.project", []string{"defaults", "project"}},
		{"defaults.project.approvals", []string{"defaults", "project", "approvals"}},
		{"defaults.project.storage_limit_gb", []string{"defaults", "project", "storage_limit_gb"}},
		{"defaults.project.max_repositories", []string{"defaults", "project", "max_repositories"}},
		{"defaults.project.visibility", []string{"defaults", "project", "visibility"}},
		{"defaults.project.ask_again", []string{"defaults", "project", "ask_again"}},
		{"defaults.user", []string{"defaults", "user"}},
		{"defaults.user.role", []string{"defaults", "user", "role"}},
		{"defaults.user.max_projects", []string{"defaults", "user", "max_projects"}},
		{"defaults.user.min_password_length", []string{"defaults", "user", "min_password_length"}},
		{"defaults.user.session_hours", []string{"defaults", "user", "session_hours"}},
		{"defaults.user.change_temporary_password", []string{"defaults", "user", "change_temporary_password"}},
		{"defaults.repository", []string{"defaults", "repository"}},
		{"defaults.repository.visibility", []string{"defaults", "repository", "visibility"}},
		{"defaults.repository.main_branch", []string{"defaults", "repository", "main_branch"}},
		{"defaults.repository.max_file_mb", []string{"defaults", "repository", "max_file_mb"}},
		{"defaults.repository.delete_merged_branch", []string{"defaults", "repository", "delete_merged_branch"}},
	}
	for _, tc := range keys {
		t.Run(tc.field, func(t *testing.T) {
			settings := cloneSettingsMap(t, baseMap)
			remove(settings, tc.path...)
			rec := putAdminSettingsRecorder(t, env, env.token, &baseRev, settings)
			if rec.code != http.StatusBadRequest || !strings.Contains(rec.body, `"invalid_settings"`) {
				t.Fatalf("status=%d body=%s", rec.code, rec.body)
			}
			field, reason := decodeSettingsError(t, rec)
			if field != tc.field || reason != "is required" {
				t.Fatalf("details field=%q reason=%q, want %q / is required", field, reason, tc.field)
			}
		})
	}
	after, _ := getAdminSettingsHTTP(t, env, env.token)
	if after.Revision == nil || *after.Revision != baseRev || after.Text != before.Text {
		t.Fatalf("missing-key saves changed state: before=%+v after=%+v", before, after)
	}
	if head, _, _ := gitstore.Head(context.Background(), serverconfig.RepoPath(env.dataDir), "main"); head != headBefore {
		t.Fatalf("missing-key saves changed head: %s != %s", head, headBefore)
	}
	// company may be null, but the key must be present.
	nullCompany := cloneSettingsMap(t, baseMap)
	nullCompany["company"] = nil
	accepted := decodeAdminResponse(t, putAdminSettingsRecorder(t, env, env.token, &baseRev, nullCompany))
	if accepted.Settings.Company != nil || accepted.Revision == nil || *accepted.Revision == baseRev {
		t.Fatalf("company null save = %+v", accepted)
	}
}

func TestAdminSettingsHTTPSaveDuringHeldBackupLockIsBusy(t *testing.T) {
	env := newTestEnv(t)
	_, initialMap := getAdminSettingsHTTP(t, env, env.token)
	settings := cloneSettingsMap(t, initialMap)
	settings["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 2
	base := decodeAdminResponse(t, putAdminSettingsRecorder(t, env, env.token, nil, settings))
	baseRev := *base.Revision
	changed := cloneSettingsMap(t, settings)
	changed["defaults"].(map[string]any)["project"].(map[string]any)["approvals"] = 3
	release, err := serverconfig.AcquireLock(context.Background(), env.dataDir)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	released := false
	defer func() {
		if !released {
			release()
		}
	}()
	const workers = 4
	results := make([]*httpRecorderResult, workers)
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			rec := env.request(t, http.MethodPut, "/api/v1/admin/settings", env.token, map[string]any{
				"revision": baseRev, "settings": changed,
			})
			results[index] = &httpRecorderResult{code: rec.Code, body: rec.Body.String()}
		}(i)
	}
	wg.Wait()
	elapsed := time.Since(start)
	for i, rec := range results {
		if rec.code != http.StatusConflict || !strings.Contains(rec.body, `"settings_busy"`) {
			t.Fatalf("busy worker %d status=%d body=%s", i, rec.code, rec.body)
		}
	}
	if elapsed < 4*time.Second || elapsed > 7*time.Second {
		t.Fatalf("concurrent busy wait elapsed = %v, want about 5s total", elapsed)
	}
	after, _ := getAdminSettingsHTTP(t, env, env.token)
	if after.Revision == nil || *after.Revision != baseRev || after.Settings.Defaults.Project.Approvals != 2 || after.Text != base.Text {
		t.Fatalf("busy save changed state: %+v", after)
	}
	release()
	released = true
	final := decodeAdminResponse(t, putAdminSettingsRecorder(t, env, env.token, &baseRev, changed))
	if final.Settings.Defaults.Project.Approvals != 3 {
		t.Fatalf("save after lock release = %+v", final)
	}
}

func TestAdminSettingsHTTPWrongRequestShapesAndPasswordEffect(t *testing.T) {
	env := newTestEnv(t)
	// Wrong top-level shapes are 400 invalid_request.
	for _, body := range []any{
		`{"revision":null,"settings":{},"extra":1}`,
		`{"revision":null`,
		`{"revision":1,"settings":{}}`,
		`{"revision":null}`,
	} {
		rec := env.request(t, http.MethodPut, "/api/v1/admin/settings", env.token, body)
		if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_request" {
			t.Fatalf("body=%v status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	// Raising min_password_length applies immediately to new passwords and
	// reports the real minLength while existing passwords still log in.
	_, initialMap := getAdminSettingsHTTP(t, env, env.token)
	createUserViaHTTP(t, env, "oldpass", "member")
	settings := cloneSettingsMap(t, initialMap)
	settings["defaults"].(map[string]any)["user"].(map[string]any)["min_password_length"] = 12
	updated := decodeAdminResponse(t, putAdminSettingsRecorder(t, env, env.token, nil, settings))
	if updated.Settings.Defaults.User.MinPasswordLength != 12 {
		t.Fatalf("min password length response = %d", updated.Settings.Defaults.User.MinPasswordLength)
	}
	rec := env.request(t, http.MethodPost, "/api/v1/users", env.token, map[string]any{
		"username": "shortpass", "email": "shortpass@example.test", "password": "123456789",
	})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_password" {
		t.Fatalf("short password status=%d body=%s", rec.Code, rec.Body.String())
	}
	var envelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Error.Details["minLength"] != float64(12) {
		t.Fatalf("invalid_password details = %+v err=%v", envelope.Error.Details, err)
	}
	if rec := env.request(t, http.MethodPost, "/api/v1/auth/login", "", map[string]any{
		"username": "oldpass", "password": "password-123",
	}); rec.Code != http.StatusOK {
		t.Fatalf("existing password login after min increase status=%d body=%s", rec.Code, rec.Body.String())
	}
	// session_hours applies to new sign-ins while running sessions keep expiry.
	sessionSettings := cloneSettingsMap(t, settings)
	sessionSettings["defaults"].(map[string]any)["user"].(map[string]any)["session_hours"] = 720
	_ = decodeAdminResponse(t, putAdminSettingsRecorder(t, env, env.token, updated.Revision, sessionSettings))
	login := loginViaHTTP(t, env, "oldpass")
	expires, err := time.Parse(time.RFC3339Nano, login.ExpiresAt)
	if err != nil || expires.Sub(time.Now().UTC()) < 719*time.Hour {
		t.Fatalf("new session expiry = %q err=%v", login.ExpiresAt, err)
	}
}

func setupTestJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 30, G: 20, B: 10, A: 255})
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buffer.Bytes()
}
