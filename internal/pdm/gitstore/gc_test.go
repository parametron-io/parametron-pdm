package gitstore

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeLooseBlobForTest(t *testing.T, repoDir string, payload []byte) {
	t.Helper()
	header := fmt.Sprintf("blob %d\x00", len(payload))
	raw := append([]byte(header), payload...)
	sum := sha1.Sum(raw)
	hexDigest := hex.EncodeToString(sum[:])
	dir := filepath.Join(repoDir, "objects", hexDigest[:2])
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir object dir: %v", err)
	}
	var compressed bytes.Buffer
	writer := zlib.NewWriter(&compressed)
	if _, err := writer.Write(raw); err != nil {
		t.Fatalf("compress object: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close object: %v", err)
	}
	path := filepath.Join(dir, hexDigest[2:])
	if err := os.WriteFile(path, compressed.Bytes(), 0o444); err != nil {
		t.Fatalf("write object: %v", err)
	}
}

func TestFetchBranchNeverAutoGarbageCollectsDanglingCommit(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	repoDir, err := InitBare(ctx, filepath.Join(root, "target"), 1, "main")
	if err != nil {
		t.Fatalf("InitBare target: %v", err)
	}
	sourceDir, err := InitBare(ctx, filepath.Join(root, "source"), 2, "main")
	if err != nil {
		t.Fatalf("InitBare source: %v", err)
	}
	now := time.Now().UTC()
	oldCommit, _, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: repoDir, Message: "old dangling", IdempotencyKey: "dangling", AuthorDate: now,
		Changes: []CommitChange{{Path: "old.txt", Action: "add", Content: []byte("old\n")}},
	})
	if err != nil {
		t.Fatalf("BuildCommit old: %v", err)
	}
	if err := UpdateRefCAS(ctx, repoDir, "old", oldCommit, ""); err != nil {
		t.Fatalf("create old ref: %v", err)
	}
	if err := DeleteRefCAS(ctx, repoDir, "old", oldCommit); err != nil {
		t.Fatalf("delete old ref: %v", err)
	}
	sourceCommit, _, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: sourceDir, Message: "source", IdempotencyKey: "source", AuthorDate: now,
		Changes: []CommitChange{{Path: "new.txt", Action: "add", Content: []byte("new\n")}},
	})
	if err != nil {
		t.Fatalf("BuildCommit source: %v", err)
	}
	if err := UpdateRefCAS(ctx, sourceDir, "main", sourceCommit, ""); err != nil {
		t.Fatalf("update source ref: %v", err)
	}
	// Push loose object count above Git's gc.autoThreshold (6700).
	for i := 0; i < 7500; i++ {
		writeLooseBlobForTest(t, repoDir, []byte(fmt.Sprintf("loose-object-%d", i)))
	}
	oldTime := time.Now().Add(-30 * 24 * time.Hour)
	entries, err := os.ReadDir(filepath.Join(repoDir, "objects"))
	if err != nil {
		t.Fatalf("read objects: %v", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() || len(entry.Name()) != 2 {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(repoDir, "objects", entry.Name()))
		for _, file := range files {
			path := filepath.Join(repoDir, "objects", entry.Name(), file.Name())
			_ = os.Chtimes(path, oldTime, oldTime)
		}
	}
	if _, err := FetchBranch(ctx, repoDir, sourceDir, "main"); err != nil {
		t.Fatalf("FetchBranch: %v", err)
	}
	exists, err := CommitExists(ctx, repoDir, oldCommit)
	if err != nil || !exists {
		t.Fatalf("dangling commit after fetch exists=%v err=%v (fetch must never gc/prune old commits)", exists, err)
	}
}
