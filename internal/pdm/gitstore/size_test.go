package gitstore

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestReachableObjectSizeTracksRefsAndBranchDeletion(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repoDir, err := InitBare(ctx, root, 1, "main")
	if err != nil {
		t.Fatalf("InitBare: %v", err)
	}
	empty, err := ReachableObjectSize(ctx, repoDir)
	if err != nil || empty != 0 {
		t.Fatalf("empty size=%d err=%v, want 0", empty, err)
	}
	now := time.Now().UTC()
	commit, _, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: repoDir, Message: "initial", IdempotencyKey: "size-1", AuthorDate: now,
		Changes: []CommitChange{{Path: "a.txt", Action: "add", Content: []byte("hello world\n")}},
	})
	if err != nil {
		t.Fatalf("BuildCommit: %v", err)
	}
	if err := UpdateRefCAS(ctx, repoDir, "main", commit, ""); err != nil {
		t.Fatalf("UpdateRefCAS main: %v", err)
	}
	mainSize, err := ReachableObjectSize(ctx, repoDir)
	if err != nil || mainSize == 0 {
		t.Fatalf("main size=%d err=%v", mainSize, err)
	}
	// Create a branch with a unique large blob; reachable size grows, deleting
	// the branch drops it again.
	if err := UpdateRefCAS(ctx, repoDir, "feature", commit, ""); err != nil {
		t.Fatalf("UpdateRefCAS feature: %v", err)
	}
	large := make([]byte, 4096)
	for i := range large {
		large[i] = byte('a' + i%26)
	}
	featureCommit, _, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: repoDir, Parent: commit, Message: "feature", IdempotencyKey: "size-2", AuthorDate: now,
		Changes: []CommitChange{{Path: "b.txt", Action: "add", Content: large}},
	})
	if err != nil {
		t.Fatalf("BuildCommit feature: %v", err)
	}
	if err := UpdateRefCAS(ctx, repoDir, "feature", featureCommit, commit); err != nil {
		t.Fatalf("UpdateRefCAS feature commit: %v", err)
	}
	featureSize, err := ReachableObjectSize(ctx, repoDir)
	if err != nil || featureSize <= mainSize {
		t.Fatalf("feature size=%d main=%d err=%v", featureSize, mainSize, err)
	}
	if err := DeleteRefCAS(ctx, repoDir, "feature", featureCommit); err != nil {
		t.Fatalf("DeleteRefCAS: %v", err)
	}
	afterDelete, err := ReachableObjectSize(ctx, repoDir)
	if err != nil || afterDelete != mainSize {
		t.Fatalf("after delete size=%d want %d err=%v", afterDelete, mainSize, err)
	}
	if err := os.RemoveAll(filepath.Join(root, "missing")); err != nil {
		t.Fatal(err)
	}
	if missing, err := ReachableObjectSize(ctx, filepath.Join(root, "missing")); err != nil || missing != 0 {
		t.Fatalf("missing repo size=%d err=%v", missing, err)
	}
}
