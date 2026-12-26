package backup_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/objstore/s3test"
	"parametron/internal/pdm/storage"
)

func newS3TestBackupStore(t *testing.T, server *s3test.Server) *objstore.S3 {
	t.Helper()
	store, err := objstore.NewS3(objstore.S3Config{
		Endpoint: server.URL(), Bucket: "pdm-objects", Region: "us-east-1",
		AccessKeyID: "test-access", SecretAccessKey: "test-secret",
		PathStyle: true, Timeout: 5 * time.Second, Retries: 0,
		HTTPClient: server.HTTP.Client(),
	})
	if err != nil {
		t.Fatalf("NewS3: %v", err)
	}
	return store
}

func TestBackupRestoreAndCLIThroughS3Adapter(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	sourceFake := s3test.New()
	defer sourceFake.Close()
	sourceStore := newS3TestBackupStore(t, sourceFake)
	// Seed the S3 source bucket from the fixture's local objects.
	localObjects, err := fx.objects.List(ctx)
	if err != nil {
		t.Fatalf("list local objects: %v", err)
	}
	if len(localObjects) < 2 {
		t.Fatalf("expected rich fixture objects, got %d", len(localObjects))
	}
	for _, info := range localObjects {
		content, err := fx.objects.Read(ctx, info.SHA256)
		if err != nil {
			t.Fatalf("read local object %s: %v", info.SHA256, err)
		}
		if _, err := sourceStore.Put(ctx, info.SHA256, bytes.NewReader(content)); err != nil {
			t.Fatalf("seed S3 object %s: %v", info.SHA256, err)
		}
	}

	backupDir := filepath.Join(t.TempDir(), "s3-backup")
	created, err := backup.Create(ctx, backup.CreateOptions{
		DataDir: fx.dataDir, BackupDir: backupDir, Objects: sourceStore,
	})
	if err != nil {
		t.Fatalf("Create with S3 source: %v", err)
	}
	if len(created.Manifest.Objects) != len(localObjects) {
		t.Fatalf("S3 backup objects = %d, want %d", len(created.Manifest.Objects), len(localObjects))
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("Verify S3 backup: %v", err)
	}

	// Restore into a fresh data dir with a separate S3 target adapter.
	targetFake := s3test.New()
	defer targetFake.Close()
	targetStore := newS3TestBackupStore(t, targetFake)
	targetDir := filepath.Join(t.TempDir(), "s3-restored")
	restored, err := backup.Restore(ctx, backup.RestoreOptions{
		BackupDir: backupDir, DataDir: targetDir,
		ObjectStore: func(string) objstore.Store { return targetStore },
	})
	if err != nil {
		t.Fatalf("Restore through S3 target: %v", err)
	}
	if restored.AuditLog == "" {
		t.Fatal("expected restore audit log entry")
	}
	targetObjectCount := targetFake.ObjectCount()
	if targetObjectCount != len(localObjects) {
		t.Fatalf("S3 target objects = %d, want %d", targetObjectCount, len(localObjects))
	}
	for _, object := range created.Manifest.Objects {
		if _, err := targetStore.Read(ctx, object.SHA256); err != nil {
			t.Fatalf("read restored S3 object %s: %v", object.SHA256, err)
		}
	}
	restoredDB, err := storage.Open(filepath.Join(targetDir, "pdm.db"))
	if err != nil {
		t.Fatalf("open restored db: %v", err)
	}
	defer restoredDB.Close()
	var projectCount int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects`).Scan(&projectCount); err != nil || projectCount != 2 {
		t.Fatalf("restored project count = %d err=%v", projectCount, err)
	}
	// Restored DB audit records the restore completion event.
	var restoreEvents int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'restore.completed'`).Scan(&restoreEvents); err != nil || restoreEvents != 1 {
		t.Fatalf("restore.completed count = %d err=%v", restoreEvents, err)
	}

	// CLI create/restore with S3 object-store flags and secret file reference.
	secretFile := filepath.Join(t.TempDir(), "s3.secret")
	if err := os.WriteFile(secretFile, []byte("test-secret\n"), 0o600); err != nil {
		t.Fatalf("write secret file: %v", err)
	}
	cliBackupDir := filepath.Join(t.TempDir(), "s3-cli-backup")
	var stdout, stderr bytes.Buffer
	createArgs := []string{
		"backup", "create", "--data-dir", fx.dataDir, "--out", cliBackupDir,
		"--object-store", "s3", "--s3-endpoint", sourceFake.URL(), "--s3-bucket", "pdm-objects",
		"--s3-access-key-id", "test-access", "--s3-secret-access-key-file", secretFile,
	}
	if err := backup.RunCLI(ctx, createArgs, &stdout, &stderr); err != nil {
		t.Fatalf("CLI S3 create: %v stderr=%s", err, stderr.String())
	}
	if strings.Contains(stdout.String(), "test-secret") {
		t.Fatal("CLI output leaked secret")
	}
	stdout.Reset()
	cliTargetDir := filepath.Join(t.TempDir(), "s3-cli-restored")
	restoreArgs := []string{
		"restore", "--backup", cliBackupDir, "--data-dir", cliTargetDir,
		"--object-store", "s3", "--s3-endpoint", targetFake.URL(), "--s3-bucket", "pdm-objects",
		"--s3-access-key-id", "test-access", "--s3-secret-access-key-file", secretFile,
	}
	if err := backup.RunCLI(ctx, restoreArgs, &stdout, &stderr); err != nil {
		t.Fatalf("CLI S3 restore: %v stderr=%s", err, stderr.String())
	}
	var cliResult backup.RestoreResult
	if err := json.Unmarshal(stdout.Bytes(), &cliResult); err != nil || cliResult.DataDir != cliTargetDir {
		t.Fatalf("CLI S3 restore result = %s err=%v", stdout.String(), err)
	}
	// Missing secret file and invalid backend fail deterministically.
	stdout.Reset()
	if err := backup.RunCLI(ctx, []string{
		"backup", "create", "--data-dir", fx.dataDir, "--out", filepath.Join(t.TempDir(), "bad"),
		"--object-store", "s3", "--s3-endpoint", sourceFake.URL(), "--s3-bucket", "pdm-objects",
		"--s3-access-key-id", "test-access", "--s3-secret-access-key-file", filepath.Join(t.TempDir(), "missing"),
	}, &stdout, &stderr); err == nil {
		t.Fatal("expected missing S3 secret file error")
	}
}
