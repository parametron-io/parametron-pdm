package httpapi

import (
	"context"
	"net/http"
	"testing"
	"time"

	"parametron/internal/pdm/service"
)

func TestAdminJobsQueuedAtCreatedRetryAndStaleRequeue(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	rec := env.request(t, http.MethodPost, "/api/v1/projects", env.token, map[string]any{"slug": "queuedproj", "name": "Queued Project"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create project status=%d body=%s", rec.Code, rec.Body.String())
	}
	project := decodeProject(t, rec)
	rec = env.request(t, http.MethodPost, "/api/v1/projects/queuedproj/repos", env.token, map[string]any{"slug": "queuedrepo"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create repo status=%d body=%s", rec.Code, rec.Body.String())
	}
	repo := decodeRepository(t, rec)
	_ = project
	oldCreated := "2027-01-01T10:00:00Z"
	failedJSON := `{"code":"build_failed","message":"failed"}`
	started := "2027-01-01T10:01:00Z"
	finished := "2027-01-01T10:02:00Z"
	failedJob := insertJobForTest(t, env, repo.ID, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "failed", nil, &failedJSON, oldCreated, &started, &finished)
	// A row from before queued_at existed (null) falls back to created_at.
	list := adminJobsListHTTP(t, env, "/api/v1/admin/jobs")
	found := false
	for _, job := range list.Jobs {
		if job.ID == failedJob {
			found = true
			if job.CreatedAt != oldCreated || job.QueuedAt != oldCreated {
				t.Fatalf("pre-retry queued_at=%q created_at=%q want both %q", job.QueuedAt, job.CreatedAt, oldCreated)
			}
		}
	}
	if !found {
		t.Fatal("failed job missing from admin list")
	}

	rec = env.request(t, http.MethodPost, "/api/v1/jobs/"+formatID(failedJob)+"/retry", env.token, map[string]any{"reason": "retry for queued_at"})
	if rec.Code != http.StatusOK {
		t.Fatalf("retry status=%d body=%s", rec.Code, rec.Body.String())
	}
	list = adminJobsListHTTP(t, env, "/api/v1/admin/jobs")
	found = false
	for _, job := range list.Jobs {
		if job.ID != failedJob {
			continue
		}
		found = true
		queuedAt, err := time.Parse(time.RFC3339Nano, job.QueuedAt)
		if err != nil {
			t.Fatalf("parse retried queued_at %q: %v", job.QueuedAt, err)
		}
		createdAt, _ := time.Parse(time.RFC3339Nano, oldCreated)
		if job.CreatedAt != oldCreated || !queuedAt.After(createdAt) || job.Status != "queued" {
			t.Fatalf("retried job created=%q queued=%q status=%s", job.CreatedAt, job.QueuedAt, job.Status)
		}
		if time.Since(queuedAt) > time.Minute || time.Until(queuedAt) > time.Minute {
			t.Fatalf("retried queued_at %v is not now", queuedAt)
		}
	}
	if !found {
		t.Fatal("retried job missing")
	}

	runnerRes, err := env.db.ExecContext(ctx, `INSERT INTO runners
		(name, token_hash, os, engine_version, adapters_json, capabilities_json, license_slots_json, status, state, created_at)
		VALUES ('queued-offline-runner', 'hash', 'linux', '1.0', '[]', '[]', '{"limit":1}', 'offline', 'offline', ?)`, oldCreated)
	if err != nil {
		t.Fatalf("insert offline runner: %v", err)
	}
	runnerID, _ := runnerRes.LastInsertId()
	runningJob := insertJobForTest(t, env, repo.ID, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "running", &runnerID, nil, oldCreated, &started, nil)
	recoveryAt := time.Date(2027, 2, 1, 12, 0, 0, 0, time.UTC)
	result, err := env.service.RunRecovery(ctx, service.RecoveryOptions{Now: recoveryAt})
	if err != nil || result.JobsRequeued < 1 {
		t.Fatalf("RunRecovery result=%+v err=%v", result, err)
	}
	list = adminJobsListHTTP(t, env, "/api/v1/admin/jobs")
	found = false
	for _, job := range list.Jobs {
		if job.ID != runningJob {
			continue
		}
		found = true
		if job.Status != "queued" || job.CreatedAt != oldCreated || job.QueuedAt != recoveryAt.Format(time.RFC3339Nano) {
			t.Fatalf("stale requeued job status=%s created=%q queued=%q want queued_at %q", job.Status, job.CreatedAt, job.QueuedAt, recoveryAt.Format(time.RFC3339Nano))
		}
	}
	if !found {
		t.Fatal("stale requeued job missing")
	}
}

func TestAdminActivitySearchUsernameDetailsRunnerNameAndNoOtherDetails(t *testing.T) {
	env := newTestEnv(t)
	adminID := env.user.ID
	userRenamed := insertAuditEventForTest(t, env, "auth.user_updated", &adminID, "system", nil, map[string]any{
		"userId": 42, "username": "zey-new-login", "oldUsername": "zey-old-login",
		"changedUsername": "zey-new-login", "changedEmail": "hidden-email-token@example.test",
		"oldEmail": "hidden-old-email-token@example.test", "reason": "hidden-reason-token",
	}, "2027-01-01T09:00:00Z")
	unicodeRenamed := insertAuditEventForTest(t, env, "auth.user_updated", &adminID, "system", nil, map[string]any{
		"userId": 43, "username": "İlknur-Şube", "changedUsername": "İlknur-Şube",
	}, "2027-01-01T09:01:00Z")
	runnerOnline := insertAuditEventForTest(t, env, "runner.online", nil, "system", nil, map[string]any{
		"runnerId": 1, "name": "runner-omega-token", "state": "online",
	}, "2027-01-01T09:02:00Z")
	nonRunnerName := insertAuditEventForTest(t, env, "project.updated", &adminID, "system", nil, map[string]any{
		"projectId": 1, "name": "only-name-in-non-runner", "changes": map[string]any{},
	}, "2027-01-01T09:03:00Z")
	search := func(query string) map[int64]bool {
		t.Helper()
		list := adminActivityListHTTP(t, env, env.token, "/api/v1/admin/activity?q="+query)
		ids := map[int64]bool{}
		for _, event := range list.Events {
			ids[event.ID] = true
		}
		return ids
	}
	for _, query := range []string{"zey-old-login", "zey-new-login", "ZEY-OLD-LOGIN"} {
		if ids := search(query); !ids[userRenamed] {
			t.Fatalf("search q=%q did not find renamed user event %d (events=%v)", query, userRenamed, ids)
		}
	}
	for _, query := range []string{"ilknur-şube", "İLKNUR-ŞUBE"} {
		if ids := search(query); !ids[unicodeRenamed] {
			t.Fatalf("search q=%q did not find Unicode username event %d (events=%v)", query, unicodeRenamed, ids)
		}
	}
	if ids := search("runner-omega-token"); !ids[runnerOnline] {
		t.Fatalf("search runner.registered name missing event %d (events=%v)", runnerOnline, ids)
	}
	if ids := search("only-name-in-non-runner"); ids[nonRunnerName] {
		t.Fatalf("non-runner metadata name matched event %d (events=%v)", nonRunnerName, ids)
	}
	for _, query := range []string{"hidden-email-token", "hidden-reason-token", "username"} {
		if ids := search(query); len(ids) != 0 {
			t.Fatalf("search q=%q matched non-searched detail/key: events=%v", query, ids)
		}
	}
}
