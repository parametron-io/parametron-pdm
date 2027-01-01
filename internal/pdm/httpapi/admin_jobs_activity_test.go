package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
)

func adminJobsListHTTP(t *testing.T, env testEnv, path string) model.AdminJobList {
	t.Helper()
	rec := env.request(t, http.MethodGet, path, env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin jobs %s status=%d body=%s", path, rec.Code, rec.Body.String())
	}
	var list model.AdminJobList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode admin jobs: %v body=%s", err, rec.Body.String())
	}
	return list
}

func adminActivityListHTTP(t *testing.T, env testEnv, token, path string) model.AdminActivityList {
	t.Helper()
	rec := env.request(t, http.MethodGet, path, token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin activity %s status=%d body=%s", path, rec.Code, rec.Body.String())
	}
	var list model.AdminActivityList
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatalf("decode admin activity: %v body=%s", err, rec.Body.String())
	}
	return list
}

func insertJobForTest(t *testing.T, env testEnv, repoID int64, commitSHA, status string, runnerID *int64, failureJSON *string, createdAt string, startedAt, finishedAt *string) int64 {
	t.Helper()
	var failureArg any
	if failureJSON != nil {
		failureArg = *failureJSON
	}
	var runnerArg any
	if runnerID != nil {
		runnerArg = *runnerID
	}
	var startedArg, finishedArg any
	if startedAt != nil {
		startedArg = *startedAt
	}
	if finishedAt != nil {
		finishedArg = *finishedAt
	}
	res, err := env.db.ExecContext(context.Background(), `INSERT INTO jobs
		(repo_id, commit_sha, trigger_event, workflow_name, executor, required_engine_version,
		 required_adapters_json, job_definition_json, required_capabilities_json, status, runner_id,
		 failure_json, created_at, started_at, finished_at, attempt_count)
		VALUES (?, ?, 'checkin', 'ci', 'engine', '', '[]', '{}', '[]', ?, ?, ?, ?, ?, ?, 0)`,
		repoID, commitSHA, status, runnerArg, failureArg, createdAt, startedArg, finishedArg)
	if err != nil {
		t.Fatalf("insert job: %v", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		t.Fatalf("job id: %v", err)
	}
	return id
}

func TestAdminJobsHTTPListFieldsFiltersPaginationAndPermissions(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	alice := adminCreateUserHTTP(t, env, map[string]any{
		"username": "alice", "email": "alice@example.test", "password": "AlicePass1!",
		"role": "manager", "must_change_password": false,
	})
	_ = adminCreateUserID(t, alice)
	bob := adminCreateUserHTTP(t, env, map[string]any{
		"username": "bob", "email": "bob@example.test", "password": "BobPass12!",
		"role": "member", "must_change_password": false,
	})
	_ = adminCreateUserID(t, bob)
	aliceSession := loginWithPassword(t, env, "alice", "AlicePass1!")
	bobSession := loginWithPassword(t, env, "bob", "BobPass12!")
	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "gearbox", "name": "Gearbox"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	project := decodeProject(t, rec)
	rec = env.request(t, http.MethodPost, "/api/v1/projects/gearbox/repos", env.token, map[string]any{"slug": "housing"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	repo := decodeRepository(t, rec)
	nowText := time.Now().UTC().Format(time.RFC3339Nano)
	runnerRes, err := env.db.ExecContext(ctx, `INSERT INTO runners
		(name, token_hash, os, engine_version, adapters_json, capabilities_json, license_slots_json, status, state, created_at)
		VALUES ('runner-a', 'hash', 'linux', '1.0', '[]', '[]', '{"limit":1}', 'online', 'online', ?)`, nowText)
	if err != nil {
		t.Fatalf("insert runner: %v", err)
	}
	runnerID, _ := runnerRes.LastInsertId()

	failedJSON := `{"code":"build_failed","message":"compile error","log_tail":"SECRET LOG TAIL"}`
	canceledJSON := `{"code":"canceled","message":"job canceled"}`
	started := "2027-01-01T10:02:00Z"
	finished := "2027-01-01T10:05:00Z"
	jobQueued := insertJobForTest(t, env, repo.ID, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "queued", nil, nil, "2027-01-01T10:00:00Z", nil, nil)
	jobRunning := insertJobForTest(t, env, repo.ID, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "running", &runnerID, nil, "2027-01-01T10:01:00Z", &started, nil)
	jobPassed := insertJobForTest(t, env, repo.ID, "cccccccccccccccccccccccccccccccccccccccc", "passed", &runnerID, nil, "2027-01-01T10:02:00Z", &started, &finished)
	jobFailed := insertJobForTest(t, env, repo.ID, "dddddddddddddddddddddddddddddddddddddddd", "failed", &runnerID, &failedJSON, "2027-01-01T10:03:00Z", &started, &finished)
	jobCanceled := insertJobForTest(t, env, repo.ID, "eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "canceled", nil, &canceledJSON, "2027-01-01T10:04:00Z", nil, &finished)
	jobQueued2 := insertJobForTest(t, env, repo.ID, "ffffffffffffffffffffffffffffffffffffffff", "queued", nil, nil, "2027-01-01T10:05:00Z", nil, nil)

	// Admin-only permissions.
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/jobs", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth jobs status=%d", rec.Code)
	}
	for _, token := range []string{aliceSession.Token, bobSession.Token} {
		if rec := env.request(t, http.MethodGet, "/api/v1/admin/jobs", token, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("non-admin jobs status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	for _, path := range []string{
		"/api/v1/admin/jobs?limit=0", "/api/v1/admin/jobs?limit=201", "/api/v1/admin/jobs?before=0",
		"/api/v1/admin/jobs?before=abc", "/api/v1/admin/jobs?status=bad", "/api/v1/admin/jobs?offset=1",
	} {
		if rec := env.request(t, http.MethodGet, path, env.token, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}

	list := adminJobsListHTTP(t, env, "/api/v1/admin/jobs")
	if len(list.Jobs) != 6 || list.NextBefore != nil {
		t.Fatalf("jobs len=%d next=%v", len(list.Jobs), list.NextBefore)
	}
	if list.Jobs[0].ID != jobQueued2 || list.Jobs[1].ID != jobCanceled || list.Jobs[2].ID != jobFailed ||
		list.Jobs[3].ID != jobPassed || list.Jobs[4].ID != jobRunning || list.Jobs[5].ID != jobQueued {
		t.Fatalf("jobs order = %+v", list.Jobs)
	}
	counts := list.Counts
	if counts.Queued != 2 || counts.Running != 1 || counts.Passed != 1 || counts.Failed != 1 || counts.Canceled != 1 {
		t.Fatalf("status counts = %+v", counts)
	}
	for _, job := range list.Jobs {
		if job.Project.ID != project.ID || job.Project.Slug != "gearbox" || job.Project.Name != "Gearbox" || job.Project.Deleted ||
			job.Repository.ID != repo.ID || job.Repository.Slug != "housing" || job.Repository.Name != "housing" || job.Repository.Deleted ||
			job.WorkflowName != "ci" || job.CommitSHA == "" || job.CreatedAt == "" {
			t.Fatalf("job refs/metadata = %+v", job)
		}
	}
	queued := list.Jobs[0]
	if queued.Runner != nil || queued.Failure != nil || !queued.CanCancel || queued.CanRetry {
		t.Fatalf("queued job = %+v", queued)
	}
	running := list.Jobs[4]
	if running.Runner == nil || running.Runner.ID != runnerID || running.Runner.Name != "runner-a" ||
		running.StartedAt == nil || running.FinishedAt != nil || !running.CanCancel || running.CanRetry {
		t.Fatalf("running job = %+v", running)
	}
	failed := list.Jobs[2]
	if failed.Failure == nil || failed.Failure.Code != "build_failed" || failed.Failure.Message != "compile error" ||
		failed.CanCancel || !failed.CanRetry {
		t.Fatalf("failed job = %+v", failed)
	}
	if strings.Contains(list.Jobs[2].Failure.Message, "SECRET") {
		t.Fatalf("log tail leaked into failure: %+v", failed.Failure)
	}
	canceled := list.Jobs[1]
	if canceled.Failure == nil || canceled.Failure.Code != "canceled" || canceled.CanCancel || !canceled.CanRetry {
		t.Fatalf("canceled job = %+v", canceled)
	}
	passed := list.Jobs[3]
	if passed.Failure != nil || passed.CanCancel || passed.CanRetry || passed.FinishedAt == nil {
		t.Fatalf("passed job = %+v", passed)
	}

	// Cursor pagination newest first, next_before null at end.
	page1 := adminJobsListHTTP(t, env, "/api/v1/admin/jobs?limit=2")
	if len(page1.Jobs) != 2 || page1.Jobs[0].ID != jobQueued2 || page1.Jobs[1].ID != jobCanceled ||
		page1.NextBefore == nil || *page1.NextBefore != jobCanceled {
		t.Fatalf("jobs page1 = %+v", page1)
	}
	page2 := adminJobsListHTTP(t, env, "/api/v1/admin/jobs?limit=2&before="+strconv.FormatInt(*page1.NextBefore, 10))
	if len(page2.Jobs) != 2 || page2.Jobs[0].ID != jobFailed || page2.Jobs[1].ID != jobPassed ||
		page2.NextBefore == nil || *page2.NextBefore != jobPassed {
		t.Fatalf("jobs page2 = %+v", page2)
	}
	page3 := adminJobsListHTTP(t, env, "/api/v1/admin/jobs?limit=2&before="+strconv.FormatInt(*page2.NextBefore, 10))
	if len(page3.Jobs) != 2 || page3.Jobs[0].ID != jobRunning || page3.Jobs[1].ID != jobQueued || page3.NextBefore != nil {
		t.Fatalf("jobs page3 = %+v", page3)
	}
	filtered := adminJobsListHTTP(t, env, "/api/v1/admin/jobs?status=failed")
	if len(filtered.Jobs) != 1 || filtered.Jobs[0].ID != jobFailed || filtered.NextBefore != nil ||
		filtered.Counts.Queued != 2 || filtered.Counts.Failed != 1 {
		t.Fatalf("jobs status filter = %+v", filtered)
	}

	// Cancel and try again through existing job endpoints as admin; every true
	// can_cancel/can_retry is accepted by the existing request.
	for _, job := range list.Jobs {
		if job.CanCancel {
			if rec := env.request(t, http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(job.ID, 10)+"/cancel", env.token, map[string]any{"reason": "admin cancel"}); rec.Code != http.StatusOK {
				t.Fatalf("can_cancel job %d rejected: status=%d body=%s", job.ID, rec.Code, rec.Body.String())
			}
		}
		if job.CanRetry {
			if rec := env.request(t, http.MethodPost, "/api/v1/jobs/"+strconv.FormatInt(job.ID, 10)+"/retry", env.token, map[string]any{"reason": "admin retry"}); rec.Code != http.StatusOK {
				t.Fatalf("can_retry job %d rejected: status=%d body=%s", job.ID, rec.Code, rec.Body.String())
			}
		}
	}

	// Archived project/repository jobs expose false can_cancel/can_retry.
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "archproj", "name": "Archived Project"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create archived project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/archproj/repos", env.token, map[string]any{"slug": "archrepo"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create archived repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	archRepo := decodeRepository(t, rec)
	archQueued := insertJobForTest(t, env, archRepo.ID, strings.Repeat("2", 40), "queued", nil, nil, "2027-01-01T11:10:00Z", nil, nil)
	archFailed := insertJobForTest(t, env, archRepo.ID, strings.Repeat("3", 40), "failed", nil, &failedJSON, "2027-01-01T11:11:00Z", &started, &finished)
	if rec := env.request(t, http.MethodPost, "/api/v1/projects/archproj/archive", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("archive project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "repoarchproj", "name": "Repo Archive Project"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo archive project status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, "/api/v1/projects/repoarchproj/repos", env.token, map[string]any{"slug": "closerepo"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo archive repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	repoArchRepo := decodeRepository(t, rec)
	repoArchFailed := insertJobForTest(t, env, repoArchRepo.ID, strings.Repeat("4", 40), "failed", nil, &failedJSON, "2027-01-01T11:12:00Z", &started, &finished)
	if rec := env.request(t, http.MethodPost, "/api/v1/projects/repoarchproj/repos/closerepo/archive", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("archive repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	archList := adminJobsListHTTP(t, env, "/api/v1/admin/jobs?limit=50")
	archByID := map[int64]model.AdminJob{}
	for _, job := range archList.Jobs {
		archByID[job.ID] = job
	}
	for _, id := range []int64{archQueued, archFailed, repoArchFailed} {
		job := archByID[id]
		if job.CanCancel || job.CanRetry || job.Project.Deleted || job.Repository.Deleted {
			t.Fatalf("archived job %d flags = %+v", id, job)
		}
	}

	// Jobs of a deleted project/repository remain listed with their identity and
	// deleted=true, with can_cancel/can_retry false.
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "oldproj", "name": "Old Project"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create old project status=%d body=%s", rec.Code, rec.Body.String())
	}
	oldProject := decodeProject(t, rec)
	rec = env.request(t, http.MethodPost, "/api/v1/projects/oldproj/repos", env.token, map[string]any{"slug": "oldrepo"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create old repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	oldRepo := decodeRepository(t, rec)
	oldJob := insertJobForTest(t, env, oldRepo.ID, "1111111111111111111111111111111111111111", "passed", nil, nil, "2027-01-01T11:00:00Z", &started, &finished)
	oldFailed := insertJobForTest(t, env, oldRepo.ID, strings.Repeat("5", 40), "failed", nil, &failedJSON, "2027-01-01T11:01:00Z", &started, &finished)
	if rec := env.request(t, http.MethodDelete, "/api/v1/projects/oldproj?confirm=true&force=true", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete old project status=%d body=%s", rec.Code, rec.Body.String())
	}
	afterDelete := adminJobsListHTTP(t, env, "/api/v1/admin/jobs?limit=50")
	foundOld := false
	for _, job := range afterDelete.Jobs {
		if job.ID == oldJob || job.ID == oldFailed {
			foundOld = true
			if job.Project.ID != oldProject.ID || job.Project.Name != "Old Project" || !job.Project.Deleted ||
				job.Repository.ID != oldRepo.ID || job.Repository.Name != "oldrepo" || !job.Repository.Deleted ||
				job.CanCancel || job.CanRetry {
				t.Fatalf("deleted job refs/flags = %+v", job)
			}
		}
	}
	if !foundOld {
		t.Fatalf("jobs of deleted project missing from admin list")
	}
}

func insertAuditEventForTest(t *testing.T, env testEnv, action string, actorID *int64, scopeType string, scopeID *int64, metadata map[string]any, createdAt string) int64 {
	t.Helper()
	encoded := []byte("{}")
	if metadata != nil {
		var err error
		encoded, err = json.Marshal(metadata)
		if err != nil {
			t.Fatalf("marshal audit metadata: %v", err)
		}
	}
	var actorArg, scopeArg any
	if actorID != nil {
		actorArg = *actorID
	}
	if scopeID != nil {
		scopeArg = *scopeID
	}
	res, err := env.db.ExecContext(context.Background(),
		`INSERT INTO audit_events (action, actor_id, scope_type, scope_id, origin, metadata_json, created_at)
		 VALUES (?, ?, ?, ?, 'api', ?, ?)`,
		action, actorArg, scopeType, scopeArg, string(encoded), createdAt)
	if err != nil {
		t.Fatalf("insert audit event %s: %v", action, err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestAdminActivityHTTPGroupsDetailsSearchFiltersDeletedAndPermissions(t *testing.T) {
	env := newTestEnv(t)
	alice := adminCreateUserHTTP(t, env, map[string]any{
		"username": "alice", "email": "alice@example.test", "password": "AlicePass1!",
		"role": "manager", "must_change_password": false,
	})
	aliceID := adminCreateUserID(t, alice)
	bob := adminCreateUserHTTP(t, env, map[string]any{
		"username": "bob", "email": "bob@example.test", "password": "BobPass12!",
		"role": "member", "must_change_password": false,
	})
	bobID := adminCreateUserID(t, bob)
	aliceSession := loginWithPassword(t, env, "alice", "AlicePass1!")
	bobSession := loginWithPassword(t, env, "bob", "BobPass12!")

	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "gearbox", "name": "Gearbox"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	project := decodeProject(t, rec)
	rec = env.request(t, http.MethodPost, "/api/v1/projects/gearbox/repos", env.token, map[string]any{"slug": "housing"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	repo := decodeRepository(t, rec)
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "deletedproj", "name": "Deleted Project"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create deleted project status=%d body=%s", rec.Code, rec.Body.String())
	}
	deletedProject := decodeProject(t, rec)
	rec = env.request(t, http.MethodPost, "/api/v1/projects/deletedproj/repos", env.token, map[string]any{"slug": "oldrepo"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create deleted repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	deletedRepo := decodeRepository(t, rec)

	adminID := env.user.ID
	userCreated := insertAuditEventForTest(t, env, "auth.user_created", &adminID, "system", nil, map[string]any{
		"userId": aliceID, "username": "alice", "role": "manager", "isInstanceAdmin": false,
		"token": "prm_secret_token", "ipAddress": "10.1.2.3",
	}, "2027-01-01T09:00:00Z")
	projectUpdated := insertAuditEventForTest(t, env, "project.updated", &aliceID, "project", &project.ID, map[string]any{
		"projectId": project.ID, "changes": map[string]any{"name": map[string]any{"old": "Old", "new": "Gearbox"}},
		"secret": "hidden",
	}, "2027-01-01T09:01:00Z")
	repoCheckin := insertAuditEventForTest(t, env, "repo.checkin", &bobID, "repo", &repo.ID, map[string]any{
		"commitSha": "abc123", "branch": "main", "paths": []string{"a.txt"}, "content": "file body", "token": "raw-token",
	}, "2027-01-01T09:02:00Z")
	settingsUpdated := insertAuditEventForTest(t, env, "server.settings_updated", &adminID, "system", nil, map[string]any{
		"userId": adminID, "username": "admin", "changes": map[string]any{"storage_limit": map[string]any{"old": 20, "new": 30}},
		"smtp_password": "secret-password",
	}, "2027-01-01T09:03:00Z")
	logoUpdated := insertAuditEventForTest(t, env, "server.logo_updated", &adminID, "system", nil, map[string]any{
		"userId": adminID, "username": "admin", "changes": map[string]any{"logo": map[string]any{"old": false, "new": true}},
	}, "2027-01-01T09:04:00Z")
	logoDeleted := insertAuditEventForTest(t, env, "server.logo_deleted", &adminID, "system", nil, map[string]any{
		"userId": adminID, "username": "admin", "changes": map[string]any{"logo": map[string]any{"old": true, "new": false}},
	}, "2027-01-01T09:05:00Z")
	insertAuditEventForTest(t, env, "notification.dispatched", nil, "project", &project.ID, map[string]any{"recipientCount": 1}, "2027-01-01T09:06:00Z")
	runnerOnline := insertAuditEventForTest(t, env, "runner.online", nil, "system", nil, map[string]any{
		"runnerId": 1, "name": "runner-a", "previousState": "offline", "state": "online",
	}, "2027-01-01T09:07:00Z")
	insertAuditEventForTest(t, env, "runner.heartbeat", nil, "system", nil, map[string]any{"runnerId": 1}, "2027-01-01T09:07:30Z")
	insertAuditEventForTest(t, env, "repo.lock_renewed", &bobID, "repo", &repo.ID, map[string]any{"paths": []string{"a.txt"}}, "2027-01-01T09:08:00Z")
	unknownID := insertAuditEventForTest(t, env, "custom.unknown_action", nil, "system", nil, map[string]any{
		"secret": "do-not-show", "note": "hidden too",
	}, "2027-01-01T09:09:00Z")
	serverTested := insertAuditEventForTest(t, env, "server.storage_tested", nil, "system", nil, map[string]any{
		"ok": true, "duration_ms": 12, "error_code": nil,
	}, "2027-01-01T09:10:00Z")
	userUpdated := insertAuditEventForTest(t, env, "auth.user_updated", &adminID, "system", nil, map[string]any{
		"userId": aliceID, "username": "alice", "oldRole": "member", "role": "manager", "projectLimit": 5,
	}, "2027-01-01T09:10:30Z")
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "cark-unitesi", "name": "Çark Ünitesi"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create Unicode project status=%d body=%s", rec.Code, rec.Body.String())
	}
	unicodeProject := decodeProject(t, rec)
	rec = env.request(t, http.MethodPost, "/api/v1/projects/cark-unitesi/repos", env.token, map[string]any{"slug": "unite"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create Unicode repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	unicodeRepo := decodeRepository(t, rec)
	if _, err := env.db.ExecContext(context.Background(), `UPDATE repositories SET name = 'Ünite' WHERE id = ?`, unicodeRepo.ID); err != nil {
		t.Fatalf("rename Unicode repo: %v", err)
	}
	unicodeEvent := insertAuditEventForTest(t, env, "project.updated", &aliceID, "project", &unicodeProject.ID, map[string]any{
		"projectId": unicodeProject.ID, "changes": map[string]any{},
	}, "2027-01-01T09:10:40Z")
	unicodeRepoEvent := insertAuditEventForTest(t, env, "repo.checkin", &aliceID, "repo", &unicodeRepo.ID, map[string]any{
		"commitSha": "unicode-commit", "branch": "main", "paths": []string{"ç.txt"},
	}, "2027-01-01T09:10:45Z")
	rec = env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "isik", "name": "Işık"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create Işık project status=%d body=%s", rec.Code, rec.Body.String())
	}
	isikProject := decodeProject(t, rec)
	isikEvent := insertAuditEventForTest(t, env, "project.updated", &aliceID, "project", &isikProject.ID, map[string]any{
		"projectId": isikProject.ID, "changes": map[string]any{},
	}, "2027-01-01T09:10:50Z")
	deletedEvent := insertAuditEventForTest(t, env, "repo.checkin", &aliceID, "repo", &deletedRepo.ID, map[string]any{
		"commitSha": "deleted-commit", "branch": "main", "paths": []string{"old.txt"},
	}, "2027-01-01T09:11:00Z")
	if rec := env.request(t, http.MethodDelete, "/api/v1/projects/deletedproj?confirm=true&force=true", env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("delete project status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Permissions and query validation.
	if rec := env.request(t, http.MethodGet, "/api/v1/admin/activity", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauth activity status=%d", rec.Code)
	}
	for _, token := range []string{aliceSession.Token, bobSession.Token} {
		if rec := env.request(t, http.MethodGet, "/api/v1/admin/activity", token, nil); rec.Code != http.StatusForbidden {
			t.Fatalf("non-admin activity status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	for _, path := range []string{
		"/api/v1/admin/activity?limit=0", "/api/v1/admin/activity?limit=201", "/api/v1/admin/activity?before=0",
		"/api/v1/admin/activity?before=x", "/api/v1/admin/activity?group=people",
		"/api/v1/admin/activity?offset=2", "/api/v1/admin/activity?q=" + strings.Repeat("a", 201),
	} {
		if rec := env.request(t, http.MethodGet, path, env.token, nil); rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}

	all := adminActivityListHTTP(t, env, env.token, "/api/v1/admin/activity")
	byID := map[int64]model.AdminActivityEvent{}
	for _, event := range all.Events {
		byID[event.ID] = event
		if event.Action == "notification.dispatched" || event.Action == "repo.lock_renewed" || event.Action == "runner.heartbeat" {
			t.Fatalf("technical action leaked into activity: %+v", event)
		}
		if event.Action == "repo.lock_renewed" {
			t.Fatalf("renewed lock leaked")
		}
	}
	if all.NextBefore != nil {
		t.Fatalf("activity default next_before = %v", all.NextBefore)
	}
	if _, exists := byID[userCreated]; !exists {
		t.Fatalf("missing user action %d", userCreated)
	}
	userEvent := byID[userCreated]
	if userEvent.Group != "users" || userEvent.Actor == nil || userEvent.Actor.ID != adminID || userEvent.Actor.Username != "admin" ||
		userEvent.Project != nil || userEvent.Repository != nil {
		t.Fatalf("user event = %+v", userEvent)
	}
	if userEvent.Details["userId"] != float64(aliceID) || userEvent.Details["username"] != "alice" ||
		userEvent.Details["role"] != "manager" {
		t.Fatalf("user details = %+v", userEvent.Details)
	}
	forbiddenUserKeys := []string{"token", "ipAddress", "secret", "content"}
	for _, forbidden := range forbiddenUserKeys {
		if _, ok := userEvent.Details[forbidden]; ok {
			t.Fatalf("sensitive key %q in user details: %+v", forbidden, userEvent.Details)
		}
	}
	projEvent := byID[projectUpdated]
	if projEvent.Group != "projects" || projEvent.Actor == nil || projEvent.Actor.Username != "alice" ||
		projEvent.Project == nil || projEvent.Project.ID != project.ID || projEvent.Project.Name != "Gearbox" || projEvent.Project.Deleted ||
		projEvent.Repository != nil {
		t.Fatalf("project event = %+v", projEvent)
	}
	if _, ok := projEvent.Details["changes"]; !ok || len(projEvent.Details) != 2 {
		t.Fatalf("project details = %+v", projEvent.Details)
	}
	checkinEvent := byID[repoCheckin]
	if checkinEvent.Group != "projects" || checkinEvent.Actor == nil || checkinEvent.Actor.Username != "bob" ||
		checkinEvent.Project == nil || checkinEvent.Project.Name != "Gearbox" || checkinEvent.Project.Deleted ||
		checkinEvent.Repository == nil || checkinEvent.Repository.ID != repo.ID || checkinEvent.Repository.Name != "housing" || checkinEvent.Repository.Deleted {
		t.Fatalf("repo event = %+v", checkinEvent)
	}
	if checkinEvent.Details["commitSha"] != "abc123" || checkinEvent.Details["branch"] != "main" {
		t.Fatalf("repo details = %+v", checkinEvent.Details)
	}
	for _, forbidden := range []string{"content", "token"} {
		if _, ok := checkinEvent.Details[forbidden]; ok {
			t.Fatalf("sensitive key %q in repo details: %+v", forbidden, checkinEvent.Details)
		}
	}
	for _, id := range []int64{settingsUpdated, logoUpdated, logoDeleted} {
		event := byID[id]
		if event.Group != "server" || event.Actor == nil || event.Actor.Username != "admin" {
			t.Fatalf("server event = %+v", event)
		}
		if _, ok := event.Details["changes"]; !ok {
			t.Fatalf("server event missing changes details: %+v", event.Details)
		}
		if _, ok := event.Details["smtp_password"]; ok {
			t.Fatalf("server secret leaked: %+v", event.Details)
		}
	}
	unknownEvent := byID[unknownID]
	if unknownEvent.Group != "server" || unknownEvent.Details == nil || len(unknownEvent.Details) != 0 {
		t.Fatalf("unknown event = %+v", unknownEvent)
	}
	serverTestEvent := byID[serverTested]
	if serverTestEvent.Group != "server" || serverTestEvent.Actor != nil {
		t.Fatalf("server-tested event = %+v", serverTestEvent)
	}
	onlineEvent := byID[runnerOnline]
	if onlineEvent.Group != "server" || onlineEvent.Actor != nil || onlineEvent.Details["state"] != "online" {
		t.Fatalf("runner.online event must be shown = %+v", onlineEvent)
	}
	updatedEvent := byID[userUpdated]
	if updatedEvent.Group != "users" || updatedEvent.Details["oldRole"] != "member" || updatedEvent.Details["role"] != "manager" {
		t.Fatalf("auth.user_updated oldRole details = %+v", updatedEvent.Details)
	}
	if _, ok := updatedEvent.Details["token"]; ok {
		t.Fatalf("auth.user_updated leaked token: %+v", updatedEvent.Details)
	}
	deletedEventOut := byID[deletedEvent]
	if deletedEventOut.Group != "projects" || deletedEventOut.Project == nil || deletedEventOut.Project.ID != deletedProject.ID ||
		deletedEventOut.Project.Name != "Deleted Project" || !deletedEventOut.Project.Deleted || deletedEventOut.Repository == nil ||
		deletedEventOut.Repository.ID != deletedRepo.ID || deletedEventOut.Repository.Name != "oldrepo" || !deletedEventOut.Repository.Deleted {
		t.Fatalf("deleted scope event = %+v", deletedEventOut)
	}

	// Pagination cursor.
	page1 := adminActivityListHTTP(t, env, env.token, "/api/v1/admin/activity?limit=2")
	if len(page1.Events) != 2 || page1.NextBefore == nil {
		t.Fatalf("activity page1 = %+v", page1)
	}
	page2 := adminActivityListHTTP(t, env, env.token, "/api/v1/admin/activity?limit=2&before="+strconv.FormatInt(*page1.NextBefore, 10))
	if len(page2.Events) != 2 || page2.NextBefore == nil || page2.Events[0].ID >= page1.Events[1].ID {
		t.Fatalf("activity page2 = %+v", page2)
	}

	// Group filters.
	users := adminActivityListHTTP(t, env, env.token, "/api/v1/admin/activity?group=users")
	if len(users.Events) == 0 {
		t.Fatal("users group empty")
	}
	for _, event := range users.Events {
		if event.Group != "users" || !strings.HasPrefix(event.Action, "auth.") {
			t.Fatalf("users group event = %+v", event)
		}
	}
	projects := adminActivityListHTTP(t, env, env.token, "/api/v1/admin/activity?group=projects")
	foundCheckin, foundDeletion := false, false
	for _, event := range projects.Events {
		if event.Group != "projects" {
			t.Fatalf("projects group event = %+v", event)
		}
		if event.ID == repoCheckin {
			foundCheckin = true
		}
		if event.ID == deletedEvent {
			foundDeletion = true
		}
	}
	if !foundCheckin || !foundDeletion {
		t.Fatalf("projects filter missing checkin=%v deletion=%v", foundCheckin, foundDeletion)
	}
	serverEvents := adminActivityListHTTP(t, env, env.token, "/api/v1/admin/activity?group=server")
	foundSettings, foundUnknown, foundOnline := false, false, false
	for _, event := range serverEvents.Events {
		if event.Group != "server" {
			t.Fatalf("server group event = %+v", event)
		}
		if event.ID == settingsUpdated {
			foundSettings = true
		}
		if event.ID == unknownID {
			foundUnknown = true
		}
		if event.ID == runnerOnline {
			foundOnline = true
		}
	}
	if !foundSettings || !foundUnknown || !foundOnline {
		t.Fatalf("server filter missing settings=%v unknown=%v online=%v", foundSettings, foundUnknown, foundOnline)
	}

	// Search matches username, project, repository, action; literal wildcards.
	for _, tc := range []struct {
		query string
		want  int64
	}{
		{"alice", projectUpdated},
		{"Gearbox", projectUpdated},
		{"housing", repoCheckin},
		{"settings_updated", settingsUpdated},
		{"GEARBOX", repoCheckin},
		{"Deleted Project", deletedEvent},
		{"Çark", unicodeEvent},
		{"çark", unicodeEvent},
		{"ÇARK", unicodeEvent},
		{"ünitesi", unicodeEvent},
		{"Ünite", unicodeRepoEvent},
		{"ünite", unicodeRepoEvent},
		{"ışık", isikEvent},
		{"IŞIK", isikEvent},
		{"Işık", isikEvent},
		{"ISIK", isikEvent},
	} {
		result := adminActivityListHTTP(t, env, env.token, "/api/v1/admin/activity?q="+strings.ReplaceAll(tc.query, " ", "%20"))
		found := false
		for _, event := range result.Events {
			if event.ID == tc.want {
				found = true
			}
		}
		if !found {
			t.Fatalf("search q=%q did not return event %d (events=%+v)", tc.query, tc.want, result.Events)
		}
	}
	wildcard := adminActivityListHTTP(t, env, env.token, "/api/v1/admin/activity?q=%25")
	for _, event := range wildcard.Events {
		if event.ID == projectUpdated || event.ID == repoCheckin || event.ID == userCreated {
			t.Fatalf("literal %% wildcard matched unrelated event: %+v", event)
		}
	}
}
