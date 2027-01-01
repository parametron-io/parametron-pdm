package backup_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/storage"
)

func TestOnlineBackupPinnedSnapshotMarkerPermissionsAndRestore(t *testing.T) {
	fx := newRichFixture(t)
	ctx := context.Background()
	root := t.TempDir()
	backupDir := filepath.Join(root, "parametron-backup-20270101T120000Z")
	addedAfterBarrier := false
	created, err := backup.CreateOnline(ctx, backup.OnlineCreateOptions{
		DataDir: fx.dataDir, BackupDir: backupDir,
		Now: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC),
		AfterBarrier: func() {
			_, err := fx.db.ExecContext(context.Background(),
				`INSERT INTO audit_events (action, scope_type, origin, metadata_json, created_at)
				 VALUES ('test.after_barrier', 'system', 'api', '{}', '2027-01-01T12:00:00Z')`)
			if err != nil {
				t.Fatalf("insert after barrier: %v", err)
			}
			addedAfterBarrier = true
		},
	})
	if err != nil {
		t.Fatalf("CreateOnline: %v", err)
	}
	if !addedAfterBarrier {
		t.Fatal("AfterBarrier hook did not run")
	}
	if created.BackupDir != backupDir || created.Manifest.Format != backup.FormatName {
		t.Fatalf("CreateOnline result = %+v", created)
	}
	info, err := os.Stat(backupDir)
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("backup root mode = %v err=%v, want 0700", info.Mode().Perm(), err)
	}
	marker, err := os.Stat(filepath.Join(backupDir, backup.OnlineMarkerFile))
	if err != nil || marker.Mode().Perm() != 0o600 {
		t.Fatalf("marker = %v err=%v", marker, err)
	}
	if _, err := os.Stat(backupDir + ".audit.jsonl"); !os.IsNotExist(err) {
		t.Fatalf("online backup must not write sidecar audit receipt, stat err=%v", err)
	}
	if _, err := backup.Verify(ctx, backup.VerifyOptions{BackupDir: backupDir}); err != nil {
		t.Fatalf("Verify online backup: %v", err)
	}
	// Snapshot must not contain the row committed after the barrier.
	snapDB, err := storage.OpenReadOnly(filepath.Join(backupDir, "database", "pdm.db"))
	if err != nil {
		t.Fatalf("open snapshot db: %v", err)
	}
	var afterBarrier int
	if err := snapDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'test.after_barrier'`).Scan(&afterBarrier); err != nil {
		snapDB.Close()
		t.Fatalf("query snapshot db: %v", err)
	}
	snapDB.Close()
	if afterBarrier != 0 {
		t.Fatalf("snapshot includes post-barrier write: count=%d", afterBarrier)
	}
	restoreDir := filepath.Join(t.TempDir(), "restored")
	if _, err := backup.Restore(ctx, backup.RestoreOptions{BackupDir: backupDir, DataDir: restoreDir}); err != nil {
		t.Fatalf("Restore online backup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(restoreDir, "pdm.db")); err != nil {
		t.Fatalf("restored db missing: %v", err)
	}
}
