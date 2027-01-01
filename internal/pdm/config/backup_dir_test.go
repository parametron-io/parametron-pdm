package config

import (
	"io"
	"path/filepath"
	"strings"
	"testing"
)

func TestBackupDirConfigAndOutsideValidation(t *testing.T) {
	t.Setenv("PDM_RUNNER_TOKEN", "test-runner-token")
	base := t.TempDir()
	dataDir := filepath.Join(base, "data")
	backupDir := filepath.Join(base, "backups")
	t.Setenv("PDM_DATA_DIR", dataDir)
	t.Setenv("PDM_BACKUP_DIR", backupDir)
	cfg, err := Parse(nil, io.Discard)
	if err != nil {
		t.Fatalf("Parse with backup dir: %v", err)
	}
	if cfg.BackupDir != backupDir {
		t.Fatalf("BackupDir = %q want %q", cfg.BackupDir, backupDir)
	}
	t.Setenv("PDM_BACKUP_DIR", filepath.Join(dataDir, "nested"))
	if _, err := Parse(nil, io.Discard); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("backup inside data error = %v, want outside data-dir error", err)
	}
	t.Setenv("PDM_BACKUP_DIR", dataDir)
	if _, err := Parse(nil, io.Discard); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("backup equal data error = %v, want outside data-dir error", err)
	}
	// Data inside backup (other direction) is also rejected.
	t.Setenv("PDM_BACKUP_DIR", base)
	if _, err := Parse(nil, io.Discard); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("data inside backup error = %v, want outside data-dir error", err)
	}
	// Relative default ./data layout is checked after resolving both paths.
	t.Chdir(base)
	t.Setenv("PDM_DATA_DIR", "data")
	t.Setenv("PDM_BACKUP_DIR", "data/backups")
	if _, err := Parse(nil, io.Discard); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Fatalf("relative backup inside data error = %v", err)
	}
	t.Setenv("PDM_BACKUP_DIR", "backups")
	if _, err := Parse(nil, io.Discard); err != nil {
		t.Fatalf("relative outside backup dir rejected: %v", err)
	}
	// Optional: unset/empty backup dir keeps everything working.
	t.Setenv("PDM_BACKUP_DIR", "")
	cfg, err = Parse(nil, io.Discard)
	if err != nil || cfg.BackupDir != "" {
		t.Fatalf("empty PDM_BACKUP_DIR cfg=%+v err=%v", cfg.BackupDir, err)
	}
}
