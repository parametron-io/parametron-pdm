package store_test

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

func TestReconcileRunnerStatesTransitionsAndCredentials(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)
	createTestRepo(t, st, user, "customer-a", "part-x")

	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	runner := registerRunner(t, st, "runner-1", "legacy-hash", nil, "dev", []string{"freecad"}, 1)
	// registerRunner uses time.Now; rewrite heartbeat to deterministic base.
	if _, err := db.ExecContext(ctx, `UPDATE runners SET last_heartbeat_at = ?, state_changed_at = ? WHERE id = ?`,
		base.Format(time.RFC3339Nano), base.Format(time.RFC3339Nano), runner.ID); err != nil {
		t.Fatalf("set heartbeat: %v", err)
	}
	// Age 50s stays online; age 70s becomes stale; age 130s becomes offline.
	transitions, err := st.ReconcileRunnerStates(ctx, store.ReconcileRunnerParams{
		Now: base.Add(50 * time.Second), StaleAfter: 60 * time.Second, OfflineAfter: 120 * time.Second,
	})
	if err != nil || len(transitions) != 0 {
		t.Fatalf("online reconcile = %+v err=%v", transitions, err)
	}
	transitions, err = st.ReconcileRunnerStates(ctx, store.ReconcileRunnerParams{
		Now: base.Add(70 * time.Second), StaleAfter: 60 * time.Second, OfflineAfter: 120 * time.Second,
	})
	if err != nil || len(transitions) != 1 || transitions[0].PreviousState != "online" || transitions[0].NewState != "stale" {
		t.Fatalf("stale reconcile = %+v err=%v", transitions, err)
	}
	// Repeat at same age is deterministic/no duplicate audit.
	if transitions, err = st.ReconcileRunnerStates(ctx, store.ReconcileRunnerParams{
		Now: base.Add(80 * time.Second), StaleAfter: 60 * time.Second, OfflineAfter: 120 * time.Second,
	}); err != nil || len(transitions) != 0 {
		t.Fatalf("repeat stale reconcile = %+v err=%v", transitions, err)
	}
	transitions, err = st.ReconcileRunnerStates(ctx, store.ReconcileRunnerParams{
		Now: base.Add(130 * time.Second), StaleAfter: 60 * time.Second, OfflineAfter: 120 * time.Second,
	})
	if err != nil || len(transitions) != 1 || transitions[0].NewState != "offline" {
		t.Fatalf("offline reconcile = %+v err=%v", transitions, err)
	}
	staleRunner, err := st.GetRunner(ctx, runner.ID)
	if err != nil || staleRunner.Status != model.RunnerStatusOffline || staleRunner.StateChangedAt == "" {
		t.Fatalf("offline runner = %+v err=%v", staleRunner, err)
	}
	recovered, err := st.UpdateRunnerHeartbeat(ctx, runner.ID, base.Add(140*time.Second), audit.OriginRunner, "127.0.0.1", "runner:1/credential:1")
	if err != nil || recovered.Status != model.RunnerStatusOnline {
		t.Fatalf("recovered heartbeat = %+v err=%v", recovered, err)
	}
	var staleAudits, offlineAudits, onlineAudits int
	for action, target := range map[string]*int{"runner.stale": &staleAudits, "runner.offline": &offlineAudits, "runner.online": &onlineAudits} {
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(target); err != nil {
			t.Fatalf("count %s: %v", action, err)
		}
	}
	if staleAudits != 1 || offlineAudits != 1 || onlineAudits != 1 {
		t.Fatalf("transition audits stale=%d offline=%d online=%d", staleAudits, offlineAudits, onlineAudits)
	}

	// Per-runner credential lifecycle: issue, resolve, rotate, revoke.
	credential, err := st.CreateRunnerCredential(ctx, store.CreateRunnerCredentialParams{
		RunnerID: runner.ID, TokenHash: "hash-a", Prefix: "pdp_runner_aaaa", Label: "one", Now: base,
	})
	if err != nil || credential.ID == 0 || credential.RunnerID != runner.ID {
		t.Fatalf("CreateRunnerCredential = %+v err=%v", credential, err)
	}
	resolved, resolvedCred, err := st.ResolveRunnerCredential(ctx, "hash-a", base.Add(time.Minute))
	if err != nil || resolved.ID != runner.ID || resolvedCred.ID != credential.ID || resolvedCred.LastUsedAt == nil {
		t.Fatalf("ResolveRunnerCredential = %+v %+v err=%v", resolved, resolvedCred, err)
	}
	rotated, err := st.CreateRunnerCredential(ctx, store.CreateRunnerCredentialParams{
		RunnerID: runner.ID, TokenHash: "hash-b", Prefix: "pdp_runner_bbbb", Label: "two",
		RevokeExisting: true, AuditAction: "runner.credential_rotated", Now: base.Add(2 * time.Minute),
	})
	if err != nil || rotated.ID == credential.ID {
		t.Fatalf("rotated credential = %+v err=%v", rotated, err)
	}
	if _, _, err := st.ResolveRunnerCredential(ctx, "hash-a", base.Add(3*time.Minute)); model.Code(err) != "not_found" {
		t.Fatalf("old credential resolve code = %q", model.Code(err))
	}
	if _, _, err := st.ResolveRunnerCredential(ctx, "hash-b", base.Add(3*time.Minute)); err != nil {
		t.Fatalf("new credential resolve: %v", err)
	}
	credentials, err := st.ListRunnerCredentials(ctx, runner.ID)
	if err != nil || len(credentials) != 2 || credentials[0].RevokedAt == nil || credentials[1].RevokedAt != nil {
		t.Fatalf("ListRunnerCredentials = %+v err=%v", credentials, err)
	}
	revokedCount, err := st.RevokeRunnerCredentials(ctx, runner.ID, user.ID, audit.OriginAPI, "127.0.0.1", base.Add(4*time.Minute))
	if err != nil || revokedCount != 1 {
		t.Fatalf("RevokeRunnerCredentials count=%d err=%v", revokedCount, err)
	}
	if _, _, err := st.ResolveRunnerCredential(ctx, "hash-b", base.Add(5*time.Minute)); model.Code(err) != "not_found" {
		t.Fatalf("revoked credential resolve code = %q", model.Code(err))
	}
	if _, err := st.CreateRunnerCredential(ctx, store.CreateRunnerCredentialParams{
		RunnerID: runner.ID, TokenHash: "hash-c", Prefix: "pdp_runner_cccc", Now: base,
	}); err != nil {
		t.Fatalf("credential before revoke: %v", err)
	}
	revokedRunner, err := st.RevokeRunner(ctx, runner.ID, user.ID, audit.OriginAPI, "127.0.0.1", base.Add(6*time.Minute))
	if err != nil || revokedRunner.Status != model.RunnerStatusRevoked || revokedRunner.RevokedAt == nil || revokedRunner.TokenHash != "" {
		t.Fatalf("RevokeRunner = %+v err=%v", revokedRunner, err)
	}
	if _, _, err := st.ResolveRunnerCredential(ctx, "hash-c", base.Add(7*time.Minute)); model.Code(err) != "not_found" {
		t.Fatalf("revoked runner credential resolve code = %q", model.Code(err))
	}
	if _, err := st.CreateRunnerCredential(ctx, store.CreateRunnerCredentialParams{
		RunnerID: runner.ID, TokenHash: "hash-d", Prefix: "pdp_runner_dddd", Now: base,
	}); model.Code(err) != "runner_revoked" {
		t.Fatalf("credential issue on revoked runner code = %q", model.Code(err))
	}
	// Admin enrollment creates offline runner, rejects duplicates, stays offline on reconcile.
	enrolled, err := st.CreateRunnerEnrollment(ctx, store.RegisterRunnerParams{
		Name: "enrolled-runner", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		LicenseSlots: 1, ActorID: user.ID, Origin: audit.OriginAPI, Now: base,
	})
	if err != nil || enrolled.Status != model.RunnerStatusOffline || enrolled.LastHeartbeatAt != "" {
		t.Fatalf("CreateRunnerEnrollment = %+v err=%v", enrolled, err)
	}
	if transitions, err := st.ReconcileRunnerStates(ctx, store.ReconcileRunnerParams{
		Now: base.Add(time.Hour), StaleAfter: time.Minute, OfflineAfter: 2 * time.Minute,
	}); err != nil || len(transitions) != 0 {
		t.Fatalf("enrolled runner reconcile = %+v err=%v", transitions, err)
	}
	if _, err := st.CreateRunnerEnrollment(ctx, store.RegisterRunnerParams{
		Name: "enrolled-runner", OS: "linux", EngineVersion: "dev", LicenseSlots: 1, Now: base,
	}); model.Code(err) != "runner_exists" {
		t.Fatalf("duplicate enrollment code = %q", model.Code(err))
	}
}

func TestJobCancellationRetryTokenInvalidationAndStaleRecovery(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	createProject(t, st, user.ID, "customer-a", model.VisibilityPrivate)
	repo := createTestRepo(t, st, user, "customer-a", "part-x")
	base := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	runner := registerRunner(t, st, "runner-1", "legacy-hash", nil, "dev", []string{"freecad"}, 1)
	if _, err := db.ExecContext(ctx, `UPDATE runners SET last_heartbeat_at = ?, state = 'online', status = 'online' WHERE id = ?`,
		base.Format(time.RFC3339Nano), runner.ID); err != nil {
		t.Fatalf("reset runner heartbeat: %v", err)
	}
	commit := strings.Repeat("b", 40)
	createRunning := func(key string, now time.Time) (model.Job, string) {
		t.Helper()
		job := createJob(t, st, repo.ID, user.ID, commit, "dev", []string{"freecad"}, now)
		tokenHash := "token-hash-" + key
		assigned, err := st.AssignJobToRunner(ctx, store.AssignJobParams{
			JobID: job.ID, RunnerID: runner.ID, JobTokenHash: tokenHash,
			TokenExpiresAt: now.Add(30 * time.Minute), Origin: audit.OriginRunner, IPAddress: "127.0.0.1", Now: now,
		})
		if err != nil || assigned.Status != model.JobRunning {
			t.Fatalf("assign job %d: %+v err=%v", job.ID, assigned, err)
		}
		return job, tokenHash
	}

	// Cancel a running job: terminal state, token invalid, quota reservation cleanup, audit.
	job, tokenHash := createRunning("cancel", base)
	if _, err := db.ExecContext(ctx, `INSERT INTO storage_quota_reservations (project_id, repo_id, sha256, size_bytes, owner_kind, owner_key, expires_at, created_at)
		VALUES (?, ?, ?, 4, 'artifact', ?, ?, ?)`, repo.ProjectID, repo.ID, strings.Repeat("e", 64), "artifact-job:"+strconv.FormatInt(job.ID, 10), base.Add(time.Hour).Format(time.RFC3339Nano), base.Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("insert artifact reservation: %v", err)
	}
	canceled, err := st.CancelJob(ctx, store.CancelJobParams{JobID: job.ID, ActorID: user.ID, Reason: "operator request", Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: base.Add(time.Minute)})
	if err != nil || canceled.Status != model.JobCanceled || canceled.FinishedAt == nil || canceled.Failure == nil || canceled.Failure.Code != "canceled" {
		t.Fatalf("CancelJob = %+v err=%v", canceled, err)
	}
	if _, _, err := st.ResolveJobToken(ctx, job.ID, tokenHash, base.Add(2*time.Minute)); model.Code(err) != "invalid_job_token" {
		t.Fatalf("canceled token code = %q", model.Code(err))
	}
	if _, err := st.CancelJob(ctx, store.CancelJobParams{JobID: job.ID, ActorID: user.ID, Now: base}); model.Code(err) != "invalid_job_state" {
		t.Fatalf("double cancel code = %q", model.Code(err))
	}
	var reservations int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM storage_quota_reservations WHERE owner_key = ?`, "artifact-job:"+strconv.FormatInt(job.ID, 10)).Scan(&reservations); err != nil || reservations != 0 {
		t.Fatalf("canceled job reservations = %d err=%v", reservations, err)
	}
	retried, err := st.RetryJob(ctx, store.RetryJobParams{JobID: job.ID, ActorID: user.ID, Reason: "retry canceled", Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: base.Add(3 * time.Minute)})
	if err != nil || retried.Status != model.JobQueued || retried.AttemptCount != 1 || retried.RunnerID != nil || retried.StartedAt != nil || retried.FinishedAt != nil || retried.Failure != nil {
		t.Fatalf("RetryJob = %+v err=%v", retried, err)
	}
	if _, err := st.RetryJob(ctx, store.RetryJobParams{JobID: job.ID, ActorID: user.ID, Now: base}); model.Code(err) != "invalid_job_state" {
		t.Fatalf("retry queued code = %q", model.Code(err))
	}

	// Stale (not yet offline) runner + fail policy -> job failed with runner_stale.
	staleJob, staleToken := createRunning("stale", base.Add(time.Minute))
	if _, err := db.ExecContext(ctx, `UPDATE runners SET state = 'stale', status = 'offline' WHERE id = ?`, runner.ID); err != nil {
		t.Fatalf("mark runner stale: %v", err)
	}
	failResult, err := st.RecoverStaleJobs(ctx, store.RecoverStaleJobsParams{
		Now: base.Add(2 * time.Minute), LeaseDuration: time.Hour, Policy: string(store.StaleJobPolicyFail),
	})
	if err != nil || failResult.FailedJobs != 1 || failResult.RequeuedJobs != 0 {
		t.Fatalf("RecoverStaleJobs fail = %+v err=%v", failResult, err)
	}
	failed, err := st.GetJob(ctx, staleJob.ID)
	if err != nil || failed.Status != model.JobFailed || failed.Failure == nil || failed.Failure.Code != "runner_stale" || failed.FinishedAt == nil {
		t.Fatalf("recovered failed job = %+v err=%v", failed, err)
	}
	if _, _, err := st.ResolveJobToken(ctx, staleJob.ID, staleToken, base.Add(3*time.Minute)); model.Code(err) != "invalid_job_token" {
		t.Fatalf("stale failed token code = %q", model.Code(err))
	}

	// Offline runner + requeue policy -> queued with attempt_count increment.
	offlineJob, offlineToken := createRunning("offline", base.Add(time.Minute))
	if _, err := db.ExecContext(ctx, `UPDATE runners SET state = 'offline', status = 'offline' WHERE id = ?`, runner.ID); err != nil {
		t.Fatalf("mark runner offline: %v", err)
	}
	requeueResult, err := st.RecoverStaleJobs(ctx, store.RecoverStaleJobsParams{
		Now: base.Add(2 * time.Minute), LeaseDuration: time.Hour, Policy: string(store.StaleJobPolicyRequeue),
	})
	if err != nil || requeueResult.RequeuedJobs != 1 || requeueResult.FailedJobs != 0 {
		t.Fatalf("RecoverStaleJobs requeue = %+v err=%v", requeueResult, err)
	}
	requeued, err := st.GetJob(ctx, offlineJob.ID)
	if err != nil || requeued.Status != model.JobQueued || requeued.AttemptCount != 1 || requeued.RunnerID != nil || requeued.StartedAt != nil {
		t.Fatalf("recovered requeued job = %+v err=%v", requeued, err)
	}
	if _, _, err := st.ResolveJobToken(ctx, offlineJob.ID, offlineToken, base.Add(3*time.Minute)); model.Code(err) != "invalid_job_token" {
		t.Fatalf("offline requeued token code = %q", model.Code(err))
	}

	// Online runner with an expired job lease/token is recovered as lease_expired.
	leaseJob, leaseToken := createRunning("lease", base.Add(4*time.Minute))
	if _, err := db.ExecContext(ctx, `UPDATE runners SET state = 'online', status = 'online' WHERE id = ?`, runner.ID); err != nil {
		t.Fatalf("mark runner online: %v", err)
	}
	oldStart := base.Add(4 * time.Minute).Add(-2 * time.Hour).Format(time.RFC3339Nano)
	if _, err := db.ExecContext(ctx, `UPDATE jobs SET started_at = ? WHERE id = ?`, oldStart, leaseJob.ID); err != nil {
		t.Fatalf("age job start: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE job_tokens SET expires_at = ? WHERE token_hash = ?`, base.Add(4*time.Minute).Format(time.RFC3339Nano), leaseToken); err != nil {
		t.Fatalf("expire job token: %v", err)
	}
	leaseResult, err := st.RecoverStaleJobs(ctx, store.RecoverStaleJobsParams{
		Now: base.Add(5 * time.Minute), LeaseDuration: 30 * time.Minute, Policy: string(store.StaleJobPolicyRequeue),
	})
	if err != nil || leaseResult.RequeuedJobs != 1 {
		t.Fatalf("lease recovery = %+v err=%v", leaseResult, err)
	}
	leaseRequeued, err := st.GetJob(ctx, leaseJob.ID)
	if err != nil || leaseRequeued.Status != model.JobQueued || leaseRequeued.AttemptCount != 1 {
		t.Fatalf("lease requeued job = %+v err=%v", leaseRequeued, err)
	}
	var canceledAudits, requeuedAudits, failedAudits int
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'job.canceled'`).Scan(&canceledAudits)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'job.requeued'`).Scan(&requeuedAudits)
	_ = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'job.failed'`).Scan(&failedAudits)
	if canceledAudits != 1 || requeuedAudits != 3 || failedAudits != 1 {
		t.Fatalf("job lifecycle audits canceled=%d requeued=%d failed=%d", canceledAudits, requeuedAudits, failedAudits)
	}
	var reason string
	if err := db.QueryRowContext(ctx, `SELECT json_extract(metadata_json, '$.reason') FROM audit_events WHERE action = 'job.requeued' ORDER BY id DESC LIMIT 1`).Scan(&reason); err != nil || reason != "lease_expired" {
		t.Fatalf("lease requeue audit reason = %q err=%v", reason, err)
	}
}
