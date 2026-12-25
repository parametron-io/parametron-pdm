package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

func registerRunner(t *testing.T, st *store.Store, name, tokenHash string, projectID *int64, version string, adapters []string, slots int) model.Runner {
	t.Helper()
	runner, err := st.RegisterRunner(context.Background(), store.RegisterRunnerParams{
		Name: name, TokenHash: tokenHash, ProjectID: projectID, OS: "linux",
		EngineVersion: version, Adapters: adapters, LicenseSlots: slots, Now: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	return runner
}

func createJob(t *testing.T, st *store.Store, repoID int64, actorID int64, commitSHA string, version string, adapters []string, now time.Time) model.Job {
	t.Helper()
	job, err := st.CreateJob(context.Background(), store.CreateJobParams{
		RepoID: repoID, CommitSHA: commitSHA, TriggerEvent: "manual", WorkflowName: "engine",
		RequiredEngineVersion: version, RequiredAdapters: adapters, ActorID: actorID,
		Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	return job
}

func TestRegisterRunnerUpsertAndHeartbeat(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	project := createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)

	runner := registerRunner(t, st, "runner-1", "hash-1", nil, "dev", []string{"freecad"}, 2)
	if runner.ID == 0 || runner.ProjectID != nil || runner.Status != "online" || runner.LicenseSlots != 2 ||
		len(runner.Adapters) != 1 || runner.Adapters[0] != "freecad" || runner.LastHeartbeatAt == "" {
		t.Fatalf("unexpected runner: %+v", runner)
	}

	updated := registerRunner(t, st, "runner-1", "hash-1", &project.ID, "1.2", []string{"solidworks", "freecad"}, 3)
	if updated.ID != runner.ID || updated.ProjectID == nil || *updated.ProjectID != project.ID ||
		updated.EngineVersion != "1.2" || updated.LicenseSlots != 3 ||
		len(updated.Adapters) != 2 || updated.Adapters[0] != "freecad" || updated.Adapters[1] != "solidworks" {
		t.Fatalf("unexpected updated runner: %+v", updated)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM runners`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("runners count = %d, %v", count, err)
	}

	now := time.Now().UTC().Add(time.Minute)
	beat, err := st.HeartbeatRunner(ctx, runner.ID, "hash-1", now)
	if err != nil || beat.Status != "online" || beat.LastHeartbeatAt != now.Format(time.RFC3339Nano) {
		t.Fatalf("HeartbeatRunner = %+v, %v", beat, err)
	}
	if _, err := st.HeartbeatRunner(ctx, runner.ID, "wrong", now); model.Code(err) != "forbidden" {
		t.Fatalf("wrong token heartbeat code = %q, want forbidden", model.Code(err))
	}
	if _, err := st.HeartbeatRunner(ctx, 9999, "hash-1", now); model.Code(err) != "not_found" {
		t.Fatalf("missing runner heartbeat code = %q, want not_found", model.Code(err))
	}

	if _, err := st.RegisterRunner(ctx, store.RegisterRunnerParams{
		Name: "bad name!", TokenHash: "h", OS: "linux", EngineVersion: "dev", LicenseSlots: 1, Now: now,
	}); model.Code(err) != "invalid_runner_name" {
		t.Fatalf("bad runner name code = %q, want invalid_runner_name", model.Code(err))
	}
	if _, err := st.RegisterRunner(ctx, store.RegisterRunnerParams{
		Name: "runner-2", TokenHash: "h", OS: "linux", EngineVersion: "dev", LicenseSlots: 0, Now: now,
	}); model.Code(err) != "invalid_request" {
		t.Fatalf("zero slots code = %q, want invalid_request", model.Code(err))
	}
	missingProjectID := int64(9999)
	if _, err := st.RegisterRunner(ctx, store.RegisterRunnerParams{
		Name: "runner-3", TokenHash: "h", ProjectID: &missingProjectID, OS: "linux", EngineVersion: "dev", LicenseSlots: 1, Now: now,
	}); model.Code(err) != "not_found" {
		t.Fatalf("missing project scope code = %q, want not_found", model.Code(err))
	}
}

func TestCreateJobListOrderAndAudit(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)
	repo := createTestRepo(t, st, user, "customer-a", "part-x")
	commit := strings.Repeat("a", 40)
	base := time.Now().UTC()

	later := createJob(t, st, repo.ID, user.ID, commit, "dev", []string{"freecad", "freecad", " "}, base.Add(time.Second))
	earlier := createJob(t, st, repo.ID, user.ID, commit, "", nil, base)
	if len(later.RequiredAdapters) != 1 || later.RequiredAdapters[0] != "freecad" {
		t.Fatalf("required adapters not normalized: %+v", later.RequiredAdapters)
	}
	if earlier.Status != model.JobQueued || earlier.TriggerEvent != "manual" || earlier.WorkflowName != "engine" {
		t.Fatalf("unexpected job: %+v", earlier)
	}

	queued, err := st.ListQueuedJobs(ctx)
	if err != nil || len(queued) != 2 || queued[0].ID != earlier.ID || queued[1].ID != later.ID {
		t.Fatalf("queued order = %+v, %v", queued, err)
	}
	loaded, err := st.GetJob(ctx, earlier.ID)
	if err != nil || loaded.ID != earlier.ID || loaded.Status != model.JobQueued {
		t.Fatalf("GetJob = %+v, %v", loaded, err)
	}
	var auditCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'job.queued'`).Scan(&auditCount); err != nil || auditCount != 2 {
		t.Fatalf("job.queued audit count = %d, %v", auditCount, err)
	}
}

func TestAssignJobTokenValidationAndCompletion(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)
	repo := createTestRepo(t, st, user, "customer-a", "part-x")
	runner := registerRunner(t, st, "runner-1", "runner-hash", nil, "dev", []string{"freecad"}, 1)
	now := time.Now().UTC()
	job := createJob(t, st, repo.ID, user.ID, strings.Repeat("b", 40), "dev", []string{"freecad"}, now)

	assigned, err := st.AssignJobToRunner(ctx, store.AssignJobParams{
		JobID: job.ID, RunnerID: runner.ID, JobTokenHash: "token-hash-1",
		TokenExpiresAt: now.Add(time.Minute), Origin: audit.OriginRunner, IPAddress: "127.0.0.1", Now: now,
	})
	if err != nil {
		t.Fatalf("AssignJobToRunner: %v", err)
	}
	if assigned.Status != model.JobRunning || assigned.RunnerID == nil || *assigned.RunnerID != runner.ID || assigned.StartedAt == nil {
		t.Fatalf("assigned job: %+v", assigned)
	}
	if _, err := st.AssignJobToRunner(ctx, store.AssignJobParams{
		JobID: job.ID, RunnerID: runner.ID, JobTokenHash: "token-hash-2",
		TokenExpiresAt: now.Add(time.Minute), Origin: audit.OriginRunner, Now: now,
	}); model.Code(err) != "invalid_job_state" {
		t.Fatalf("double assign code = %q, want invalid_job_state", model.Code(err))
	}
	running, err := st.CountRunningJobsByRunner(ctx, runner.ID)
	if err != nil || running != 1 {
		t.Fatalf("running count = %d, %v", running, err)
	}

	runnerID, resolved, err := st.ResolveJobToken(ctx, job.ID, "token-hash-1", now.Add(time.Second))
	if err != nil || runnerID != runner.ID || resolved.ID != job.ID {
		t.Fatalf("ResolveJobToken = %d, %+v, %v", runnerID, resolved, err)
	}
	if _, _, err := st.ResolveJobToken(ctx, job.ID+1, "token-hash-1", now); model.Code(err) != "invalid_job_token" {
		t.Fatalf("wrong job token code = %q, want invalid_job_token", model.Code(err))
	}
	if _, _, err := st.ResolveJobToken(ctx, job.ID, "token-hash-1", now.Add(2*time.Minute)); model.Code(err) != "invalid_job_token" {
		t.Fatalf("expired token code = %q, want invalid_job_token", model.Code(err))
	}
	if _, _, err := st.ResolveJobToken(ctx, job.ID, "other-hash", now); model.Code(err) != "invalid_job_token" {
		t.Fatalf("unknown token code = %q, want invalid_job_token", model.Code(err))
	}

	record := []byte(`{"schemaVersion":"1.0","packageKey":"test"}`)
	exitCode := 0
	if err := st.CompleteJob(ctx, store.CompleteJobParams{
		JobID: job.ID, RunnerID: runner.ID, Status: model.JobPassed, ExitCode: &exitCode,
		NormalizedRecord: record,
		Artifacts: []store.CompleteJobArtifact{
			{Name: "zeta.step", ContentType: "model/step", SizeBytes: 5, SHA256: strings.Repeat("c", 64), StorageKey: "cc/" + strings.Repeat("c", 64)},
			{Name: "prm.report.json", ContentType: "application/json", SizeBytes: 3, SHA256: strings.Repeat("d", 64), StorageKey: "dd/" + strings.Repeat("d", 64)},
		},
		Origin: audit.OriginRunner, IPAddress: "127.0.0.1", Now: now.Add(2 * time.Second),
	}); err != nil {
		t.Fatalf("CompleteJob: %v", err)
	}

	completed, err := st.GetJob(ctx, job.ID)
	if err != nil || completed.Status != model.JobPassed || completed.FinishedAt == nil ||
		completed.ExitCode == nil || *completed.ExitCode != 0 || string(completed.NormalizedRecord) != string(record) {
		t.Fatalf("completed job = %+v, %v", completed, err)
	}
	artifacts, err := st.ListArtifactsByJob(ctx, job.ID)
	if err != nil || len(artifacts) != 2 || artifacts[0].Name != "prm.report.json" || artifacts[1].Name != "zeta.step" {
		t.Fatalf("artifacts = %+v, %v", artifacts, err)
	}
	if _, _, err := st.ResolveJobToken(ctx, job.ID, "token-hash-1", now.Add(3*time.Second)); model.Code(err) != "invalid_job_token" {
		t.Fatalf("token after completion code = %q, want invalid_job_token", model.Code(err))
	}
	if running, _ := st.CountRunningJobsByRunner(ctx, runner.ID); running != 0 {
		t.Fatalf("running count after completion = %d, want 0", running)
	}
	if err := st.CompleteJob(ctx, store.CompleteJobParams{
		JobID: job.ID, RunnerID: runner.ID, Status: model.JobPassed, ExitCode: &exitCode,
		Origin: audit.OriginRunner, Now: now,
	}); model.Code(err) != "invalid_job_state" {
		t.Fatalf("second complete code = %q, want invalid_job_state", model.Code(err))
	}

	var picked, completedAudits int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'job.picked'`).Scan(&picked); err != nil || picked != 1 {
		t.Fatalf("job.picked audit count = %d, %v", picked, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'job.completed'`).Scan(&completedAudits); err != nil || completedAudits != 1 {
		t.Fatalf("job.completed audit count = %d, %v", completedAudits, err)
	}

	queuedJob := createJob(t, st, repo.ID, user.ID, strings.Repeat("e", 40), "", nil, now)
	failure := &model.JobFailure{Code: "engine_exit_nonzero", Message: "failed"}
	code := 3
	if err := st.CompleteJob(ctx, store.CompleteJobParams{
		JobID: queuedJob.ID, RunnerID: runner.ID, Status: model.JobFailed, ExitCode: &code,
		Failure: failure, Origin: audit.OriginRunner, Now: now,
	}); model.Code(err) != "invalid_job_state" {
		t.Fatalf("complete queued job code = %q, want invalid_job_state", model.Code(err))
	}
}
