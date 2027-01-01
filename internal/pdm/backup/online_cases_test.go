package backup_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/backuppin"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/service"
)

func TestOnlineBackupMissingRequiredObjectFailsButPreparedIntentIsOptional(t *testing.T) {
	ctx := context.Background()
	// Missing durable object fails.
	fx := newRichFixture(t)
	objects, err := fx.objects.List(ctx)
	if err != nil || len(objects) == 0 {
		t.Fatalf("list objects = %d err=%v", len(objects), err)
	}
	if err := fx.objects.Delete(ctx, objects[0].SHA256); err != nil {
		t.Fatalf("delete object: %v", err)
	}
	missingDir := filepath.Join(t.TempDir(), "parametron-backup-missing")
	_, err = backup.CreateOnline(ctx, backup.OnlineCreateOptions{DataDir: fx.dataDir, BackupDir: missingDir})
	if model.Code(err) != "backup_object_missing" {
		t.Fatalf("missing required object error code = %q err=%v", model.Code(err), err)
	}
	if _, statErr := os.Stat(missingDir); !os.IsNotExist(statErr) {
		t.Fatalf("failed backup left final folder: %v", statErr)
	}
	entries, _ := os.ReadDir(filepath.Dir(missingDir))
	for _, entry := range entries {
		if strings.Contains(entry.Name(), "parametron-backup") {
			t.Fatalf("failed backup left staging entry %q", entry.Name())
		}
	}

	// Prepared check-in intent naming an unfinished upload is optional.
	fx2 := newRichFixture(t)
	missingSHA := strings.Repeat("f", 64)
	changesJSON, _ := json.Marshal([]model.CheckinChange{{Path: "future.bin", Action: "add", SHA256: missingSHA}})
	if _, err := fx2.db.ExecContext(ctx, `INSERT INTO checkin_intents
		(idempotency_key, repo_id, request_hash, base_commit_sha, commit_sha, changes_json, status, created_at, updated_at)
		VALUES ('prepared-missing', ?, 'hash', '', NULL, ?, 'prepared', ?, ?)`,
		fx2.repo.ID, string(changesJSON), time.Now().UTC().Format(time.RFC3339Nano), time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("insert prepared intent: %v", err)
	}
	okDir := filepath.Join(t.TempDir(), "parametron-backup-prepared")
	created, err := backup.CreateOnline(ctx, backup.OnlineCreateOptions{DataDir: fx2.dataDir, BackupDir: okDir})
	if err != nil {
		t.Fatalf("CreateOnline with prepared missing object: %v", err)
	}
	for _, object := range created.Manifest.Objects {
		if object.SHA256 == missingSHA {
			t.Fatalf("missing prepared object unexpectedly present in manifest")
		}
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: okDir}); err != nil {
		t.Fatalf("verify prepared-missing backup: %v", err)
	}
}

func TestOnlineBackupFreeSpaceCheckAndRecoverySkipsOrphanDeletion(t *testing.T) {
	ctx := context.Background()
	fx := newRichFixture(t)
	root := t.TempDir()
	backupDir := filepath.Join(root, "parametron-backup-space")
	_, err := backup.CreateOnline(ctx, backup.OnlineCreateOptions{
		DataDir: fx.dataDir, BackupDir: backupDir,
		AvailableBytes: func(string) (uint64, error) { return 1, nil },
	})
	if model.Code(err) != "not_enough_space" {
		t.Fatalf("free space error code = %q err=%v", model.Code(err), err)
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatalf("not_enough_space left entries in backup root: %+v", entries)
	}

	orphanContent := []byte("orphan-object-for-recovery-skip\n")
	orphanDigest := uploadBackupObject(t, fx.objects, orphanContent)
	release := backuppin.Acquire(fx.dataDir)
	now := time.Now().UTC().Add(2 * time.Hour)
	if _, err := fx.svc.RunRecovery(ctx, service.RecoveryOptions{
		Now: now, IntentStaleAfter: 24 * time.Hour, OrphanGrace: 0,
	}); err != nil {
		release()
		t.Fatalf("RunRecovery with backup active: %v", err)
	}
	if _, err := fx.objects.Stat(ctx, orphanDigest); err != nil {
		release()
		t.Fatalf("orphan deleted while online backup active: %v", err)
	}
	release()
	if _, err := fx.svc.RunRecovery(ctx, service.RecoveryOptions{
		Now: now.Add(time.Minute), IntentStaleAfter: 24 * time.Hour, OrphanGrace: 0,
	}); err != nil {
		t.Fatalf("RunRecovery after backup: %v", err)
	}
	if _, err := fx.objects.Stat(ctx, orphanDigest); !errors.Is(err, objstore.ErrObjectNotFound) {
		t.Fatalf("orphan not deleted after backup ended: err=%v", err)
	}
}

func TestOnlineBackupCapturedCommitMissingObjectFails(t *testing.T) {
	ctx := context.Background()
	fx := newRichFixture(t)
	content := []byte("captured branch missing object\n")
	digest := uploadBackupObject(t, fx.objects, content)
	if _, err := fx.svc.CreateBranch(ctx, fx.owner, fx.repo.ID, service.CreateBranchInput{Name: "captured", StartPoint: "main"}, backupMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	checkout, err := fx.svc.Checkout(ctx, fx.owner, fx.repo.ID, service.CheckoutInput{Branch: "captured", Paths: []string{"captured.txt"}}, backupMeta())
	if err != nil {
		t.Fatalf("Checkout: %v", err)
	}
	if _, err := fx.svc.Checkin(ctx, fx.owner, fx.repo.ID, service.CheckinInput{
		Branch: "captured", IdempotencyKey: "captured-missing", BaseCommitSHA: checkout.BaseCommitSHA,
		Changes: []model.CheckinChange{{Path: "captured.txt", Action: "add", SHA256: digest}},
	}, backupMeta()); err != nil {
		t.Fatalf("Checkin: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM lfs_objects WHERE sha256 = ?`, digest); err != nil {
		t.Fatalf("remove lfs row: %v", err)
	}
	if err := fx.objects.Delete(ctx, digest); err != nil {
		t.Fatalf("remove object: %v", err)
	}
	backupDir := filepath.Join(t.TempDir(), "parametron-backup-captured-missing")
	_, err = backup.CreateOnline(ctx, backup.OnlineCreateOptions{DataDir: fx.dataDir, BackupDir: backupDir})
	if model.Code(err) != "backup_object_missing" {
		t.Fatalf("captured commit missing object error code = %q err=%v", model.Code(err), err)
	}
}
