//go:build unix

package runner

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestPrepareUploadFileInRootRejectsNamedPipeWithoutWaiting(t *testing.T) {
	rootDir := t.TempDir()
	pipePath := filepath.Join(rootDir, "pipe")
	if err := syscall.Mkfifo(pipePath, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()
	done := make(chan error, 1)
	go func() {
		_, err := PrepareUploadFileInRoot(root, "pipe")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected named pipe to be rejected")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("PrepareUploadFileInRoot blocked while opening a named pipe")
	}
}

func TestShellArtifactSwapFromRegularFileToNamedPipeIsRejectedWithoutWaiting(t *testing.T) {
	rootDir := t.TempDir()
	workspace := filepath.Join(rootDir, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	artifactPath := filepath.Join(workspace, "out.txt")
	if err := os.WriteFile(artifactPath, []byte("regular"), 0o644); err != nil {
		t.Fatalf("write artifact: %v", err)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		t.Fatalf("OpenRoot: %v", err)
	}
	defer root.Close()
	// Shell collection checks the type with Stat before opening; swap the
	// regular file to a named pipe at that point.
	if info, err := root.Stat(filepath.Join("workspace", "out.txt")); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("precheck stat = %+v err=%v", info, err)
	}
	if err := os.Remove(artifactPath); err != nil {
		t.Fatalf("remove regular artifact: %v", err)
	}
	if err := syscall.Mkfifo(artifactPath, 0o644); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := PrepareUploadFileInRoot(root, filepath.Join("workspace", "out.txt"))
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("expected swapped named pipe to be rejected")
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("swapped shell artifact blocked while opening a named pipe")
	}
}
