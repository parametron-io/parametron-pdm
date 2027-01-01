package backup_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

type richFixture struct {
	dataDir    string
	db         *storage.DB
	svc        *service.Service
	objects    *objstore.Local
	owner      model.User
	project    model.Project
	repo       model.Repository
	forkRepo   model.Repository
	commit     string
	job        model.Job
	artifact   model.Artifact
	attachment model.WorkItemAttachment
	runnerID   int64
	recordDir  string
}

func backupMeta() service.RequestMeta {
	return service.RequestMeta{Origin: audit.OriginAPI, IPAddress: "127.0.0.1"}
}

func uploadBackupObject(t *testing.T, objects *objstore.Local, content []byte) string {
	t.Helper()
	sum := sha256.Sum256(content)
	digest := hex.EncodeToString(sum[:])
	if _, err := objects.Put(context.Background(), digest, bytes.NewReader(content)); err != nil {
		t.Fatalf("put object: %v", err)
	}
	return digest
}

func newRichFixture(t *testing.T) *richFixture {
	t.Helper()
	ctx := context.Background()
	dataDir := t.TempDir()
	presignKey, err := objstore.LoadOrCreateKey(filepath.Join(dataDir, "presign.key"))
	if err != nil {
		t.Fatalf("presign key: %v", err)
	}
	notificationKey, err := objstore.LoadOrCreateKey(filepath.Join(dataDir, "notification.key"))
	if err != nil {
		t.Fatalf("notification key: %v", err)
	}
	db, err := storage.Open(filepath.Join(dataDir, "pdm.db"))
	if err != nil {
		t.Fatalf("storage.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	st := store.New(db)
	owner, err := st.EnsureBootstrapUser(ctx, "admin", "admin@parametron.local")
	if err != nil {
		t.Fatalf("bootstrap user: %v", err)
	}
	objects := objstore.NewLocal(filepath.Join(dataDir, "objects"))
	svc := service.NewWithNotificationKey(st, filepath.Join(dataDir, "git"), objects,
		objstore.NewPresigner(presignKey, objstore.DefaultPresignTTL), notificationKey)

	project, err := svc.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "project-a", Name: "Project A"}, backupMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	repo, err := svc.CreateRepository(ctx, owner, "project-a", service.CreateRepositoryInput{Slug: "repo-a"}, backupMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	// Seed commit through checkout/check-in creates git commit + lfs_objects.
	seedContent := []byte("seed-file-content\n")
	seedDigest := uploadBackupObject(t, objects, seedContent)
	checkout, err := svc.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Paths: []string{"prm.project.json"}}, backupMeta())
	if err != nil {
		t.Fatalf("Checkout: %v", err)
	}
	checkin, err := svc.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		IdempotencyKey: "backup-seed", BaseCommitSHA: checkout.BaseCommitSHA,
		Changes: []model.CheckinChange{{Path: "prm.project.json", Action: "add", SHA256: seedDigest}},
	}, backupMeta())
	if err != nil {
		t.Fatalf("Checkin: %v", err)
	}
	if _, err := svc.ReleaseLockGroup(ctx, owner, repo.ID, checkout.LockGroupID, backupMeta()); err != nil {
		t.Fatalf("ReleaseLockGroup: %v", err)
	}
	issue, err := svc.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "Backup state issue", Labels: []string{"bug"},
		Fields: map[string]json.RawMessage{"priority": json.RawMessage(`"high"`)},
	}, backupMeta())
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	attachmentContent := []byte("issue-attachment-content\n")
	attachmentDigest := uploadBackupObject(t, objects, attachmentContent)
	attachment, err := svc.CreateWorkItemAttachment(ctx, owner, repo.ID, issue.Number, service.AddWorkItemAttachmentInput{
		Path: "attachments/spec.txt", ContentType: "text/plain; charset=utf-8",
		SHA256: attachmentDigest, SizeBytes: int64(len(attachmentContent)),
	}, backupMeta())
	if err != nil {
		t.Fatalf("CreateWorkItemAttachment: %v", err)
	}
	quota := int64(10 * 1024 * 1024)
	if _, err := svc.UpdateProjectStorageQuota(ctx, owner, "project-a", &quota, backupMeta()); err != nil {
		t.Fatalf("UpdateProjectStorageQuota: %v", err)
	}
	runner, err := svc.RegisterRunner(ctx, "runner-token", service.RunnerRegistrationInput{
		Name: "runner-backup", OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		Capabilities: []string{"engine"}, LicenseSlots: 1, Scope: "global",
	})
	if err != nil {
		t.Fatalf("RegisterRunner: %v", err)
	}
	job, err := svc.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{
		CommitSHA: checkin.CommitSHA, RequiredEngineVersion: "dev", RequiredAdapters: []string{"freecad"},
	}, backupMeta())
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	picked, err := svc.PickJob(ctx, runner.ID, "runner-token", backupMeta())
	if err != nil || picked.Job == nil {
		t.Fatalf("PickJob = %+v err=%v", picked, err)
	}
	artifactContent := []byte("artifact-output\n")
	artifactDigest := uploadBackupObject(t, objects, artifactContent)
	completed, err := svc.CompleteRunnerJob(ctx, job.ID, picked.Job.JobToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0,
		Artifacts: []service.JobCompletionArtifact{{
			Name: "out/result.txt", ContentType: "text/plain; charset=utf-8",
			SizeBytes: int64(len(artifactContent)), SHA256: artifactDigest,
		}},
	}, backupMeta())
	if err != nil || completed.Status != model.JobPassed || len(completed.Artifacts) != 1 {
		t.Fatalf("CompleteRunnerJob = %+v err=%v", completed, err)
	}
	artifact := completed.Artifacts[0]

	// Record package/normalized record/raw evidence/artifact file/link rows with object references.
	now := time.Now().UTC().Format(time.RFC3339Nano)
	manifestJSON := []byte(`{"schemaVersion":"1.0","packageKey":"backup-test"}`)
	manifestDigest := uploadBackupObject(t, objects, manifestJSON)
	payloadJSON := []byte(`{"record":"backup-test"}`)
	payloadDigest := uploadBackupObject(t, objects, payloadJSON)
	rawJSON := []byte(`{"raw":"backup-evidence"}`)
	rawDigest := uploadBackupObject(t, objects, rawJSON)
	artifactFileJSON := []byte(`{"artifact":"file"}`)
	artifactFileDigest := uploadBackupObject(t, objects, artifactFileJSON)
	res, err := db.ExecContext(ctx, `INSERT INTO record_packages
		(project_id, repo_id, commit_sha, job_id, runner_id, schema_version, layout_version, package_key,
		 manifest_sha256, manifest_json, ownership_json, record_count, raw_evidence_count, artifact_file_count, created_at)
		VALUES (?, ?, ?, ?, ?, '1.0', '1.0', 'backup-test', ?, ?, '{}', 1, 1, 1, ?)`,
		project.ID, repo.ID, checkin.CommitSHA, job.ID, runner.ID, manifestDigest, string(manifestJSON), now)
	if err != nil {
		t.Fatalf("insert record package: %v", err)
	}
	packageID, _ := res.LastInsertId()
	res, err = db.ExecContext(ctx, `INSERT INTO normalized_records
		(package_id, project_id, repo_id, commit_sha, job_id, sequence, family, outcome_key, record_key,
		 identity_id, identity_algorithm, contract_path, payload_json, payload_sha256, created_at)
		VALUES (?, ?, ?, ?, ?, 0, 'execution', '', 'record-1', 'identity-1', 'sha256', 'records/record-1.json', ?, ?, ?)`,
		packageID, project.ID, repo.ID, checkin.CommitSHA, job.ID, string(payloadJSON), payloadDigest, now)
	if err != nil {
		t.Fatalf("insert normalized record: %v", err)
	}
	recordID, _ := res.LastInsertId()
	if _, err := db.ExecContext(ctx, `INSERT INTO normalized_record_inputs (record_id, sequence, kind, identity, digest_sha256) VALUES (?, 0, 'input', 'in-1', ?)`, recordID, artifactDigest); err != nil {
		t.Fatalf("insert record input: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO normalized_record_artifact_links (record_id, artifact_id, created_at) VALUES (?, ?, ?)`, recordID, artifact.ID, now); err != nil {
		t.Fatalf("insert artifact link: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO record_package_raw_evidence
		(package_id, project_id, repo_id, commit_sha, job_id, contract_path, outcome_key, sha256, size_bytes, created_at)
		VALUES (?, ?, ?, ?, ?, 'raw/prm.observed.json', '', ?, ?, ?)`,
		packageID, project.ID, repo.ID, checkin.CommitSHA, job.ID, rawDigest, len(rawJSON), now); err != nil {
		t.Fatalf("insert raw evidence: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO record_package_artifact_files (package_id, contract_path, sha256, size_bytes, created_at)
		VALUES (?, 'artifacts/Box.json', ?, ?, ?)`, packageID, artifactFileDigest, len(artifactFileJSON), now); err != nil {
		t.Fatalf("insert artifact file: %v", err)
	}

	// Webhook endpoint (encrypted config/secret) and pending notification outbox/delivery.
	if _, err := svc.CreateWebhookEndpoint(ctx, owner, "project-a", service.CreateWebhookEndpointInput{
		Slug: "backup-hook", TargetType: "webhook", Secret: "backup-secret-value",
		Config: map[string]any{"url": "https://hooks.example.test/backup"},
	}, backupMeta()); err != nil {
		t.Fatalf("CreateWebhookEndpoint: %v", err)
	}
	if err := svc.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID, EventType: "issue.opened",
		TargetType: "work_item", TargetID: "1", WorkItemNumber: 1,
		Summary: "opened issue #1", Diff: map[string]any{"state": "open"},
	}, time.Now().UTC()); err != nil {
		t.Fatalf("EnqueueNotificationEvent: %v", err)
	}
	var outboxID, endpointID int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM notification_outbox ORDER BY id DESC LIMIT 1`).Scan(&outboxID); err != nil {
		t.Fatalf("outbox id: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT id FROM webhook_endpoints WHERE slug = 'backup-hook'`).Scan(&endpointID); err != nil {
		t.Fatalf("endpoint id: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO notification_deliveries
		(project_id, outbox_id, endpoint_id, event_type, rule_name, payload_json, status, attempt_count, next_attempt_at, last_error, created_at, updated_at)
		VALUES (?, ?, ?, 'issue.opened', 'issue-updates', '{"summary":"pending"}', 'pending', 0, ?, '', ?, ?)`,
		project.ID, outboxID, endpointID, now, now, now); err != nil {
		t.Fatalf("insert notification delivery: %v", err)
	}

	// Fork into a second project and create a sync plan.
	if _, err := svc.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "customer", Name: "Customer"}, backupMeta()); err != nil {
		t.Fatalf("CreateProject customer: %v", err)
	}
	forkRepo, err := svc.ForkRepository(ctx, owner, repo.ID, service.ForkRepositoryInput{Project: "customer", Slug: "repo-fork"}, backupMeta())
	if err != nil {
		t.Fatalf("ForkRepository: %v", err)
	}
	if _, err := svc.PreviewRepoSync(ctx, owner, forkRepo.ID, service.SyncPreviewInput{}, backupMeta()); err != nil {
		t.Fatalf("PreviewRepoSync: %v", err)
	}

	return &richFixture{
		dataDir: dataDir, db: db, svc: svc, objects: objects, owner: owner,
		project: project, repo: repo, forkRepo: forkRepo, commit: checkin.CommitSHA,
		job: completed, artifact: artifact, attachment: attachment, runnerID: runner.ID,
	}
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !entry.Type().IsRegular() {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatalf("copyTree: %v", err)
	}
}

func queryTableCounts(t *testing.T, db *storage.DB) map[string]int64 {
	t.Helper()
	ctx := context.Background()
	rows, err := db.QueryContext(ctx, `SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%' ORDER BY name`)
	if err != nil {
		t.Fatalf("list tables: %v", err)
	}
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatalf("scan table: %v", err)
		}
		names = append(names, name)
	}
	rows.Close()
	counts := map[string]int64{}
	for _, name := range names {
		var count int64
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM "`+strings.ReplaceAll(name, `"`, `""`)+`"`).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", name, err)
		}
		counts[name] = count
	}
	return counts
}

func TestBackupRestoreRoundTripDeterministicAndFullPhase3State(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	backupDir1 := filepath.Join(t.TempDir(), "backup1")
	backupDir2 := filepath.Join(t.TempDir(), "backup2")
	first, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: backupDir1, Now: time.Date(2026, 12, 27, 14, 0, 0, 0, time.UTC)})
	if err != nil {
		t.Fatalf("Create backup1: %v", err)
	}
	second, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: backupDir2, Now: time.Date(2026, 12, 27, 14, 1, 0, 0, time.UTC)})
	if err != nil {
		t.Fatalf("Create backup2: %v", err)
	}
	manifest1, _ := os.ReadFile(filepath.Join(backupDir1, backup.ManifestFile))
	manifest2, _ := os.ReadFile(filepath.Join(backupDir2, backup.ManifestFile))
	if !bytes.Equal(manifest1, manifest2) || first.Manifest.InventoryHash != second.Manifest.InventoryHash {
		t.Fatalf("backup manifest is not deterministic across repeated backups")
	}
	if first.Manifest.Format != backup.FormatName || first.Manifest.FormatVersion != backup.FormatVersion ||
		len(first.Manifest.Objects) < 5 || len(first.Manifest.Repositories) != 4 || len(first.Manifest.Keys) != 2 {
		t.Fatalf("unexpected manifest summary: objects=%d repos=%d keys=%d format=%s/%s",
			len(first.Manifest.Objects), len(first.Manifest.Repositories), len(first.Manifest.Keys), first.Manifest.Format, first.Manifest.FormatVersion)
	}
	// Backup receipt audit sidecar next to backup (source data dir untouched by backup).
	sidecar, err := os.ReadFile(backupDir1 + ".audit.jsonl")
	if err != nil || !strings.Contains(string(sidecar), `"action":"backup.created"`) || !strings.Contains(string(sidecar), first.Manifest.InventoryHash) {
		t.Fatalf("backup audit sidecar = %q err=%v", sidecar, err)
	}
	verified, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir1})
	if err != nil || !verified.Valid || verified.Manifest.InventoryHash != first.Manifest.InventoryHash {
		t.Fatalf("Verify = %+v err=%v", verified, err)
	}

	sourceCounts := queryTableCounts(t, fx.db)
	restoreDir := filepath.Join(t.TempDir(), "restored-data")
	result, err := backup.Restore(ctx, backup.RestoreOptions{
		BackupDir: backupDir1, DataDir: restoreDir, Now: time.Date(2026, 12, 27, 14, 2, 0, 0, time.UTC),
	})
	if err != nil || result.DataDir != restoreDir || result.Forced || result.Manifest.InventoryHash != first.Manifest.InventoryHash {
		t.Fatalf("Restore = %+v err=%v", result, err)
	}
	for _, rel := range []string{"pdm.db", "notification.key", "presign.key", "git", "objects"} {
		if _, err := os.Stat(filepath.Join(restoreDir, rel)); err != nil {
			t.Fatalf("restored path %s missing: %v", rel, err)
		}
	}
	restoredDB, err := storage.Open(filepath.Join(restoreDir, "pdm.db"))
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer restoredDB.Close()
	restoredCounts := queryTableCounts(t, restoredDB)
	for table, count := range sourceCounts {
		if table == "audit_events" {
			continue
		}
		if restoredCounts[table] != count {
			t.Fatalf("restored table %s count=%d want %d", table, restoredCounts[table], count)
		}
	}
	if restoredCounts["audit_events"] != sourceCounts["audit_events"]+1 {
		t.Fatalf("audit_events count after restore = %d want %d", restoredCounts["audit_events"], sourceCounts["audit_events"]+1)
	}
	for _, table := range []string{"record_packages", "normalized_records", "record_package_raw_evidence", "record_package_artifact_files", "normalized_record_artifact_links", "webhook_endpoints", "notification_outbox", "notification_deliveries", "repo_sync_plans", "jobs", "artifacts", "work_item_attachments"} {
		if restoredCounts[table] == 0 {
			t.Fatalf("restored phase3 table %s is unexpectedly empty", table)
		}
	}
	var restoreAudit int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'restore.completed'`).Scan(&restoreAudit); err != nil || restoreAudit != 1 {
		t.Fatalf("restore.completed audit count = %d err=%v", restoreAudit, err)
	}
	// Restored object content + git refs/fsck + service decrypt of endpoint config.
	restoredObjects := objstore.NewLocal(filepath.Join(restoreDir, "objects"))
	data, err := restoredObjects.Read(ctx, fx.artifact.SHA256)
	if err != nil || string(data) != "artifact-output\n" {
		t.Fatalf("restored artifact object = %q err=%v", data, err)
	}
	if _, err := restoredObjects.Read(ctx, digestBytesTest([]byte("seed-file-content\n"))); err != nil {
		t.Fatalf("restored seed object missing: %v", err)
	}
	restoredAttachmentContent, err := restoredObjects.Read(ctx, fx.attachment.SHA256)
	if err != nil || string(restoredAttachmentContent) != "issue-attachment-content\n" {
		t.Fatalf("restored attachment object = %q err=%v", restoredAttachmentContent, err)
	}
	var restoredAttachmentPath, restoredAttachmentSHA string
	var restoredAttachmentSize int64
	if err := restoredDB.QueryRowContext(ctx, `SELECT path, sha256, size_bytes FROM work_item_attachments WHERE id = ?`, fx.attachment.ID).
		Scan(&restoredAttachmentPath, &restoredAttachmentSHA, &restoredAttachmentSize); err != nil ||
		restoredAttachmentPath != fx.attachment.Path || restoredAttachmentSHA != fx.attachment.SHA256 || restoredAttachmentSize != fx.attachment.SizeBytes {
		t.Fatalf("restored attachment row = %q %q %d err=%v", restoredAttachmentPath, restoredAttachmentSHA, restoredAttachmentSize, err)
	}
	for _, repo := range first.Manifest.Repositories {
		repoDir := filepath.Join(restoreDir, filepath.FromSlash(repo.Path))
		if err := gitstore.FSCK(ctx, repoDir); err != nil {
			t.Fatalf("restored git fsck repo %d: %v", repo.ID, err)
		}
	}
	head, exists, err := gitstore.Head(ctx, filepath.Join(restoreDir, "git", "2.git"), "main")
	if err != nil || !exists || head != fx.commit {
		t.Fatalf("restored repo head = %q exists=%v err=%v want=%q", head, exists, err, fx.commit)
	}
	restoredNotificationKey, err := objstore.LoadOrCreateKey(filepath.Join(restoreDir, "notification.key"))
	if err != nil {
		t.Fatalf("load restored notification key: %v", err)
	}
	restoredService := service.NewWithNotificationKey(store.New(restoredDB), filepath.Join(restoreDir, "git"), restoredObjects,
		objstore.NewPresigner(restoredNotificationKey, objstore.DefaultPresignTTL), restoredNotificationKey)
	endpoint, err := restoredService.GetWebhookEndpoint(ctx, fx.owner, "project-a", "backup-hook")
	if err != nil || endpoint.Config["url"] != "https://hooks.example.test/backup" || !endpoint.HasSecret {
		t.Fatalf("restored endpoint = %+v err=%v", endpoint, err)
	}
	if _, err := os.Stat(result.AuditLog); err != nil {
		t.Fatalf("restore audit sidecar missing: %v", err)
	}
}

func digestBytesTest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func TestBackupRestorePreservesReviewRequestDismissals(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	carol, err := fx.svc.CreateUser(ctx, fx.owner, service.CreateUserInput{
		Username: "review-carol", Email: "review-carol@example.test", Password: "correct-horse-battery",
	}, backupMeta())
	if err != nil {
		t.Fatalf("CreateUser carol: %v", err)
	}
	if _, err := fx.svc.ReplaceTeamMembers(ctx, fx.owner, "project-a", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}}, backupMeta()); err != nil {
		t.Fatalf("assign carol managers: %v", err)
	}
	if _, err := fx.svc.CreateBranch(ctx, fx.owner, fx.repo.ID, service.CreateBranchInput{Name: "review-feature", StartPoint: "main"}, backupMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	uploadAndCommit := func(base, key, path string, content []byte) string {
		digest := uploadBackupObject(t, fx.objects, content)
		checkout, checkoutErr := fx.svc.Checkout(ctx, fx.owner, fx.repo.ID, service.CheckoutInput{Branch: "review-feature", Paths: []string{path}}, backupMeta())
		if checkoutErr != nil {
			t.Fatalf("Checkout %s: %v", key, checkoutErr)
		}
		result, checkinErr := fx.svc.Checkin(ctx, fx.owner, fx.repo.ID, service.CheckinInput{
			Branch: "review-feature", BaseCommitSHA: base, IdempotencyKey: key,
			Changes: []model.CheckinChange{{Path: path, Action: "add", SHA256: digest}},
		}, backupMeta())
		if checkinErr != nil {
			t.Fatalf("Checkin %s: %v", key, checkinErr)
		}
		if _, releaseErr := fx.svc.ReleaseLockGroup(ctx, fx.owner, fx.repo.ID, checkout.LockGroupID, backupMeta()); releaseErr != nil {
			t.Fatalf("ReleaseLockGroup %s: %v", key, releaseErr)
		}
		return result.CommitSHA
	}
	head1 := uploadAndCommit(fx.commit, "backup-review-1", "docs/review-1.txt", []byte("one\n"))
	pr, err := fx.svc.CreatePullRequest(ctx, fx.owner, fx.repo.ID, service.CreatePullRequestInput{
		Title: "Backup review PR", SourceBranch: "review-feature", TargetBranch: "main",
	}, backupMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	review, err := fx.svc.AddPullRequestReview(ctx, carol, fx.repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, backupMeta())
	if err != nil {
		t.Fatalf("AddPullRequestReview changes_requested: %v", err)
	}
	head2 := uploadAndCommit(head1, "backup-review-2", "docs/review-2.txt", []byte("two\n"))
	result, err := fx.svc.RequestPullRequestReview(ctx, fx.owner, fx.repo.ID, pr.Number, backupMeta())
	if err != nil || result.DismissedCount != 1 || result.DismissedReviewIDs[0] != review.ID || result.SourceHead != head2 {
		t.Fatalf("RequestPullRequestReview = %+v err=%v", result, err)
	}
	sourceCounts := queryTableCounts(t, fx.db)
	if sourceCounts["work_item_review_requests"] != 1 || sourceCounts["work_item_review_request_dismissals"] != 1 || sourceCounts["work_item_reviews"] != 1 {
		t.Fatalf("source review request counts = %+v", sourceCounts)
	}
	backupDir := filepath.Join(t.TempDir(), "review-backup")
	if _, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: backupDir}); err != nil {
		t.Fatalf("backup.Create: %v", err)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("backup.Verify: %v", err)
	}
	restoreDir := filepath.Join(t.TempDir(), "review-restore")
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: restoreDir}); err != nil {
		t.Fatalf("backup.Restore: %v", err)
	}
	restoredDB, err := storage.Open(filepath.Join(restoreDir, "pdm.db"))
	if err != nil {
		t.Fatalf("open restored DB: %v", err)
	}
	defer restoredDB.Close()
	restoredCounts := queryTableCounts(t, restoredDB)
	for table, count := range sourceCounts {
		if table == "audit_events" {
			continue
		}
		if restoredCounts[table] != count {
			t.Fatalf("restored table %s count=%d want %d", table, restoredCounts[table], count)
		}
	}
	var auditCount int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'pr.review_requested'`).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("restored pr.review_requested audit count=%d err=%v", auditCount, err)
	}
}

func TestBackupRestorePreservesMergeIntents(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	var workItemID int64
	var number int
	if err := fx.db.QueryRowContext(ctx, `SELECT id, number FROM work_items WHERE repo_id = ? ORDER BY id LIMIT 1`, fx.repo.ID).Scan(&workItemID, &number); err != nil {
		t.Fatalf("load work item: %v", err)
	}
	st := store.New(fx.db)
	mergedAt := time.Date(2026, 12, 28, 13, 0, 0, 0, time.UTC)
	intent, err := st.CreateMergeIntent(ctx, store.CreateMergeIntentParams{
		RepoID: fx.repo.ID, WorkItemID: workItemID, WorkItemNumber: number,
		SourceBranch: "feature", TargetBranch: "main",
		SourceHeadSHA: strings.Repeat("a", 40), TargetHeadSHA: strings.Repeat("b", 40),
		BaseHeadSHA: strings.Repeat("c", 40), MergeCommitSHA: strings.Repeat("d", 40),
		MergeType: "three_way", NeedsRefUpdate: true,
		ObjectsJSON:         `[{"SHA256":"` + strings.Repeat("e", 64) + `","SizeBytes":4}]`,
		WorkflowOutcomeJSON: `{"ChangedFields":["card_status"],"Fields":{"card_status":"\"done\""},"Events":[]}`,
		ActorID:             fx.owner.ID, Origin: string(audit.OriginAPI), IPAddress: "127.0.0.1",
		MergedAt: mergedAt.Format(time.RFC3339Nano), Now: mergedAt,
	})
	if err != nil {
		t.Fatalf("CreateMergeIntent: %v", err)
	}
	backupDir := filepath.Join(t.TempDir(), "merge-intent-backup")
	if _, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: backupDir}); err != nil {
		t.Fatalf("backup.Create: %v", err)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("backup.Verify: %v", err)
	}
	restoreDir := filepath.Join(t.TempDir(), "merge-intent-restore")
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: restoreDir}); err != nil {
		t.Fatalf("backup.Restore: %v", err)
	}
	restoredDB, err := storage.Open(filepath.Join(restoreDir, "pdm.db"))
	if err != nil {
		t.Fatalf("open restored DB: %v", err)
	}
	defer restoredDB.Close()
	restoredIntent, err := store.New(restoredDB).GetMergeIntentByID(ctx, intent.ID)
	if err != nil {
		t.Fatalf("restored merge intent: %v", err)
	}
	if restoredIntent.Status != "prepared" || restoredIntent.MergeCommitSHA != intent.MergeCommitSHA ||
		restoredIntent.WorkflowOutcomeJSON != intent.WorkflowOutcomeJSON || restoredIntent.MergedAt != intent.MergedAt {
		t.Fatalf("restored merge intent mismatch: %+v", restoredIntent)
	}
	var auditCount int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM merge_intents WHERE status = 'prepared'`).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("restored pending merge intent count=%d err=%v", auditCount, err)
	}
}

func TestBackupCorruptionMissingTruncationAndSchemaReferenceFailures(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	base := filepath.Join(t.TempDir(), "base-backup")
	created, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: base})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	manifest := created.Manifest
	firstObject := manifest.Objects[0]
	firstRepo := manifest.Repositories[0]
	firstGitFile := firstRepo.Files[0]
	firstKey := manifest.Keys[0]

	type corruptionCase struct {
		name   string
		mutate func(t *testing.T, dir string)
		code   string
	}
	cases := []corruptionCase{
		{"missing manifest", func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, backup.ManifestFile))
		}, "backup_manifest_missing"},
		{"truncated manifest", func(t *testing.T, dir string) {
			_ = os.WriteFile(filepath.Join(dir, backup.ManifestFile), []byte(`{"format":"parametron`), 0o644)
		}, "backup_manifest_invalid"},
		{"inventory hash mismatch", func(t *testing.T, dir string) {
			path := filepath.Join(dir, backup.ManifestFile)
			data, _ := os.ReadFile(path)
			var parsed map[string]any
			_ = json.Unmarshal(data, &parsed)
			parsed["inventory_hash"] = strings.Repeat("0", 64)
			updated, _ := json.MarshalIndent(parsed, "", "  ")
			_ = os.WriteFile(path, append(updated, '\n'), 0o644)
		}, "backup_inventory_mismatch"},
		{"missing database", func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, filepath.FromSlash(manifest.Database.Path)))
		}, "backup_database_missing"},
		{"truncated database", func(t *testing.T, dir string) {
			path := filepath.Join(dir, filepath.FromSlash(manifest.Database.Path))
			_ = os.Truncate(path, 12)
		}, "backup_database_corrupt"},
		{"missing object", func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, filepath.FromSlash(firstObject.Path)))
		}, "backup_object_missing"},
		{"corrupted object", func(t *testing.T, dir string) {
			path := filepath.Join(dir, filepath.FromSlash(firstObject.Path))
			_ = os.WriteFile(path, []byte("corrupted"), 0o644)
		}, "backup_object_corrupt"},
		{"missing git directory", func(t *testing.T, dir string) {
			_ = os.RemoveAll(filepath.Join(dir, filepath.FromSlash(firstRepo.Path)))
		}, "backup_git_missing"},
		{"missing git file", func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, filepath.FromSlash(firstRepo.Path), filepath.FromSlash(firstGitFile.Path)))
		}, "backup_git_corrupt"},
		{"corrupted git file", func(t *testing.T, dir string) {
			path := filepath.Join(dir, filepath.FromSlash(firstRepo.Path), filepath.FromSlash(firstGitFile.Path))
			_ = os.WriteFile(path, []byte("corrupted-git-file"), 0o644)
		}, "backup_git_corrupt"},
		{"missing key", func(t *testing.T, dir string) {
			_ = os.Remove(filepath.Join(dir, filepath.FromSlash(firstKey.Path)))
		}, "backup_key_missing"},
		{"corrupted key", func(t *testing.T, dir string) {
			path := filepath.Join(dir, filepath.FromSlash(firstKey.Path))
			_ = os.WriteFile(path, []byte("corrupted-key"), 0o600)
		}, "backup_key_corrupt"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "backup")
			copyTree(t, base, dir)
			tc.mutate(t, dir)
			_, verifyErr := backup.Verify(ctx, backup.VerifyOptions{BackupDir: dir})
			if model.Code(verifyErr) != tc.code {
				t.Fatalf("Verify code = %q want %q (err=%v)", model.Code(verifyErr), tc.code, verifyErr)
			}
			targetParent := t.TempDir()
			target := filepath.Join(targetParent, "restore-target")
			_, restoreErr := backup.Restore(ctx, backup.RestoreOptions{BackupDir: dir, DataDir: target})
			if model.Code(restoreErr) != tc.code {
				t.Fatalf("Restore code = %q want %q (err=%v)", model.Code(restoreErr), tc.code, restoreErr)
			}
			if _, err := os.Stat(target); !os.IsNotExist(err) {
				t.Fatalf("failed restore created/mutated target: %v", err)
			}
			sidecarPath := filepath.Join(targetParent, ".restore-target.restore-audit.jsonl")
			sidecar, err := os.ReadFile(sidecarPath)
			if err != nil || !strings.Contains(string(sidecar), `"action":"restore.failed"`) || !strings.Contains(string(sidecar), tc.code) {
				t.Fatalf("restore failure audit sidecar = %q err=%v", sidecar, err)
			}
		})
	}

	// Schema migration/version mismatch with a self-consistent manifest/hash.
	t.Run("schema migration mismatch", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "backup")
		copyTree(t, base, dir)
		manifest, err := backup.ReadManifest(dir)
		if err != nil {
			t.Fatalf("ReadManifest: %v", err)
		}
		dbPath := filepath.Join(dir, filepath.FromSlash(manifest.Database.Path))
		rawDB, err := storage.Open(dbPath)
		if err != nil {
			t.Fatalf("open db: %v", err)
		}
		if _, err := rawDB.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = (SELECT MIN(version) FROM schema_migrations)`); err != nil {
			t.Fatalf("delete migration: %v", err)
		}
		rawDB.Close()
		sha, size, err := fileDigest(dbPath)
		if err != nil {
			t.Fatalf("digest db: %v", err)
		}
		manifest.Database.SHA256 = sha
		manifest.Database.SizeBytes = size
		for i := range manifest.Database.Tables {
			if manifest.Database.Tables[i].Name == "schema_migrations" {
				manifest.Database.Tables[i].Rows--
			}
		}
		if err := backup.WriteManifest(filepath.Join(dir, backup.ManifestFile), manifest); err != nil {
			t.Fatalf("WriteManifest: %v", err)
		}
		_, err = backup.Verify(ctx, backup.VerifyOptions{BackupDir: dir})
		if model.Code(err) != "backup_integrity_failed" || !strings.Contains(err.Error(), "migration") {
			t.Fatalf("schema mismatch verify error = %v code=%q", err, model.Code(err))
		}
	})
	// WorkItem attachment objects are part of database reference verification.
	t.Run("attachment object reference integrity", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "backup")
		copyTree(t, base, dir)
		manifest, err := backup.ReadManifest(dir)
		if err != nil {
			t.Fatalf("ReadManifest: %v", err)
		}
		index := -1
		for i := range manifest.Objects {
			if manifest.Objects[i].SHA256 == fx.attachment.SHA256 {
				index = i
				break
			}
		}
		if index < 0 {
			t.Fatal("attachment object missing from backup manifest")
		}
		removed := manifest.Objects[index]
		manifest.Objects = append(manifest.Objects[:index], manifest.Objects[index+1:]...)
		_ = os.Remove(filepath.Join(dir, filepath.FromSlash(removed.Path)))
		if err := backup.WriteManifest(filepath.Join(dir, backup.ManifestFile), manifest); err != nil {
			t.Fatalf("WriteManifest: %v", err)
		}
		_, err = backup.Verify(ctx, backup.VerifyOptions{BackupDir: dir})
		if model.Code(err) != "backup_integrity_failed" || !strings.Contains(err.Error(), "reference") {
			t.Fatalf("attachment reference verify error = %v code=%q", err, model.Code(err))
		}
	})
	// DB reference integrity: remove object from manifest/files while DB still references it.
	t.Run("database object reference integrity", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "backup")
		copyTree(t, base, dir)
		manifest, err := backup.ReadManifest(dir)
		if err != nil {
			t.Fatalf("ReadManifest: %v", err)
		}
		removed := manifest.Objects[0]
		manifest.Objects = manifest.Objects[1:]
		_ = os.Remove(filepath.Join(dir, filepath.FromSlash(removed.Path)))
		if err := backup.WriteManifest(filepath.Join(dir, backup.ManifestFile), manifest); err != nil {
			t.Fatalf("WriteManifest: %v", err)
		}
		_, err = backup.Verify(ctx, backup.VerifyOptions{BackupDir: dir})
		if model.Code(err) != "backup_integrity_failed" || !strings.Contains(err.Error(), "reference") {
			t.Fatalf("reference mismatch verify error = %v code=%q", err, model.Code(err))
		}
	})

	// Restartable restore: failed target untouched, retry with valid backup succeeds.
	target := filepath.Join(t.TempDir(), "retry-target")
	corruptDir := filepath.Join(t.TempDir(), "corrupt")
	copyTree(t, base, corruptDir)
	_ = os.Remove(filepath.Join(corruptDir, filepath.FromSlash(manifest.Objects[0].Path)))
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: corruptDir, DataDir: target}); model.Code(err) != "backup_object_missing" {
		t.Fatalf("failed restore retry seed code = %q", model.Code(err))
	}
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("failed restore left target behind")
	}
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: base, DataDir: target}); err != nil {
		t.Fatalf("retry restore failed: %v", err)
	}
}

func fileDigest(path string) (string, int64, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	hasher := sha256.New()
	written, err := io.Copy(hasher, file)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), written, nil
}

func TestBackupRestoreTargetSafetyForceIdempotenceAndAudit(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	backupDir := filepath.Join(t.TempDir(), "backup")
	if _, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: backupDir}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	targetParent := t.TempDir()
	target := filepath.Join(targetParent, "data")
	if err := os.MkdirAll(target, 0o755); err != nil {
		t.Fatalf("mkdir target: %v", err)
	}
	sentinel := filepath.Join(target, "existing.txt")
	if err := os.WriteFile(sentinel, []byte("keep-me"), 0o644); err != nil {
		t.Fatalf("write sentinel: %v", err)
	}
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: target}); model.Code(err) != "restore_target_not_empty" {
		t.Fatalf("non-empty restore code = %q err=%v", model.Code(err), err)
	}
	if data, err := os.ReadFile(sentinel); err != nil || string(data) != "keep-me" {
		t.Fatalf("non-empty target mutated: %q err=%v", data, err)
	}
	first, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: target, Force: true})
	if err != nil || !first.Forced {
		t.Fatalf("force restore = %+v err=%v", first, err)
	}
	if _, err := os.Stat(sentinel); !os.IsNotExist(err) {
		t.Fatalf("force restore did not replace target contents")
	}
	second, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: target, Force: true})
	if err != nil || second.Manifest.InventoryHash != first.Manifest.InventoryHash || !second.Forced {
		t.Fatalf("idempotent force restore = %+v err=%v", second, err)
	}
	restoredDB, err := storage.Open(filepath.Join(target, "pdm.db"))
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer restoredDB.Close()
	var restoreAuditCount int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'restore.completed'`).Scan(&restoreAuditCount); err != nil || restoreAuditCount != 1 {
		t.Fatalf("restore audit count after forced idempotent restore = %d err=%v", restoreAuditCount, err)
	}
	sidecarPath := filepath.Join(targetParent, ".data.restore-audit.jsonl")
	sidecar, err := os.ReadFile(sidecarPath)
	if err != nil {
		t.Fatalf("read restore audit sidecar: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(sidecar)), "\n")
	if len(lines) != 3 || !strings.Contains(lines[0], `"action":"restore.failed"`) || !strings.Contains(lines[1], `"action":"restore.completed"`) ||
		!strings.Contains(lines[2], `"action":"restore.completed"`) {
		t.Fatalf("restore audit sidecar lines = %q", lines)
	}

	// Unsafe targets.
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: "/"}); model.Code(err) != "restore_target_unsafe" {
		t.Fatalf("root target code = %q", model.Code(err))
	}
	regularFile := filepath.Join(t.TempDir(), "file")
	_ = os.WriteFile(regularFile, []byte("x"), 0o644)
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: regularFile, Force: true}); model.Code(err) != "restore_target_unsafe" {
		t.Fatalf("file target code = %q", model.Code(err))
	}
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: filepath.Join(backupDir, "nested")}); model.Code(err) != "restore_target_unsafe" {
		t.Fatalf("overlap target code = %q", model.Code(err))
	}
	// Backing up into a non-empty destination is refused and audited.
	nonEmptyBackup := filepath.Join(t.TempDir(), "existing-backup")
	_ = os.MkdirAll(nonEmptyBackup, 0o755)
	_ = os.WriteFile(filepath.Join(nonEmptyBackup, "x"), []byte("x"), 0o644)
	if _, err := backup.Create(ctx, backup.CreateOptions{DataDir: fx.dataDir, BackupDir: nonEmptyBackup}); model.Code(err) != "backup_exists" {
		t.Fatalf("backup exists code = %q", model.Code(err))
	}
	failureAudit, err := os.ReadFile(nonEmptyBackup + ".audit.jsonl")
	if err != nil || !strings.Contains(string(failureAudit), `"action":"backup.failed"`) || !strings.Contains(string(failureAudit), "backup_exists") {
		t.Fatalf("backup failure audit = %q err=%v", failureAudit, err)
	}
}

type memoryObjectStore struct {
	data map[string][]byte
}

func newMemoryObjectStore() *memoryObjectStore { return &memoryObjectStore{data: map[string][]byte{}} }

func (m *memoryObjectStore) Put(ctx context.Context, expectedSHA256 string, reader io.Reader) (objstore.Info, error) {
	content, err := io.ReadAll(reader)
	if err != nil {
		return objstore.Info{}, err
	}
	digest := digestBytesTest(content)
	if digest != expectedSHA256 {
		return objstore.Info{}, objstore.ErrDigestMismatch
	}
	m.data[digest] = content
	return objstore.Info{SHA256: digest, SizeBytes: int64(len(content))}, nil
}
func (m *memoryObjectStore) Open(ctx context.Context, digest string) (io.ReadCloser, error) {
	content, ok := m.data[digest]
	if !ok {
		return nil, objstore.ErrObjectNotFound
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}
func (m *memoryObjectStore) Read(ctx context.Context, digest string) ([]byte, error) {
	content, ok := m.data[digest]
	if !ok {
		return nil, objstore.ErrObjectNotFound
	}
	return append([]byte(nil), content...), nil
}
func (m *memoryObjectStore) Stat(ctx context.Context, digest string) (objstore.Info, error) {
	content, ok := m.data[digest]
	if !ok {
		return objstore.Info{}, objstore.ErrObjectNotFound
	}
	return objstore.Info{SHA256: digest, SizeBytes: int64(len(content))}, nil
}
func (m *memoryObjectStore) Delete(ctx context.Context, digest string) error {
	delete(m.data, digest)
	return nil
}
func (m *memoryObjectStore) List(ctx context.Context) ([]objstore.Info, error) {
	out := make([]objstore.Info, 0, len(m.data))
	for digest, content := range m.data {
		out = append(out, objstore.Info{SHA256: digest, SizeBytes: int64(len(content))})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SHA256 < out[j].SHA256 })
	return out, nil
}

func (m *memoryObjectStore) PutAdminStorageTestObject(ctx context.Context, data []byte) error {
	m.data[objstore.ServerStorageTestObjectName] = append([]byte(nil), data...)
	return nil
}

func (m *memoryObjectStore) ReadAdminStorageTestObject(ctx context.Context) ([]byte, error) {
	data, ok := m.data[objstore.ServerStorageTestObjectName]
	if !ok {
		return nil, objstore.ErrObjectNotFound
	}
	return append([]byte(nil), data...), nil
}

func (m *memoryObjectStore) DeleteAdminStorageTestObject(ctx context.Context) error {
	if _, ok := m.data[objstore.ServerStorageTestObjectName]; !ok {
		return objstore.ErrObjectNotFound
	}
	delete(m.data, objstore.ServerStorageTestObjectName)
	return nil
}

func TestBackupCLIAndInjectableObjectStorageAdapter(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	backupDir := filepath.Join(t.TempDir(), "cli-backup")
	var stdout, stderr bytes.Buffer
	if err := backup.RunCLI(ctx, []string{"backup", "create", "--data-dir", fx.dataDir, "--out", backupDir}, &stdout, &stderr); err != nil {
		t.Fatalf("CLI backup create: %v stderr=%s", err, stderr.String())
	}
	var created backup.CreateResult
	if err := json.Unmarshal(stdout.Bytes(), &created); err != nil || created.Manifest.InventoryHash == "" {
		t.Fatalf("CLI create output = %s err=%v", stdout.String(), err)
	}
	stdout.Reset()
	if err := backup.RunCLI(ctx, []string{"backup", "verify", "--backup", backupDir}, &stdout, &stderr); err != nil {
		t.Fatalf("CLI backup verify: %v", err)
	}
	var verified backup.VerifyResult
	if err := json.Unmarshal(stdout.Bytes(), &verified); err != nil || !verified.Valid {
		t.Fatalf("CLI verify output = %s err=%v", stdout.String(), err)
	}
	// Restore with an injectable (remote-compatible) ObjectStorage adapter.
	memoryStore := newMemoryObjectStore()
	target := filepath.Join(t.TempDir(), "memory-restored")
	result, err := backup.Restore(ctx, backup.RestoreOptions{
		BackupDir: backupDir, DataDir: target,
		ObjectStore: func(string) objstore.Store { return memoryStore },
	})
	if err != nil || len(memoryStore.data) != len(result.Manifest.Objects) || len(memoryStore.data) < 5 {
		t.Fatalf("memory restore = %+v objects=%d err=%v", result, len(memoryStore.data), err)
	}
	if _, err := os.Stat(filepath.Join(target, "pdm.db")); err != nil {
		t.Fatalf("memory restored DB missing: %v", err)
	}
	restoredDB, err := storage.Open(filepath.Join(target, "pdm.db"))
	if err != nil {
		t.Fatalf("open memory restored db: %v", err)
	}
	defer restoredDB.Close()
	var projects int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects`).Scan(&projects); err != nil || projects != 2 {
		t.Fatalf("memory restored projects = %d err=%v", projects, err)
	}
	stdout.Reset()
	cliTarget := filepath.Join(t.TempDir(), "cli-restored")
	if err := backup.RunCLI(ctx, []string{"restore", "--backup", backupDir, "--data-dir", cliTarget}, &stdout, &stderr); err != nil {
		t.Fatalf("CLI restore: %v", err)
	}
	var restored backup.RestoreResult
	if err := json.Unmarshal(stdout.Bytes(), &restored); err != nil || restored.DataDir != cliTarget {
		t.Fatalf("CLI restore output = %s err=%v", stdout.String(), err)
	}
	if err := backup.RunCLI(ctx, []string{"backup", "bogus"}, &stdout, &stderr); model.Code(err) != "invalid_request" {
		t.Fatalf("CLI invalid subcommand code = %q", model.Code(err))
	}
}

func TestBackupRestorePreservesSoftDeletedLifecycleRetentionAndProvenance(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	deleted, err := fx.svc.DeleteRepository(ctx, fx.owner, "project-a", "repo-a", service.LifecycleDeleteInput{Confirm: true, Force: true}, backupMeta())
	if err != nil || !deleted.Forced || deleted.DeletedAt == "" {
		t.Fatalf("DeleteRepository source: %+v err=%v", deleted, err)
	}
	backupDir := filepath.Join(t.TempDir(), "backup")
	if _, err := backup.Create(ctx, backup.CreateOptions{
		DataDir: fx.dataDir, BackupDir: backupDir, Now: time.Date(2026, 12, 27, 15, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("Create backup after soft delete: %v", err)
	}
	if verified, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil || !verified.Valid {
		t.Fatalf("Verify backup after soft delete = %+v err=%v", verified, err)
	}
	restoreDir := filepath.Join(t.TempDir(), "restored-soft-delete")
	if _, err := backup.Restore(ctx, backup.RestoreOptions{
		BackupDir: backupDir, DataDir: restoreDir, Now: time.Date(2026, 12, 27, 15, 5, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("Restore backup after soft delete: %v", err)
	}
	restoredDB, err := storage.Open(filepath.Join(restoreDir, "pdm.db"))
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer restoredDB.Close()
	var deletedSlug, deletedAt string
	if err := restoredDB.QueryRowContext(ctx, `SELECT slug, deleted_at FROM repositories WHERE id = ?`, fx.repo.ID).Scan(&deletedSlug, &deletedAt); err != nil ||
		!strings.HasPrefix(deletedSlug, "deleted-") || deletedAt == "" {
		t.Fatalf("restored soft-deleted repository slug=%q deleted_at=%q err=%v", deletedSlug, deletedAt, err)
	}
	var forkLabel, forkSourceDeletedAt string
	if err := restoredDB.QueryRowContext(ctx, `SELECT forked_from_label, COALESCE(forked_from_source_deleted_at, '') FROM repositories WHERE id = ?`, fx.forkRepo.ID).
		Scan(&forkLabel, &forkSourceDeletedAt); err != nil || forkLabel != "project-a/repo-a" || forkSourceDeletedAt == "" {
		t.Fatalf("restored fork provenance label=%q sourceDeletedAt=%q err=%v", forkLabel, forkSourceDeletedAt, err)
	}
	restoredObjects := objstore.NewLocal(filepath.Join(restoreDir, "objects"))
	if _, err := restoredObjects.Read(ctx, fx.artifact.SHA256); err != nil {
		t.Fatalf("retained artifact object missing after restored soft delete: %v", err)
	}
	var auditCount int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action IN ('repo.deleted', 'project.deleted')`).Scan(&auditCount); err != nil || auditCount == 0 {
		t.Fatalf("restored lifecycle audit count=%d err=%v", auditCount, err)
	}
}
