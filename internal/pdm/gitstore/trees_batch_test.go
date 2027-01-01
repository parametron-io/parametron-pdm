package gitstore

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func TestListTreeFilesAtObjectsMatchesSingleTreeAndDeduplicates(t *testing.T) {
	ctx := context.Background()
	repoDir, err := InitBare(ctx, filepath.Join(t.TempDir(), "repo"), 1, "main")
	if err != nil {
		t.Fatalf("InitBare: %v", err)
	}
	now := time.Now().UTC()
	commit, _, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: repoDir, Message: "base", IdempotencyKey: "base", AuthorDate: now,
		Changes: []CommitChange{
			{Path: "a.txt", Action: "add", Content: []byte("alpha\n")},
			{Path: "dir/b.txt", Action: "add", Content: []byte("beta\n")},
		},
	})
	if err != nil {
		t.Fatalf("BuildCommit: %v", err)
	}
	if err := UpdateRefCAS(ctx, repoDir, "main", commit, ""); err != nil {
		t.Fatalf("UpdateRefCAS: %v", err)
	}
	want, err := ListTreeFiles(ctx, repoDir, commit)
	if err != nil {
		t.Fatalf("ListTreeFiles: %v", err)
	}
	got, err := ListTreeFilesAtObjects(ctx, repoDir, []string{commit, commit})
	if err != nil {
		t.Fatalf("ListTreeFilesAtObjects: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got=%+v want=%+v", got, want)
	}
}

func TestListTreeFilesAtObjectsFourBranches1000Files(t *testing.T) {
	ctx := context.Background()
	repoDir, err := InitBare(ctx, filepath.Join(t.TempDir(), "repo"), 1, "main")
	if err != nil {
		t.Fatalf("InitBare: %v", err)
	}
	now := time.Now().UTC()
	changes := make([]CommitChange, 0, 1000)
	for i := 0; i < 1000; i++ {
		changes = append(changes, CommitChange{
			Path:    fmt.Sprintf("files/file-%04d.txt", i),
			Action:  "add",
			Content: []byte(fmt.Sprintf("content-%04d\n", i)),
		})
	}
	baseCommit, tree, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: repoDir, Message: "base", IdempotencyKey: "base-1000", AuthorDate: now,
		Changes: changes,
	})
	if err != nil {
		t.Fatalf("BuildCommit 1000 files: %v", err)
	}
	env := []string{
		"GIT_AUTHOR_NAME=Parametron PDM", "GIT_AUTHOR_EMAIL=pdm@parametron.local",
		"GIT_COMMITTER_NAME=Parametron PDM", "GIT_COMMITTER_EMAIL=pdm@parametron.local",
		"GIT_AUTHOR_DATE=2027-01-01T00:00:00 +0000", "GIT_COMMITTER_DATE=2027-01-01T00:00:00 +0000",
	}
	commits := []string{baseCommit}
	for i := 1; i < 4; i++ {
		result, err := runGit(ctx, repoDir, env, nil, "commit-tree", tree, "-m", fmt.Sprintf("branch %d same tree", i))
		if err != nil {
			t.Fatalf("commit-tree %d: %v", i, err)
		}
		commit := string(result.stdout)
		commit = commit[:len(commit)-1]
		if !gitObjectIDPattern.MatchString(commit) {
			t.Fatalf("unexpected commit %q", commit)
		}
		commits = append(commits, commit)
	}
	if err := UpdateRefCAS(ctx, repoDir, "b0", commits[0], ""); err != nil {
		t.Fatalf("update b0: %v", err)
	}
	for i := 1; i < 4; i++ {
		if err := UpdateRefCAS(ctx, repoDir, fmt.Sprintf("b%d", i), commits[i], ""); err != nil {
			t.Fatalf("update b%d: %v", i, err)
		}
	}
	start := time.Now()
	files, err := ListTreeFilesAtObjects(ctx, repoDir, commits)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("ListTreeFilesAtObjects: %v", err)
	}
	if len(files) != 1000 {
		t.Fatalf("files=%d want=1000", len(files))
	}
	t.Logf("4 branches x 1,000 files: %v (one cat-file --batch, each commit/tree/blob read once)", elapsed)
	if elapsed > 3*time.Second {
		t.Fatalf("4 branches x 1,000 files took %v; expected batched read well below 3s", elapsed)
	}
}
