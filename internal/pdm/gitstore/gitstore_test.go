package gitstore

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestInitBareCreatesBareRepositoryOnMain(t *testing.T) {
	gitRoot := filepath.Join(t.TempDir(), "git")
	path, err := InitBare(context.Background(), gitRoot, 42, "main")
	if err != nil {
		t.Fatalf("InitBare: %v", err)
	}
	wantPath := filepath.Join(gitRoot, "42.git")
	if path != wantPath {
		t.Fatalf("path = %q, want %q", path, wantPath)
	}

	head, err := os.ReadFile(filepath.Join(path, "HEAD"))
	if err != nil {
		t.Fatalf("read HEAD: %v", err)
	}
	if strings.TrimSpace(string(head)) != "ref: refs/heads/main" {
		t.Fatalf("HEAD = %q, want ref: refs/heads/main", strings.TrimSpace(string(head)))
	}

	if _, err := os.Stat(filepath.Join(path, ".git")); !os.IsNotExist(err) {
		t.Fatalf("bare repository must not contain a .git directory")
	}
	for _, entry := range []string{"objects", "refs", "config"} {
		if _, err := os.Stat(filepath.Join(path, entry)); err != nil {
			t.Fatalf("missing bare repository entry %s: %v", entry, err)
		}
	}

	cmd := exec.Command("git", "--git-dir", path, "rev-parse", "--is-bare-repository")
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("rev-parse --is-bare-repository: %v: %s", err, output)
	}
	if strings.TrimSpace(string(output)) != "true" {
		t.Fatalf("is-bare-repository = %q, want true", strings.TrimSpace(string(output)))
	}
}

func TestInitBareRejectsExistingPathAndInvalidArguments(t *testing.T) {
	gitRoot := filepath.Join(t.TempDir(), "git")
	if _, err := InitBare(context.Background(), gitRoot, 1, "main"); err != nil {
		t.Fatalf("first InitBare: %v", err)
	}
	if _, err := InitBare(context.Background(), gitRoot, 1, "main"); err == nil {
		t.Fatal("expected error for existing bare repository path")
	}
	if _, err := InitBare(context.Background(), "", 2, "main"); err == nil {
		t.Fatal("expected error for empty git root")
	}
	if _, err := InitBare(context.Background(), gitRoot, 0, "main"); err == nil {
		t.Fatal("expected error for non-positive repository id")
	}
	if _, err := InitBare(context.Background(), gitRoot, 3, "bad branch"); err == nil {
		t.Fatal("expected error for invalid branch name")
	}
}
