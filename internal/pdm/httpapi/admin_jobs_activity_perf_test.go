package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestAdminJobsAndActivityPerformanceWithLargeData(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	tx, err := env.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin seed tx: %v", err)
	}
	insertProject, err := tx.PrepareContext(ctx, `INSERT INTO projects
		(slug, name, owner_id, visibility, config_repo_id, degraded_policy, storage_quota_bytes, max_repositories, created_at, last_change_at)
		VALUES (?, ?, ?, 'private', NULL, 0, NULL, 50, ?, ?)`)
	if err != nil {
		t.Fatalf("prepare project insert: %v", err)
	}
	insertRepo, err := tx.PrepareContext(ctx, `INSERT INTO repositories
		(project_id, slug, name, description, default_branch, visibility, visibility_follows_project, max_file_bytes, delete_merged_branch, is_config_repo, created_at, git_size_bytes, size_measure_mark, last_change_at)
		VALUES (?, ?, ?, '', 'main', 'private', 0, NULL, 1, 0, ?, 0, 0, ?)`)
	if err != nil {
		t.Fatalf("prepare repo insert: %v", err)
	}
	repoIDs := make([]int64, 0, 1000)
	for p := 0; p < 100; p++ {
		name := fmt.Sprintf("Project %03d", p)
		if p == 0 {
			name = "Gearbox Target"
		}
		res, err := insertProject.ExecContext(ctx, fmt.Sprintf("proj-%03d", p), name, env.user.ID, now, now)
		if err != nil {
			t.Fatalf("insert project %d: %v", p, err)
		}
		projectID, _ := res.LastInsertId()
		for r := 0; r < 10; r++ {
			res, err := insertRepo.ExecContext(ctx, projectID, fmt.Sprintf("repo-%02d", r), fmt.Sprintf("Repo %02d", r), now, now)
			if err != nil {
				t.Fatalf("insert repo %d/%d: %v", p, r, err)
			}
			repoID, _ := res.LastInsertId()
			repoIDs = append(repoIDs, repoID)
		}
	}
	_ = insertProject.Close()
	_ = insertRepo.Close()
	runnerRes, err := tx.ExecContext(ctx, `INSERT INTO runners
		(name, token_hash, os, engine_version, adapters_json, capabilities_json, license_slots_json, status, state, created_at)
		VALUES ('perf-runner', 'hash', 'linux', '1.0', '[]', '[]', '{"limit":1}', 'online', 'online', ?)`, now)
	if err != nil {
		t.Fatalf("insert runner: %v", err)
	}
	runnerID, _ := runnerRes.LastInsertId()
	insertJob, err := tx.PrepareContext(ctx, `INSERT INTO jobs
		(repo_id, commit_sha, trigger_event, workflow_name, executor, required_engine_version,
		 required_adapters_json, job_definition_json, required_capabilities_json, status, runner_id,
		 failure_json, created_at, started_at, finished_at, attempt_count)
		VALUES (?, ?, 'checkin', 'ci', 'engine', '', '[]', '{}', '[]', ?, ?, ?, ?, ?, ?, 0)`)
	if err != nil {
		t.Fatalf("prepare job insert: %v", err)
	}
	statuses := []string{"queued", "running", "passed", "failed", "canceled"}
	failedJSON := `{"code":"build_failed","message":"compile error"}`
	for i := 0; i < 50000; i++ {
		status := statuses[i%len(statuses)]
		var runnerArg, failureArg, startedArg, finishedArg any
		if status != "queued" {
			runnerArg = runnerID
			startedArg = now
		}
		if status == "failed" {
			failureArg = failedJSON
		}
		if status == "passed" || status == "failed" || status == "canceled" {
			finishedArg = now
		}
		commit := fmt.Sprintf("%040x", i+1)
		if _, err := insertJob.ExecContext(ctx, repoIDs[i%len(repoIDs)], commit, status, runnerArg, failureArg, now, startedArg, finishedArg); err != nil {
			t.Fatalf("insert job %d: %v", i, err)
		}
	}
	_ = insertJob.Close()
	insertAudit, err := tx.PrepareContext(ctx, `INSERT INTO audit_events
		(action, actor_id, scope_type, scope_id, origin, metadata_json, created_at)
		VALUES (?, ?, ?, ?, 'api', ?, ?)`)
	if err != nil {
		t.Fatalf("prepare audit insert: %v", err)
	}
	metadata := `{"workItemId":1,"number":1,"branch":"main","paths":["a.txt"]}`
	for i := 0; i < 200000; i++ {
		action := "repo.checkin"
		scopeType := "repo"
		var scopeArg any = repoIDs[i%len(repoIDs)]
		var actorArg any = env.user.ID
		metaArg := metadata
		switch {
		case i%100 == 0:
			action = "server.storage_tested"
			scopeType = "system"
			scopeArg = nil
			actorArg = nil
			metaArg = `{"ok":true,"duration_ms":5}`
		case i%7 == 0:
			action = "project.updated"
			scopeType = "project"
			// pick project owning the repo via modulo relationship
			scopeArg = int64((i%len(repoIDs))/10 + 1)
			metaArg = `{"projectId":1,"changes":{}}`
		}
		if _, err := insertAudit.ExecContext(ctx, action, actorArg, scopeType, scopeArg, metaArg, now); err != nil {
			t.Fatalf("insert audit %d: %v", i, err)
		}
	}
	_ = insertAudit.Close()
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit seed tx: %v", err)
	}

	measure := func(label, path string, limit time.Duration) {
		start := time.Now()
		rec := env.request(t, http.MethodGet, path, env.token, nil)
		elapsed := time.Since(start)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", label, rec.Code, rec.Body.String())
		}
		t.Logf("%s: %v", label, elapsed)
		if raceDetectorEnabled {
			limit = 30 * time.Second
		}
		if elapsed >= limit {
			t.Fatalf("%s took %v, want under %v", label, elapsed, limit)
		}
	}
	measure("jobs page 50 of 50k unfiltered", "/api/v1/admin/jobs?limit=50", time.Second)
	measure("jobs page 50 of 50k status=failed", "/api/v1/admin/jobs?limit=50&status=failed", time.Second)
	measure("activity page 50 of 200k unfiltered", "/api/v1/admin/activity?limit=50", time.Second)
	measure("activity page 50 of 200k group=projects", "/api/v1/admin/activity?limit=50&group=projects", time.Second)
	measure("activity page 50 of 200k group=projects search=Gearbox", "/api/v1/admin/activity?limit=50&group=projects&q=Gearbox", time.Second)
	measure("activity page 50 of 200k group=server", "/api/v1/admin/activity?limit=50&group=server", time.Second)
	measure("activity page 50 of 200k search=Gearbox", "/api/v1/admin/activity?limit=50&q=Gearbox", time.Second)
	measure("activity page 50 of 200k search no result", "/api/v1/admin/activity?limit=50&q=no-such-term-xyz", time.Second)
}
