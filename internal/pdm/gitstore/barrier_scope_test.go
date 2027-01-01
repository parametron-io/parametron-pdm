package gitstore

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"parametron/internal/pdm/refbarrier"
)

func TestCreateCloneFetchDoNotWaitForRefBarrier(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	gitRoot := filepath.Join(root, "git")
	sourceDir, err := InitBare(ctx, filepath.Join(root, "source", "1.git"), 1, "main")
	if err != nil {
		t.Fatalf("InitBare source: %v", err)
	}
	commit, _, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: sourceDir, Message: "source", IdempotencyKey: "source", AuthorDate: time.Now().UTC(),
		Changes: []CommitChange{{Path: "file.txt", Action: "add", Content: []byte("data\n")}},
	})
	if err != nil {
		t.Fatalf("BuildCommit: %v", err)
	}
	if err := UpdateRefCAS(ctx, sourceDir, "main", commit, ""); err != nil {
		t.Fatalf("UpdateRefCAS: %v", err)
	}
	release := refbarrier.Lock(gitRoot)
	done := make(chan error, 1)
	go func() {
		initDir, err := InitBareAt(ctx, filepath.Join(gitRoot, "1.git"), "main")
		if err != nil {
			done <- err
			return
		}
		clonedDir, err := CloneBare(ctx, gitRoot, 2, sourceDir)
		if err != nil {
			done <- err
			return
		}
		_, err = FetchBranch(ctx, clonedDir, sourceDir, "main")
		if err != nil {
			done <- err
			return
		}
		_ = initDir
		done <- nil
	}()
	select {
	case err := <-done:
		release()
		if err != nil {
			t.Fatalf("InitBare/CloneBare/FetchBranch under barrier: %v", err)
		}
	case <-time.After(4 * time.Second):
		release()
		t.Fatal("InitBare/CloneBare/FetchBranch waited for the ref barrier")
	}
}
