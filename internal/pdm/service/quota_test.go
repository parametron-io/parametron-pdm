package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func int64Ptr(v int64) *int64 { return &v }

func setProjectQuota(t *testing.T, fx fixture, actor model.User, quota *int64) model.ProjectStorageUsage {
	t.Helper()
	usage, err := fx.service.UpdateProjectStorageQuota(context.Background(), actor, "project-a", quota, apiMeta())
	if err != nil {
		t.Fatalf("UpdateProjectStorageQuota: %v", err)
	}
	return usage
}

func TestStorageQuotaUploadTargetReservationConcurrencyAndUsage(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	usage := setProjectQuota(t, fx, fx.user, int64Ptr(10))
	if usage.StorageQuotaBytes == nil || *usage.StorageQuotaBytes != 10 || usage.UsedBytes != 0 || usage.ReservedBytes != 0 ||
		usage.RemainingBytes == nil || *usage.RemainingBytes != 10 {
		t.Fatalf("initial usage = %+v", usage)
	}
	// Config repo bootstrap content is exempt from project quota accounting.
	var usageAudit string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'project.quota_updated' ORDER BY id DESC LIMIT 1`).Scan(&usageAudit); err != nil {
		t.Fatalf("load quota update audit: %v", err)
	}
	if !strings.Contains(usageAudit, `"newStorageQuotaBytes":10`) || !strings.Contains(usageAudit, `"usedBytes":0`) {
		t.Fatalf("unexpected quota update audit: %s", usageAudit)
	}

	contentA := []byte("sixby!")
	digestA := uploadObject(t, fx, contentA)
	target, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digestA, int64(len(contentA)))
	if err != nil || target.UploadURL == "" {
		t.Fatalf("upload target A = %+v err=%v", target, err)
	}
	usage, err = fx.service.GetProjectStorageQuota(ctx, fx.user, "project-a")
	if err != nil || usage.UsedBytes != 0 || usage.ReservedBytes != int64(len(contentA)) || *usage.RemainingBytes != 10-int64(len(contentA)) {
		t.Fatalf("usage after reservation A = %+v err=%v", usage, err)
	}
	// Re-requesting the same reserved digest does not double reserve.
	if _, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digestA, int64(len(contentA))); err != nil {
		t.Fatalf("repeat upload target A: %v", err)
	}
	usage, _ = fx.service.GetProjectStorageQuota(ctx, fx.user, "project-a")
	if usage.ReservedBytes != int64(len(contentA)) {
		t.Fatalf("reserved bytes after repeat = %+v", usage)
	}

	contentB := []byte("five!")
	digestB := uploadObject(t, fx, contentB)
	_, err = fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digestB, int64(len(contentB)))
	if model.Code(err) != "quota_exceeded" {
		t.Fatalf("over-quota target code = %q err=%v", model.Code(err), err)
	}
	var quotaErr *model.Error
	if !errorsAs(err, &quotaErr) {
		t.Fatalf("expected quota domain error: %v", err)
	}
	if quotaErr.Details["limit_bytes"] != int64(10) || quotaErr.Details["used_bytes"] != int64(0) ||
		quotaErr.Details["reserved_bytes"] != int64(len(contentA)) ||
		quotaErr.Details["requested_bytes"] != int64(len(contentB)) ||
		quotaErr.Details["projected_bytes"] != int64(len(contentA)+len(contentB)) {
		t.Fatalf("quota error details = %+v", quotaErr.Details)
	}
	var rejectionAudit string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'project.quota_rejected' ORDER BY id DESC LIMIT 1`).Scan(&rejectionAudit); err != nil {
		t.Fatalf("load quota rejection audit: %v", err)
	}
	if !strings.Contains(rejectionAudit, `"limit_bytes":10`) || !strings.Contains(rejectionAudit, `"requested_bytes":5`) {
		t.Fatalf("unexpected quota rejection audit: %s", rejectionAudit)
	}

	// Zero quota rejects any positive new content but unlimited (null) allows it.
	zeroUsage := setProjectQuota(t, fx, fx.user, int64Ptr(0))
	if zeroUsage.StorageQuotaBytes == nil || *zeroUsage.StorageQuotaBytes != 0 || zeroUsage.UsedBytes != 0 ||
		zeroUsage.ReservedBytes != int64(len(contentA)) || zeroUsage.RemainingBytes == nil || *zeroUsage.RemainingBytes != -int64(len(contentA)) {
		t.Fatalf("zero quota usage = %+v", zeroUsage)
	}
	contentC := []byte("c")
	digestC := uploadObject(t, fx, contentC)
	if _, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digestC, 1); model.Code(err) != "quota_exceeded" {
		t.Fatalf("zero quota target code = %q err=%v", model.Code(err), err)
	}
	unlimited := setProjectQuota(t, fx, fx.user, nil)
	if unlimited.StorageQuotaBytes != nil || unlimited.RemainingBytes != nil {
		t.Fatalf("unlimited usage = %+v", unlimited)
	}
	if _, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digestC, 1); err != nil {
		t.Fatalf("unlimited target: %v", err)
	}

	// Concurrent reservations are serialized: exactly one of two 6-byte targets fits a 10-byte quota.
	fx2 := newFixture(t)
	repo2 := setupTaskRepo(t, fx2)
	setProjectQuota(t, fx2, fx2.user, int64Ptr(10))
	contentD1 := []byte("six-11")
	contentD2 := []byte("six-22")
	digestD1 := uploadObject(t, fx2, contentD1)
	digestD2 := uploadObject(t, fx2, contentD2)
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, digest := range []string{digestD1, digestD2} {
		wg.Add(1)
		go func(index int, sha string, size int64) {
			defer wg.Done()
			_, errs[index] = fx2.service.CreateUploadTarget(context.Background(), fx2.user, repo2.ID, sha, size)
		}(i, digest, 6)
	}
	wg.Wait()
	successes, quotaFailures := 0, 0
	for _, err := range errs {
		switch model.Code(err) {
		case "":
			successes++
		case "quota_exceeded":
			quotaFailures++
		default:
			t.Fatalf("unexpected concurrent error: %v", err)
		}
	}
	if successes != 1 || quotaFailures != 1 {
		t.Fatalf("concurrent results successes=%d quotaFailures=%d errs=%v", successes, quotaFailures, errs)
	}
	usage2, err := fx2.service.GetProjectStorageQuota(ctx, fx2.user, "project-a")
	if err != nil || usage2.ReservedBytes != 6 || usage2.UsedBytes != 0 {
		t.Fatalf("concurrent usage = %+v err=%v", usage2, err)
	}
	// Expired reservations stop counting and are removed by recovery.
	if _, err := fx2.db.ExecContext(ctx, `UPDATE storage_quota_reservations SET expires_at = ? WHERE project_id = (SELECT id FROM projects WHERE slug = 'project-a')`,
		time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("expire reservations: %v", err)
	}
	usage2, err = fx2.service.GetProjectStorageQuota(ctx, fx2.user, "project-a")
	if err != nil || usage2.ReservedBytes != 0 {
		t.Fatalf("usage after expiry = %+v err=%v", usage2, err)
	}
	if _, err := fx2.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC(), IntentStaleAfter: 5 * time.Minute, OrphanGrace: 24 * time.Hour,
	}); err != nil {
		t.Fatalf("RunRecovery: %v", err)
	}
	var remainingReservations int
	if err := fx2.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM storage_quota_reservations`).Scan(&remainingReservations); err != nil || remainingReservations != 0 {
		t.Fatalf("reservations after recovery = %d err=%v", remainingReservations, err)
	}
}

func TestStorageQuotaCheckinFinalizationDedupAndGCStability(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	setProjectQuota(t, fx, fx.user, int64Ptr(10))

	contentA := []byte("sixby!")
	digestA := uploadObject(t, fx, contentA)
	if _, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digestA, int64(len(contentA))); err != nil {
		t.Fatalf("upload target A: %v", err)
	}
	// Target reservation exists; checkout/checkin consumes it and converts to durable usage.
	checkout := mustCheckout(t, fx, fx.user, repo.ID, "docs/a.txt")
	result, err := fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: "quota-checkin-a",
		Changes: []model.CheckinChange{{Path: "docs/a.txt", Action: "add", SHA256: digestA}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("checkin A: %v", err)
	}
	mustRelease(t, fx, fx.user, repo.ID, checkout.LockGroupID)
	usage, err := fx.service.GetProjectStorageQuota(ctx, fx.user, "project-a")
	if err != nil || usage.UsedBytes != int64(len(contentA)) || usage.ReservedBytes != 0 || *usage.RemainingBytes != 10-int64(len(contentA)) {
		t.Fatalf("usage after checkin A = %+v err=%v", usage, err)
	}
	var reservationCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM storage_quota_reservations`).Scan(&reservationCount); err != nil || reservationCount != 0 {
		t.Fatalf("reservations after checkin = %d err=%v", reservationCount, err)
	}

	// A second distinct 5-byte file exceeds remaining quota; check-in fails before intent/commit.
	contentB := []byte("five!")
	digestB := uploadObject(t, fx, contentB)
	checkoutB := mustCheckout(t, fx, fx.user, repo.ID, "docs/b.txt")
	_, err = fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA: checkoutB.BaseCommitSHA, IdempotencyKey: "quota-checkin-b",
		Changes: []model.CheckinChange{{Path: "docs/b.txt", Action: "add", SHA256: digestB}},
	}, apiMeta())
	if model.Code(err) != "quota_exceeded" {
		t.Fatalf("over-quota checkin code = %q err=%v", model.Code(err), err)
	}
	mustRelease(t, fx, fx.user, repo.ID, checkoutB.LockGroupID)
	head, err := fx.service.GetBranch(ctx, fx.user, repo.ID, "main")
	if err != nil || head.HeadCommitSHA != result.CommitSHA {
		t.Fatalf("branch head changed after rejected checkin: %+v err=%v", head, err)
	}
	var intentCount, rejectedCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE idempotency_key = 'quota-checkin-b'`).Scan(&intentCount); err != nil || intentCount != 0 {
		t.Fatalf("rejected checkin intent count = %d err=%v", intentCount, err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'project.quota_rejected'`).Scan(&rejectedCount); err != nil || rejectedCount < 1 {
		t.Fatalf("quota rejection audit count = %d err=%v", rejectedCount, err)
	}

	// Same content digest in another project repository is one logical project reference.
	repo2, err := fx.service.CreateRepository(ctx, fx.user, "project-a", service.CreateRepositoryInput{Slug: "repo-b"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository repo-b: %v", err)
	}
	if _, err := fx.service.CreateUploadTarget(ctx, fx.user, repo2.ID, digestA, int64(len(contentA))); err != nil {
		t.Fatalf("reuse existing project content target: %v", err)
	}
	checkout2 := mustCheckout(t, fx, fx.user, repo2.ID, "docs/a.txt")
	if _, err := fx.service.Checkin(ctx, fx.user, repo2.ID, service.CheckinInput{
		BaseCommitSHA: checkout2.BaseCommitSHA, IdempotencyKey: "quota-checkin-repo-b",
		Changes: []model.CheckinChange{{Path: "docs/a.txt", Action: "add", SHA256: digestA}},
	}, apiMeta()); err != nil {
		t.Fatalf("checkin repo-b same content: %v", err)
	}
	mustRelease(t, fx, fx.user, repo2.ID, checkout2.LockGroupID)
	usage, _ = fx.service.GetProjectStorageQuota(ctx, fx.user, "project-a")
	if usage.UsedBytes != int64(len(contentA)) {
		t.Fatalf("logical project usage after duplicate repo reference = %+v", usage)
	}

	// Expired reservation + orphan GC do not corrupt usage; exact boundary check-in fits.
	contentC := []byte("four")
	digestC := uploadObject(t, fx, contentC)
	if _, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digestC, int64(len(contentC))); err != nil {
		t.Fatalf("target C: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `UPDATE storage_quota_reservations SET expires_at = ? WHERE sha256 = ?`,
		time.Now().UTC().Add(-time.Hour).Format(time.RFC3339Nano), digestC); err != nil {
		t.Fatalf("expire C reservation: %v", err)
	}
	usage, _ = fx.service.GetProjectStorageQuota(ctx, fx.user, "project-a")
	if usage.ReservedBytes != 0 || usage.UsedBytes != int64(len(contentA)) {
		t.Fatalf("usage with expired reservation = %+v", usage)
	}
	if _, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC(), IntentStaleAfter: 5 * time.Minute, OrphanGrace: 24 * time.Hour,
	}); err != nil {
		t.Fatalf("RunRecovery: %v", err)
	}
	checkoutC := mustCheckout(t, fx, fx.user, repo.ID, "docs/c.txt")
	if _, err := fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA: checkoutC.BaseCommitSHA, IdempotencyKey: "quota-checkin-c",
		Changes: []model.CheckinChange{{Path: "docs/c.txt", Action: "add", SHA256: digestC}},
	}, apiMeta()); err != nil {
		t.Fatalf("exact-boundary checkin C: %v", err)
	}
	mustRelease(t, fx, fx.user, repo.ID, checkoutC.LockGroupID)
	usage, _ = fx.service.GetProjectStorageQuota(ctx, fx.user, "project-a")
	if usage.UsedBytes != 10 || usage.ReservedBytes != 0 || usage.RemainingBytes == nil || *usage.RemainingBytes != 0 {
		t.Fatalf("exact boundary usage = %+v", usage)
	}
	// Shrinking below current usage is allowed for reads but blocks new content.
	shrunk := setProjectQuota(t, fx, fx.user, int64Ptr(4))
	if shrunk.UsedBytes != 10 || shrunk.RemainingBytes == nil || *shrunk.RemainingBytes != -6 {
		t.Fatalf("shrunk usage = %+v", shrunk)
	}
	contentD := []byte("d")
	digestD := uploadObject(t, fx, contentD)
	if _, err := fx.service.CreateUploadTarget(ctx, fx.user, repo.ID, digestD, 1); model.Code(err) != "quota_exceeded" {
		t.Fatalf("over-shrunk target code = %q", model.Code(err))
	}
	// Existing durable content remains re-usable even when over quota? It adds no new bytes,
	// but projected accounting stays above the new limit, so the boundary fails deterministically.
	if _, err := fx.service.GetRepository(ctx, fx.user, "project-a", "repo-a"); err != nil {
		t.Fatalf("existing repository must remain readable after quota shrink: %v", err)
	}
}

func TestStorageQuotaRunnerArtifactsAndRecordPackageCompletion(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	commit := seedRepoFiles(t, fx, repo.ID, "quota-job-seed", map[string][]byte{
		"prm.project.json": []byte(`{"version":"1.0"}`),
	})
	setProjectQuota(t, fx, fx.user, int64Ptr(100))
	runner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-quota", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		LicenseSlots: 1, Scope: "global",
	})
	job := createTestJob(t, fx, repo.ID, service.CreateJobInput{
		CommitSHA: commit, RequiredEngineVersion: "dev", RequiredAdapters: []string{"freecad"},
	})
	picked, err := fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked.Job == nil || picked.Job.ID != job.ID {
		t.Fatalf("PickJob = %+v err=%v", picked, err)
	}
	artifactContent := []byte(strings.Repeat("a", 20))
	artifactDigest := uploadObject(t, fx, artifactContent)
	if _, err := fx.service.CreateRunnerArtifactUploadTarget(ctx, job.ID, picked.Job.JobToken, artifactDigest, int64(len(artifactContent))); err != nil {
		t.Fatalf("artifact upload target: %v", err)
	}
	overDigest := uploadObject(t, fx, []byte(strings.Repeat("b", 95)))
	if _, err := fx.service.CreateRunnerArtifactUploadTarget(ctx, job.ID, picked.Job.JobToken, overDigest, 95); model.Code(err) != "quota_exceeded" {
		t.Fatalf("over-quota artifact target code = %q", model.Code(err))
	}
	completed, err := fx.service.CompleteRunnerJob(ctx, job.ID, picked.Job.JobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0,
		Artifacts: []service.JobCompletionArtifact{{
			Name: "products/Box/Box.step", ContentType: "model/step",
			SizeBytes: int64(len(artifactContent)), SHA256: artifactDigest,
		}},
	}, apiMeta())
	if err != nil || completed.Status != model.JobPassed {
		t.Fatalf("complete artifact job = %+v err=%v", completed, err)
	}
	usage, _ := fx.service.GetProjectStorageQuota(ctx, fx.user, "project-a")
	if usage.ReservedBytes != 0 || usage.UsedBytes <= 0 {
		t.Fatalf("usage after artifact completion = %+v", usage)
	}

	// Completion-time quota enforcement rejects oversized record package/artifact and
	// keeps the job running so the same job token can retry after quota adjustment.
	job2 := createTestJob(t, fx, repo.ID, service.CreateJobInput{CommitSHA: commit})
	picked2, err := fx.service.PickJob(ctx, runner.ID, "runner-token", apiMeta())
	if err != nil || picked2.Job == nil || picked2.Job.ID != job2.ID {
		t.Fatalf("PickJob 2 = %+v err=%v", picked2, err)
	}
	// Ensure current usage is close to quota so package completion exceeds it.
	usage, _ = fx.service.GetProjectStorageQuota(ctx, fx.user, "project-a")
	if _, err := fx.service.UpdateProjectStorageQuota(ctx, fx.user, "project-a", int64Ptr(usage.UsedBytes+1), apiMeta()); err != nil {
		t.Fatalf("narrow quota: %v", err)
	}
	packageFixture := buildIngestPackage(t, fx, []byte("small"))
	_, err = fx.service.CompleteRunnerJob(ctx, job2.ID, picked2.Job.JobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0, NormalizedRecord: json.RawMessage(packageFixture.manifest),
		Artifacts: []service.JobCompletionArtifact{{
			Name: "products/Box/Box.step", ContentType: "model/step",
			SizeBytes: int64(len(packageFixture.artifactContent)), SHA256: packageFixture.artifactSHA,
		}},
		RecordPackage: packageFixture.upload,
	}, apiMeta())
	if model.Code(err) != "quota_exceeded" {
		t.Fatalf("over-quota completion code = %q err=%v", model.Code(err), err)
	}
	running, err := fx.service.GetJob(ctx, fx.user, job2.ID)
	if err != nil || running.Status != model.JobRunning {
		t.Fatalf("job after quota rejection = %+v err=%v", running, err)
	}
	var packageRows int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_packages WHERE job_id = ?`, job2.ID).Scan(&packageRows); err != nil || packageRows != 0 {
		t.Fatalf("packages after quota rejection = %d err=%v", packageRows, err)
	}
	if _, err := fx.service.UpdateProjectStorageQuota(ctx, fx.user, "project-a", nil, apiMeta()); err != nil {
		t.Fatalf("unlimited quota: %v", err)
	}
	completed2, err := fx.service.CompleteRunnerJob(ctx, job2.ID, picked2.Job.JobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0, NormalizedRecord: json.RawMessage(packageFixture.manifest),
		Artifacts: []service.JobCompletionArtifact{{
			Name: "products/Box/Box.step", ContentType: "model/step",
			SizeBytes: int64(len(packageFixture.artifactContent)), SHA256: packageFixture.artifactSHA,
		}},
		RecordPackage: packageFixture.upload,
	}, apiMeta())
	if err != nil || completed2.Status != model.JobPassed || completed2.RecordPackageID == nil {
		t.Fatalf("retry completion after quota raise = %+v err=%v", completed2, err)
	}
	// Usage remains deterministic and reservations are cleared after acceptance.
	usage, _ = fx.service.GetProjectStorageQuota(ctx, fx.user, "project-a")
	if usage.ReservedBytes != 0 || usage.UsedBytes <= 0 {
		t.Fatalf("usage after package completion = %+v", usage)
	}
	var remainingReservations int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM storage_quota_reservations`).Scan(&remainingReservations); err != nil || remainingReservations != 0 {
		t.Fatalf("reservations after completion = %d err=%v", remainingReservations, err)
	}
}
