package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
)

func TestCopyOnlineRepositorySkipsLocksHooksAndVanishedFiles(t *testing.T) {
	ctx := context.Background()
	sourceDir, err := gitstore.InitBare(ctx, filepath.Join(t.TempDir(), "1.git"), 1, "main")
	if err != nil {
		t.Fatalf("InitBare: %v", err)
	}
	commit, _, err := gitstore.BuildCommit(ctx, gitstore.BuildCommitParams{
		RepoDir: sourceDir, Message: "base", IdempotencyKey: "base", AuthorDate: time.Now().UTC(),
		Changes: []gitstore.CommitChange{{Path: "a.txt", Action: "add", Content: []byte("alpha\n")}},
	})
	if err != nil {
		t.Fatalf("BuildCommit: %v", err)
	}
	if err := gitstore.UpdateRefCAS(ctx, sourceDir, "main", commit, ""); err != nil {
		t.Fatalf("UpdateRefCAS: %v", err)
	}
	refs, err := gitstore.CaptureRefsDirect(ctx, sourceDir)
	if err != nil {
		t.Fatalf("CaptureRefsDirect: %v", err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "packed-refs.lock"), []byte("lock\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "config.lock"), []byte("lock\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(sourceDir, "hooks"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceDir, "hooks", "pre-commit"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	infoDir := filepath.Join(sourceDir, "info")
	if err := os.MkdirAll(infoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(infoDir, "exclude"), []byte("*.tmp\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(infoDir, "exclude.lock"), []byte("lock\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vanishingPath := filepath.Join(infoDir, "vanishes.txt")
	if err := os.WriteFile(vanishingPath, []byte("temporary\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldHook := onlineBeforeCopyFile
	onlineBeforeCopyFile = func(sourcePath, relative string) {
		if relative == "info/vanishes.txt" {
			_ = os.Remove(sourcePath)
		}
	}
	defer func() { onlineBeforeCopyFile = oldHook }()

	staging := t.TempDir()
	inventory, err := copyOnlineRepository(ctx, sourceDir, staging, "git/1.git", 1, refs)
	if err != nil {
		t.Fatalf("copyOnlineRepository: %v", err)
	}
	seen := map[string]bool{}
	for _, file := range inventory.Files {
		seen[file.Path] = true
		if strings.HasSuffix(file.Path, ".lock") {
			t.Fatalf("copied lock file %q", file.Path)
		}
		if strings.HasPrefix(file.Path, "hooks/") {
			t.Fatalf("copied hooks file %q", file.Path)
		}
		if file.Path == "info/vanishes.txt" {
			t.Fatalf("recorded vanished file")
		}
	}
	for _, required := range []string{"HEAD", "config", "info/exclude", "refs/heads/main"} {
		if !seen[required] {
			t.Fatalf("missing copied file %q in %+v", required, seen)
		}
	}
	destRoot := filepath.Join(staging, "git", "1.git")
	walkErr := filepath.WalkDir(destRoot, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		relative, _ := filepath.Rel(destRoot, path)
		if strings.HasSuffix(relative, ".lock") || strings.HasPrefix(filepath.ToSlash(relative), "hooks/") || relative == "info/vanishes.txt" {
			return fmt.Errorf("unexpected copied file %s", relative)
		}
		return nil
	})
	if walkErr != nil {
		t.Fatal(walkErr)
	}
	gotRefs, err := gitstore.ListRefs(ctx, destRoot)
	if err != nil {
		t.Fatalf("ListRefs copied repo: %v", err)
	}
	if len(gotRefs) != len(refs) || gotRefs[0] != refs[0] {
		t.Fatalf("refs copied=%+v want=%+v", gotRefs, refs)
	}
}

func TestFullDiskErrorsAlwaysMapToNotEnoughSpace(t *testing.T) {
	cases := []error{
		syscall.ENOSPC,
		fmt.Errorf("write snapshot: %w", syscall.ENOSPC),
		errors.New("database or disk is full (13)"),
		errors.New("No space left on device"),
	}
	for _, err := range cases {
		if code := model.Code(wrapBackupError(err)); code != "not_enough_space" {
			t.Fatalf("wrapBackupError(%v) code=%q", err, code)
		}
		if code := model.Code(writeBackupFailure(err, nil)); code != "not_enough_space" {
			t.Fatalf("writeBackupFailure(%v) code=%q", err, code)
		}
	}
	notFull := wrapBackupError(errors.New("some other error"))
	if model.Code(notFull) != "backup_operation_failed" {
		t.Fatalf("unexpected non-full-disk mapping: %v", notFull)
	}
}
