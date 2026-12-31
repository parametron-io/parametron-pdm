package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func TestRunnerCredentialMigrationRotationRevocationAndStrictEnrollment(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	commit := seedRepoFiles(t, fx, repo.ID, "seed-commit", map[string][]byte{
		"prm.project.json": []byte(`{"version":"1.0"}`),
	})

	// Legacy shared-token registration issues a per-runner credential once.
	runner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-1", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		LicenseSlots: 1, Scope: "global",
	})
	if !strings.HasPrefix(runner.RunnerToken, "pdp_runner_") || runner.Status != model.RunnerStatusOnline {
		t.Fatalf("legacy registration did not issue runner credential: %+v", runner)
	}
	rawCredential := runner.RunnerToken
	var storedHash, storedPrefix string
	if err := fx.db.QueryRowContext(ctx, `SELECT token_hash, token_prefix FROM runner_credentials WHERE runner_id = ?`, runner.ID).
		Scan(&storedHash, &storedPrefix); err != nil {
		t.Fatalf("load runner credential: %v", err)
	}
	if storedHash == rawCredential || storedHash != digestBytes([]byte(rawCredential)) || storedPrefix != rawCredential[:16] {
		t.Fatalf("credential not stored hashed: hash=%q prefix=%q", storedHash, storedPrefix)
	}
	// Both legacy shared token and new per-runner credential authenticate in hybrid mode.
	if beat, err := fx.service.HeartbeatRunner(ctx, runner.ID, "runner-token"); err != nil || beat.Status != model.RunnerStatusOnline {
		t.Fatalf("legacy heartbeat = %+v err=%v", beat, err)
	}
	if beat, err := fx.service.HeartbeatRunner(ctx, runner.ID, rawCredential); err != nil || beat.Status != model.RunnerStatusOnline {
		t.Fatalf("credential heartbeat = %+v err=%v", beat, err)
	}
	if _, err := fx.service.HeartbeatRunner(ctx, runner.ID, "wrong-token"); model.Code(err) != "forbidden" {
		t.Fatalf("wrong token heartbeat code = %q", model.Code(err))
	}

	// Disable legacy shared-token compatibility explicitly.
	if err := fx.service.ConfigureRunnerLifecycle(false, time.Minute, 5*time.Minute, 30*time.Minute, "requeue"); err != nil {
		t.Fatalf("ConfigureRunnerLifecycle strict: %v", err)
	}
	if _, err := fx.service.HeartbeatRunner(ctx, runner.ID, "runner-token"); model.Code(err) != "forbidden" {
		t.Fatalf("legacy token in strict mode code = %q", model.Code(err))
	}
	if _, err := fx.service.HeartbeatRunner(ctx, runner.ID, rawCredential); err != nil {
		t.Fatalf("per-runner heartbeat in strict mode: %v", err)
	}
	if _, err := fx.service.RegisterRunner(ctx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-1", OS: "linux", EngineVersion: "dev", LicenseSlots: 1, Scope: "global",
	}); model.Code(err) != "invalid_runner_token" {
		t.Fatalf("legacy register in strict mode code = %q", model.Code(err))
	}
	// Credential-auth registration validates name/scope and preserves the runner identity.
	if _, err := fx.service.RegisterRunner(ctx, rawCredential, service.RunnerRegistrationInput{
		Name: "runner-1", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		LicenseSlots: 1, Scope: "global",
	}); err != nil {
		t.Fatalf("credential register in strict mode: %v", err)
	}
	if _, err := fx.service.RegisterRunner(ctx, rawCredential, service.RunnerRegistrationInput{
		Name: "other-name", OS: "linux", EngineVersion: "dev", LicenseSlots: 1, Scope: "global",
	}); model.Code(err) != "runner_identity_mismatch" {
		t.Fatalf("name mismatch code = %q", model.Code(err))
	}
	if _, err := fx.service.RegisterRunner(ctx, rawCredential, service.RunnerRegistrationInput{
		Name: "runner-1", OS: "linux", EngineVersion: "dev", LicenseSlots: 1, Scope: "project:2",
	}); model.Code(err) != "runner_scope_mismatch" {
		t.Fatalf("scope mismatch code = %q", model.Code(err))
	}

	// Rotate credential: old token is revoked, new token works, metadata redacts token.
	rotation, err := fx.service.RotateRunnerCredential(ctx, fx.user, runner.ID, "rotated", apiMeta())
	if err != nil || !strings.HasPrefix(rotation.Token, "pdp_runner_") || rotation.Token == rawCredential ||
		rotation.Credential.ID == 0 || rotation.Credential.Label != "rotated" || rotation.TokenType != "Bearer" {
		t.Fatalf("RotateRunnerCredential = %+v err=%v", rotation, err)
	}
	if _, err := fx.service.HeartbeatRunner(ctx, runner.ID, rawCredential); model.Code(err) != "forbidden" {
		t.Fatalf("old rotated credential code = %q", model.Code(err))
	}
	if _, err := fx.service.HeartbeatRunner(ctx, runner.ID, rotation.Token); err != nil {
		t.Fatalf("new rotated credential heartbeat: %v", err)
	}
	credentials, err := fx.service.ListRunnerCredentials(ctx, fx.user, runner.ID)
	if err != nil || len(credentials) != 2 || credentials[0].RevokedAt == nil || credentials[1].RevokedAt != nil {
		t.Fatalf("ListRunnerCredentials = %+v err=%v", credentials, err)
	}
	// Non-admin runner administration is forbidden.
	alice := rbacUser(t, fx, "alice")
	for _, call := range []func() error{
		func() error { _, _, err := fx.service.ListRunners(ctx, alice, 10, 0); return err },
		func() error { _, err := fx.service.GetRunner(ctx, alice, runner.ID); return err },
		func() error {
			_, err := fx.service.RotateRunnerCredential(ctx, alice, runner.ID, "x", apiMeta())
			return err
		},
		func() error {
			_, err := fx.service.RevokeRunnerCredentials(ctx, alice, runner.ID, apiMeta())
			return err
		},
		func() error { _, err := fx.service.RevokeRunner(ctx, alice, runner.ID, apiMeta()); return err },
		func() error {
			_, err := fx.service.EnrollRunner(ctx, alice, service.RunnerEnrollmentInput{
				Name: "alice-runner", OS: "linux", EngineVersion: "dev", LicenseSlots: 1, Scope: "global",
			}, apiMeta())
			return err
		},
	} {
		if err := call(); model.Code(err) != "forbidden" {
			t.Fatalf("non-admin runner admin code = %q", model.Code(err))
		}
	}
	// Revoke active credentials; runner remains usable only by re-rotating.
	if count, err := fx.service.RevokeRunnerCredentials(ctx, fx.user, runner.ID, apiMeta()); err != nil || count != 1 {
		t.Fatalf("RevokeRunnerCredentials count=%d err=%v", count, err)
	}
	if _, err := fx.service.HeartbeatRunner(ctx, runner.ID, rotation.Token); model.Code(err) != "forbidden" {
		t.Fatalf("revoked credential heartbeat code = %q", model.Code(err))
	}
	secondRotation, err := fx.service.RotateRunnerCredential(ctx, fx.user, runner.ID, "second", apiMeta())
	if err != nil {
		t.Fatalf("second rotation: %v", err)
	}
	revokedRunner, err := fx.service.RevokeRunner(ctx, fx.user, runner.ID, apiMeta())
	if err != nil || revokedRunner.Status != model.RunnerStatusRevoked || revokedRunner.RevokedAt == nil {
		t.Fatalf("RevokeRunner = %+v err=%v", revokedRunner, err)
	}
	if _, err := fx.service.HeartbeatRunner(ctx, runner.ID, secondRotation.Token); model.Code(err) != "runner_revoked" {
		t.Fatalf("revoked runner heartbeat code = %q", model.Code(err))
	}
	if _, err := fx.service.RotateRunnerCredential(ctx, fx.user, runner.ID, "again", apiMeta()); model.Code(err) != "runner_revoked" {
		t.Fatalf("rotate revoked runner code = %q", model.Code(err))
	}

	// Strict-mode admin enrollment creates an offline runner + one-time credential.
	enrollment, err := fx.service.EnrollRunner(ctx, fx.user, service.RunnerEnrollmentInput{
		Name: "strict-runner", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		Capabilities: []string{"engine"}, LicenseSlots: 2, Scope: "global", Label: "strict",
	}, apiMeta())
	if err != nil || enrollment.Runner.Status != model.RunnerStatusOffline || !strings.HasPrefix(enrollment.Token, "pdp_runner_") ||
		enrollment.Credential.RunnerID != enrollment.Runner.ID || enrollment.TokenType != "Bearer" {
		t.Fatalf("EnrollRunner = %+v err=%v", enrollment, err)
	}
	if _, err := fx.service.EnrollRunner(ctx, fx.user, service.RunnerEnrollmentInput{
		Name: "strict-runner", OS: "linux", EngineVersion: "dev", LicenseSlots: 1, Scope: "global",
	}, apiMeta()); model.Code(err) != "runner_exists" {
		t.Fatalf("duplicate enrollment code = %q", model.Code(err))
	}
	if _, err := fx.service.PickJob(ctx, enrollment.Runner.ID, enrollment.Token, apiMeta()); model.Code(err) != "runner_not_online" {
		t.Fatalf("offline runner pick code = %q", model.Code(err))
	}
	registered, err := fx.service.RegisterRunner(ctx, enrollment.Token, service.RunnerRegistrationInput{
		Name: "strict-runner", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		Capabilities: []string{"engine"}, LicenseSlots: 2, Scope: "global",
	})
	if err != nil || registered.Status != model.RunnerStatusOnline || registered.RunnerToken != "" {
		t.Fatalf("strict credential registration = %+v err=%v", registered, err)
	}
	runners, total, err := fx.service.ListRunners(ctx, fx.user, 10, 0)
	if err != nil || total != 1 || len(runners) != 1 || runners[0].ID != enrollment.Runner.ID {
		t.Fatalf("ListRunners = %+v total=%d err=%v", runners, total, err)
	}
	revokedView, err := fx.service.GetRunner(ctx, fx.user, runner.ID)
	if err != nil || revokedView.ID != runner.ID || revokedView.Status != model.RunnerStatusRevoked {
		t.Fatalf("GetRunner(revoked) = %+v err=%v", revokedView, err)
	}
	// Picking a strict-enrolled job flow remains valid through credential auth.
	job := createTestJob(t, fx, repo.ID, service.CreateJobInput{CommitSHA: commit})
	picked, err := fx.service.PickJob(ctx, enrollment.Runner.ID, enrollment.Token, apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != job.ID || picked.Job.JobToken == "" {
		t.Fatalf("strict credential pick = %+v err=%v", picked, err)
	}
	if _, err := fx.service.CompleteRunnerJob(ctx, job.ID, picked.Job.JobToken, service.JobCompletionInput{Status: "passed", ExitCode: 0}, apiMeta()); err != nil {
		t.Fatalf("strict credential complete: %v", err)
	}

	// Audit events exist and never contain raw credential tokens or hashes.
	rows, err := fx.db.QueryContext(ctx, `SELECT action, COALESCE(metadata_json, '') FROM audit_events ORDER BY id ASC`)
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	defer rows.Close()
	secrets := []string{rawCredential, rotation.Token, secondRotation.Token, enrollment.Token, storedHash, digestBytes([]byte(rotation.Token))}
	seen := map[string]bool{}
	for rows.Next() {
		var action, metadata string
		if err := rows.Scan(&action, &metadata); err != nil {
			t.Fatalf("scan audit: %v", err)
		}
		seen[action] = true
		for _, secret := range secrets {
			if strings.Contains(metadata, secret) {
				t.Fatalf("audit action %s leaked runner credential material: %s", action, metadata)
			}
		}
	}
	for _, action := range []string{"runner.registered", "runner.updated", "runner.online", "runner.credential_issued",
		"runner.credential_rotated", "runner.credential_revoked", "runner.revoked"} {
		if !seen[action] {
			t.Fatalf("missing runner audit action %s (seen=%v)", action, seen)
		}
	}
}

func TestRunnerStaleRecoveryPoliciesAndJobCancelRetryRBAC(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	commit := seedRepoFiles(t, fx, repo.ID, "seed-commit", map[string][]byte{
		"prm.project.json": []byte(`{"version":"1.0"}`),
	})
	runner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-1", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		LicenseSlots: 1, Scope: "global",
	})
	if err := fx.service.ConfigureRunnerLifecycle(true, 60*time.Second, 120*time.Second, 30*time.Minute, "requeue"); err != nil {
		t.Fatalf("ConfigureRunnerLifecycle: %v", err)
	}
	now := time.Now().UTC()

	// Create and pick job, then make the runner stale (heartbeat 70s old).
	job := createTestJob(t, fx, repo.ID, service.CreateJobInput{CommitSHA: commit})
	picked, err := fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != job.ID {
		t.Fatalf("initial pick = %+v err=%v", picked, err)
	}
	oldJobToken := picked.Job.JobToken
	if _, err := fx.db.ExecContext(ctx, `UPDATE runners SET last_heartbeat_at = ?, state = 'online', status = 'online' WHERE id = ?`,
		now.Add(-70*time.Second).Format(time.RFC3339Nano), runner.ID); err != nil {
		t.Fatalf("age heartbeat: %v", err)
	}
	recovery, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: now, IntentStaleAfter: time.Hour, OrphanGrace: time.Hour,
	})
	if err != nil {
		t.Fatalf("RunRecovery stale: %v", err)
	}
	if recovery.RunnersMarkedStale != 1 || recovery.JobsRequeued != 1 || recovery.RunnersMarkedOffline != 0 || recovery.JobsFailed != 0 {
		t.Fatalf("stale requeue recovery = %+v", recovery)
	}
	requeued, err := fx.service.GetJob(ctx, fx.user, job.ID)
	if err != nil || requeued.Status != model.JobQueued || requeued.AttemptCount != 1 || requeued.RunnerID != nil {
		t.Fatalf("requeued job = %+v err=%v", requeued, err)
	}
	if _, err := fx.service.CompleteRunnerJob(ctx, job.ID, oldJobToken, service.JobCompletionInput{Status: "passed", ExitCode: 0}, apiMeta()); model.Code(err) != "invalid_job_token" {
		t.Fatalf("old token after stale recovery code = %q", model.Code(err))
	}
	if _, err := fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta()); model.Code(err) != "runner_not_online" {
		t.Fatalf("stale runner pick code = %q", model.Code(err))
	}
	// Heartbeat brings stale runner back online with audit; it can pick requeued job.
	if beat, err := fx.service.HeartbeatRunner(ctx, runner.ID, "runner-token"); err != nil || beat.Status != model.RunnerStatusOnline {
		t.Fatalf("heartbeat stale recovery = %+v err=%v", beat, err)
	}
	picked, err = fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != job.ID {
		t.Fatalf("pick requeued job = %+v err=%v", picked, err)
	}
	secondToken := picked.Job.JobToken

	// Offline runner with fail policy: running job fails with runner_offline.
	if err := fx.service.ConfigureRunnerLifecycle(true, 60*time.Second, 120*time.Second, 30*time.Minute, "fail"); err != nil {
		t.Fatalf("Configure fail policy: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `UPDATE runners SET last_heartbeat_at = ?, state = 'online', status = 'online' WHERE id = ?`,
		now.Add(-200*time.Second).Format(time.RFC3339Nano), runner.ID); err != nil {
		t.Fatalf("age heartbeat offline: %v", err)
	}
	recovery, err = fx.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: now, IntentStaleAfter: time.Hour, OrphanGrace: time.Hour,
	})
	if err != nil {
		t.Fatalf("RunRecovery offline fail: %v", err)
	}
	if recovery.RunnersMarkedOffline != 1 || recovery.JobsFailed != 1 || recovery.JobsRequeued != 0 {
		t.Fatalf("offline fail recovery = %+v", recovery)
	}
	failed, err := fx.service.GetJob(ctx, fx.user, job.ID)
	if err != nil || failed.Status != model.JobFailed || failed.Failure == nil || failed.Failure.Code != "runner_offline" {
		t.Fatalf("recovered failed job = %+v err=%v", failed, err)
	}
	if _, err := fx.service.CompleteRunnerJob(ctx, job.ID, secondToken, service.JobCompletionInput{Status: "passed", ExitCode: 0}, apiMeta()); model.Code(err) != "invalid_job_token" {
		t.Fatalf("token after fail recovery code = %q", model.Code(err))
	}

	// Lease expiry with online runner requeues running job even without stale state.
	if err := fx.service.ConfigureRunnerLifecycle(true, 60*time.Second, 120*time.Second, 10*time.Minute, "requeue"); err != nil {
		t.Fatalf("Configure lease requeue: %v", err)
	}
	leaseJob := createTestJob(t, fx, repo.ID, service.CreateJobInput{CommitSHA: commit})
	if beat, err := fx.service.HeartbeatRunner(ctx, runner.ID, "runner-token"); err != nil || beat.Status != model.RunnerStatusOnline {
		t.Fatalf("heartbeat before lease job = %+v err=%v", beat, err)
	}
	picked, err = fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != leaseJob.ID {
		t.Fatalf("pick lease job = %+v err=%v", picked, err)
	}
	if _, err := fx.db.ExecContext(ctx, `UPDATE jobs SET started_at = ? WHERE id = ?`,
		now.Add(-20*time.Minute).Format(time.RFC3339Nano), leaseJob.ID); err != nil {
		t.Fatalf("age job start: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `UPDATE job_tokens SET expires_at = ? WHERE job_id = ?`,
		now.Add(-time.Minute).Format(time.RFC3339Nano), leaseJob.ID); err != nil {
		t.Fatalf("expire job token: %v", err)
	}
	recovery, err = fx.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: now, IntentStaleAfter: time.Hour, OrphanGrace: time.Hour,
	})
	if err != nil || recovery.JobsRequeued != 1 || recovery.JobsFailed != 0 {
		t.Fatalf("lease recovery = %+v err=%v", recovery, err)
	}
	requeued, err = fx.service.GetJob(ctx, fx.user, leaseJob.ID)
	if err != nil || requeued.Status != model.JobQueued || requeued.AttemptCount != 1 {
		t.Fatalf("lease requeued job = %+v err=%v", requeued, err)
	}

	// Cancel/retry RBAC and state rules.
	mechanical := rbacUser(t, fx, "mechanical")
	if _, err := fx.service.ReplaceTeamMembers(ctx, fx.user, "project-a", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{mechanical.ID}}, apiMeta()); err != nil {
		t.Fatalf("assign mechanical: %v", err)
	}
	outsider := rbacUser(t, fx, "outsider")
	cancelJob := requeued
	// runner is online from earlier heartbeat; pick the lease-requeued job.
	picked, err = fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != cancelJob.ID {
		t.Fatalf("pick cancel job = %+v err=%v", picked, err)
	}
	cancelToken := picked.Job.JobToken
	if _, err := fx.service.CancelJob(ctx, mechanical, cancelJob.ID, "no", apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("mechanical cancel code = %q", model.Code(err))
	}
	if _, err := fx.service.CancelJob(ctx, outsider, cancelJob.ID, "no", apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("outsider cancel code = %q", model.Code(err))
	}
	canceled, err := fx.service.CancelJob(ctx, fx.user, cancelJob.ID, "operator request", apiMeta())
	if err != nil || canceled.Status != model.JobCanceled || canceled.FinishedAt == nil {
		t.Fatalf("CancelJob = %+v err=%v", canceled, err)
	}
	if _, err := fx.service.CompleteRunnerJob(ctx, cancelJob.ID, cancelToken, service.JobCompletionInput{Status: "passed", ExitCode: 0}, apiMeta()); model.Code(err) != "invalid_job_token" {
		t.Fatalf("canceled job token code = %q", model.Code(err))
	}
	if _, err := fx.service.CancelJob(ctx, fx.user, cancelJob.ID, "again", apiMeta()); model.Code(err) != "invalid_job_state" {
		t.Fatalf("double cancel code = %q", model.Code(err))
	}
	if _, err := fx.service.RetryJob(ctx, mechanical, cancelJob.ID, "retry", apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("mechanical retry code = %q", model.Code(err))
	}
	retried, err := fx.service.RetryJob(ctx, fx.user, cancelJob.ID, "operator retry", apiMeta())
	if err != nil || retried.Status != model.JobQueued || retried.AttemptCount != 2 || retried.RunnerID != nil {
		t.Fatalf("RetryJob = %+v err=%v", retried, err)
	}
	if _, err := fx.service.RetryJob(ctx, fx.user, cancelJob.ID, "again", apiMeta()); model.Code(err) != "invalid_job_state" {
		t.Fatalf("retry queued code = %q", model.Code(err))
	}
	// Cancel queued job then retry canceled again.
	canceledQueued, err := fx.service.CancelJob(ctx, fx.user, cancelJob.ID, "cancel queued", apiMeta())
	if err != nil || canceledQueued.Status != model.JobCanceled {
		t.Fatalf("cancel queued = %+v err=%v", canceledQueued, err)
	}
	retried, err = fx.service.RetryJob(ctx, fx.user, cancelJob.ID, "retry canceled", apiMeta())
	if err != nil || retried.Status != model.JobQueued || retried.AttemptCount != 3 {
		t.Fatalf("retry canceled again = %+v err=%v", retried, err)
	}
	// Failed job can be retried; passed job cannot.
	picked, err = fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != cancelJob.ID {
		t.Fatalf("pick retried job = %+v err=%v", picked, err)
	}
	if _, err := fx.service.CompleteRunnerJob(ctx, cancelJob.ID, picked.Job.JobToken, service.JobCompletionInput{
		Status: "failed", ExitCode: 1, Failure: &model.JobFailure{Code: "engine_exit_nonzero", Message: "failed"},
	}, apiMeta()); err != nil {
		t.Fatalf("complete failed job: %v", err)
	}
	retriedFailed, err := fx.service.RetryJob(ctx, fx.user, cancelJob.ID, "retry failed", apiMeta())
	if err != nil || retriedFailed.Status != model.JobQueued || retriedFailed.AttemptCount != 4 || retriedFailed.Failure != nil {
		t.Fatalf("retry failed job = %+v err=%v", retriedFailed, err)
	}
	picked, err = fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != cancelJob.ID {
		t.Fatalf("pick passed job = %+v err=%v", picked, err)
	}
	if _, err := fx.service.CompleteRunnerJob(ctx, cancelJob.ID, picked.Job.JobToken, service.JobCompletionInput{Status: "passed", ExitCode: 0}, apiMeta()); err != nil {
		t.Fatalf("complete passed job: %v", err)
	}
	if _, err := fx.service.RetryJob(ctx, fx.user, cancelJob.ID, "retry passed", apiMeta()); model.Code(err) != "invalid_job_state" {
		t.Fatalf("retry passed code = %q", model.Code(err))
	}

	var staleAudits, offlineAudits, onlineAudits, requeuedAudits, failedAudits, canceledAudits int
	for action, target := range map[string]*int{
		"runner.stale": &staleAudits, "runner.offline": &offlineAudits, "runner.online": &onlineAudits,
		"job.requeued": &requeuedAudits, "job.failed": &failedAudits, "job.canceled": &canceledAudits,
	} {
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(target); err != nil {
			t.Fatalf("count %s: %v", action, err)
		}
	}
	if staleAudits == 0 || offlineAudits == 0 || onlineAudits == 0 || requeuedAudits < 3 || failedAudits == 0 || canceledAudits != 2 {
		t.Fatalf("audit counts stale=%d offline=%d online=%d requeued=%d failed=%d canceled=%d",
			staleAudits, offlineAudits, onlineAudits, requeuedAudits, failedAudits, canceledAudits)
	}
}
