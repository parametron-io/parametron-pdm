package backup_test

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/refbarrier"
	"parametron/internal/pdm/service"
)

func TestOnlineBackupBarrierDurationIncludesWaitingBeforeLock(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	gitRoot := filepath.Join(fx.dataDir, "git")
	release := refbarrier.RLock(gitRoot)
	done := make(chan error, 1)
	var created backup.CreateResult
	go func() {
		result, err := backup.CreateOnline(ctx, backup.OnlineCreateOptions{
			DataDir: fx.dataDir, BackupDir: filepath.Join(t.TempDir(), "parametron-backup-wait"),
		})
		created = result
		done <- err
	}()
	time.Sleep(250 * time.Millisecond)
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("CreateOnline: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("CreateOnline did not finish after barrier released")
	}
	if created.BarrierDuration < 200*time.Millisecond {
		t.Fatalf("barrier duration %v did not include wait before Lock()", created.BarrierDuration)
	}
}

func TestCreateRepositoryWhileBarrierHeldDoesNotWaitForDatabase(t *testing.T) {
	fx := newConcurrentBackupFixture(t, false)
	ctx := context.Background()
	gitRoot := filepath.Join(fx.dataDir, "git")
	release := refbarrier.Lock(gitRoot)
	defer release()
	done := make(chan error, 1)
	go func() {
		_, err := fx.svc.CreateRepository(ctx, fx.owner, "work", service.CreateRepositoryInput{Slug: "created-with-barrier"}, backupMeta())
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("CreateRepository: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("CreateRepository waited for the ref barrier while holding the database")
	}
}

func TestRepositoryCreateDeleteAndBackupDoNotDeadlockWithTimeLimit(t *testing.T) {
	fx := newConcurrentBackupFixture(t, false)
	ctx := context.Background()
	if _, err := fx.svc.CreateRepository(ctx, fx.owner, "work", service.CreateRepositoryInput{Slug: "to-delete"}, backupMeta()); err != nil {
		t.Fatalf("seed to-delete repo: %v", err)
	}
	gitRoot := filepath.Join(fx.dataDir, "git")
	// Simulate the backup holding the exclusive barrier while repository
	// create and delete run (reviewer's deadlock order). Both DB operations
	// must finish without touching the barrier; old code held/acquired RLock
	// around InitBare and lifecycle deletion and deadlocked here.
	release := refbarrier.Lock(gitRoot)
	deadline := time.After(5 * time.Second)
	createDone := make(chan error, 1)
	deleteDone := make(chan error, 1)
	go func() {
		_, err := fx.svc.CreateRepository(ctx, fx.owner, "work", service.CreateRepositoryInput{Slug: "created-during"}, backupMeta())
		createDone <- err
	}()
	go func() {
		_, err := fx.svc.DeleteRepository(ctx, fx.owner, "work", "to-delete", service.LifecycleDeleteInput{Confirm: true, Force: true}, backupMeta())
		deleteDone <- err
	}()
	for _, ch := range []chan error{createDone, deleteDone} {
		select {
		case err := <-ch:
			if err != nil {
				release()
				t.Fatalf("repository operation while barrier held: %v", err)
			}
		case <-deadline:
			release()
			t.Fatal("repository create/delete deadlocked behind barrier (time limit exceeded)")
		}
	}
	release()
	// A real backup must still succeed immediately after those operations.
	backupDir := filepath.Join(t.TempDir(), "parametron-backup-after-deadlock-order")
	if _, err := backup.CreateOnline(ctx, backup.OnlineCreateOptions{
		DataDir: fx.dataDir, BackupDir: backupDir, Objects: fx.objects,
	}); err != nil {
		t.Fatalf("backup after create/delete: %v", err)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("verify after create/delete: %v", err)
	}
}

func TestOnlineBackupSkipsLockFilesAndRestoredRepositoryCanDeleteBranches(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	repoDir := gitstore.BarePath(filepath.Join(fx.dataDir, "git"), fx.repo.ID)
	for _, rel := range []string{"packed-refs.lock", "config.lock", "refs/heads/main.lock", "info/exclude.lock"} {
		path := filepath.Join(repoDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("lock\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	backupDir := filepath.Join(t.TempDir(), "parametron-backup-locks")
	created, err := backup.CreateOnline(ctx, backup.OnlineCreateOptions{DataDir: fx.dataDir, BackupDir: backupDir})
	if err != nil {
		t.Fatalf("CreateOnline with lock files: %v", err)
	}
	for _, repo := range created.Manifest.Repositories {
		for _, file := range repo.Files {
			if strings.HasSuffix(file.Path, ".lock") {
				t.Fatalf("manifest includes lock file %s in repo %d", file.Path, repo.ID)
			}
		}
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("Verify with source locks: %v", err)
	}
	restoreDir := filepath.Join(t.TempDir(), "restored")
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: restoreDir}); err != nil {
		t.Fatalf("Restore: %v", err)
	}
	restoredRepoDir := gitstore.BarePath(filepath.Join(restoreDir, "git"), fx.repo.ID)
	walkErr := filepath.WalkDir(restoredRepoDir, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".lock") {
			return fmt.Errorf("restored repository contains lock file %s", path)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatal(walkErr)
	}
	head, exists, err := gitstore.Head(ctx, restoredRepoDir, "main")
	if err != nil || !exists {
		t.Fatalf("restored main head exists=%v err=%v", exists, err)
	}
	if err := gitstore.UpdateRefCAS(ctx, restoredRepoDir, "post-restore", head, ""); err != nil {
		t.Fatalf("create branch after restore: %v", err)
	}
	if err := gitstore.DeleteRefCAS(ctx, restoredRepoDir, "post-restore", head); err != nil {
		t.Fatalf("delete branch after restore (must not see packed-refs.lock): %v", err)
	}
}

func TestOnlineBackupFreeSpaceChecksNearestExistingAncestorAndUnreadableFailure(t *testing.T) {
	ctx := context.Background()
	fx := newRichFixture(t)
	existing := t.TempDir()
	backupDir := filepath.Join(existing, "missing-a", "missing-b", "parametron-backup-nested")
	checked := ""
	if _, err := backup.CreateOnline(ctx, backup.OnlineCreateOptions{
		DataDir: fx.dataDir, BackupDir: backupDir,
		AvailableBytes: func(path string) (uint64, error) {
			checked = path
			return math.MaxUint64, nil
		},
	}); err != nil {
		t.Fatalf("CreateOnline nested missing parent: %v", err)
	}
	if filepath.Clean(checked) != filepath.Clean(existing) {
		t.Fatalf("checked path=%q want nearest existing %q", checked, existing)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("verify nested backup: %v", err)
	}

	fx2 := newRichFixture(t)
	existing2 := t.TempDir()
	badBackupDir := filepath.Join(existing2, "missing-a", "parametron-backup-unreadable")
	_, err := backup.CreateOnline(ctx, backup.OnlineCreateOptions{
		DataDir: fx2.dataDir, BackupDir: badBackupDir,
		AvailableBytes: func(path string) (uint64, error) {
			if filepath.Clean(path) != filepath.Clean(existing2) {
				t.Fatalf("unreadable check path=%q want %q", path, existing2)
			}
			return 0, os.ErrPermission
		},
	})
	if err == nil || model.Code(err) != "backup_invalid_destination" {
		t.Fatalf("unreadable parent error code=%q err=%v", model.Code(err), err)
	}
	if entries, _ := os.ReadDir(existing2); len(entries) != 0 {
		t.Fatalf("failed free-space check left entries behind: %+v", entries)
	}
}

func TestOnlineBackupWithRelativeDataAndBackupPaths(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	root := filepath.Dir(fx.dataDir)
	dataBase := filepath.Base(fx.dataDir)
	t.Chdir(root)
	backupRel := filepath.Join("relative-backups", "nested", "parametron-backup-relative")
	created, err := backup.CreateOnline(ctx, backup.OnlineCreateOptions{
		DataDir: dataBase, BackupDir: backupRel,
	})
	if err != nil {
		t.Fatalf("CreateOnline relative paths: %v", err)
	}
	absBackup := filepath.Join(root, backupRel)
	if created.BackupDir != absBackup {
		t.Fatalf("backup dir=%q want %q", created.BackupDir, absBackup)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: absBackup}); err != nil {
		t.Fatalf("verify relative backup: %v", err)
	}
}
