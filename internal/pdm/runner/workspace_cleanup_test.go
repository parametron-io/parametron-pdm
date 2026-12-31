package runner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCleanJobsDirectoryOnlyEmptiesJobsFolder(t *testing.T) {
	workDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workDir, "jobs", "1", "workspace"), 0o755); err != nil {
		t.Fatalf("mkdir jobs/1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "jobs", "1", "workspace", "secret.txt"), []byte("old"), 0o644); err != nil {
		t.Fatalf("write stale file: %v", err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "keep.txt"), []byte("keep"), 0o644); err != nil {
		t.Fatalf("write keep file: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(workDir, "other"), 0o755); err != nil {
		t.Fatalf("mkdir other: %v", err)
	}
	if err := cleanJobsDirectory(workDir); err != nil {
		t.Fatalf("cleanJobsDirectory: %v", err)
	}
	entries, err := os.ReadDir(filepath.Join(workDir, "jobs"))
	if err != nil {
		t.Fatalf("read jobs dir: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("jobs directory not empty: %v", entries)
	}
	if data, err := os.ReadFile(filepath.Join(workDir, "keep.txt")); err != nil || string(data) != "keep" {
		t.Fatalf("work dir sibling file changed: %q err=%v", data, err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "other")); err != nil {
		t.Fatalf("work dir sibling directory changed: %v", err)
	}
}
