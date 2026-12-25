package gitstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func digest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func newBare(t *testing.T, id int64) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "git")
	path, err := InitBare(context.Background(), root, id, "main")
	if err != nil {
		t.Fatalf("InitBare: %v", err)
	}
	return path
}

func TestBuildCommitInitialModifyDeleteAndTreeIdentity(t *testing.T) {
	ctx := context.Background()
	repoDir := newBare(t, 1)
	at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	textA := []byte("alpha\n")
	binary := []byte{0x00, 0x01, 0xff, 0x10}

	commit1, tree1, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir:        repoDir,
		Parent:         "",
		IdempotencyKey: "intent-1",
		AuthorDate:     at,
		Changes: []CommitChange{
			{Path: "src/a.txt", Action: "add", Content: textA, SHA256: digest(textA)},
			{Path: "bin/data.bin", Action: "add", Content: binary, SHA256: digest(binary)},
		},
	})
	if err != nil {
		t.Fatalf("BuildCommit initial: %v", err)
	}
	if tree1 == "" || commit1 == "" {
		t.Fatal("expected commit and tree ids")
	}
	if err := UpdateRefCAS(ctx, repoDir, "main", commit1, ""); err != nil {
		t.Fatalf("UpdateRefCAS create: %v", err)
	}
	head, exists, err := Head(ctx, repoDir, "main")
	if err != nil || !exists || head != commit1 {
		t.Fatalf("Head = %q exists=%v err=%v, want %q", head, exists, err, commit1)
	}

	files, err := ListTreeFiles(ctx, repoDir, commit1)
	if err != nil {
		t.Fatalf("ListTreeFiles: %v", err)
	}
	if len(files) != 2 {
		t.Fatalf("files = %+v", files)
	}
	if files[0].Path != "bin/data.bin" || files[0].SHA256 != digest(binary) || files[0].SizeBytes != int64(len(binary)) {
		t.Fatalf("binary tree file: %+v", files[0])
	}
	if files[1].Path != "src/a.txt" || files[1].SHA256 != digest(textA) || files[1].SizeBytes != int64(len(textA)) {
		t.Fatalf("text tree file: %+v", files[1])
	}

	// Binary content is stored in Git as an LFS-style pointer; text is stored raw.
	lsTree, err := runGit(ctx, repoDir, nil, nil, "ls-tree", "-r", commit1)
	if err != nil {
		t.Fatalf("ls-tree: %v", err)
	}
	var binaryBlob string
	for _, line := range strings.Split(strings.TrimSpace(string(lsTree.stdout)), "\n") {
		if strings.Contains(line, "bin/data.bin") {
			binaryBlob = strings.Fields(line)[2]
		}
	}
	if binaryBlob == "" {
		t.Fatal("binary blob not found")
	}
	blob, err := runGit(ctx, repoDir, nil, nil, "cat-file", "blob", binaryBlob)
	if err != nil {
		t.Fatalf("cat-file blob: %v", err)
	}
	wantPointer := "version https://git-lfs.github.com/spec/v1\noid sha256:" + digest(binary) + "\nsize 4\n"
	if string(blob.stdout) != wantPointer {
		t.Fatalf("binary blob = %q, want pointer %q", blob.stdout, wantPointer)
	}

	// Deterministic commit identity: the same inputs on an independent repo
	// produce the same commit SHA.
	otherRepo := newBare(t, 2)
	commitOther, _, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir:        otherRepo,
		Parent:         "",
		IdempotencyKey: "intent-1",
		AuthorDate:     at,
		Changes: []CommitChange{
			{Path: "bin/data.bin", Action: "add", Content: binary, SHA256: digest(binary)},
			{Path: "src/a.txt", Action: "add", Content: textA, SHA256: digest(textA)},
		},
	})
	if err != nil {
		t.Fatalf("BuildCommit on other repo: %v", err)
	}
	if commitOther != commit1 {
		t.Fatalf("commit identity is not deterministic: %q != %q", commitOther, commit1)
	}

	// Modify a and delete the binary.
	textA2 := []byte("alpha v2\n")
	commit2, _, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir:        repoDir,
		Parent:         commit1,
		IdempotencyKey: "intent-2",
		AuthorDate:     at.Add(time.Minute),
		Changes: []CommitChange{
			{Path: "src/a.txt", Action: "modify", Content: textA2, SHA256: digest(textA2)},
			{Path: "bin/data.bin", Action: "delete"},
		},
	})
	if err != nil {
		t.Fatalf("BuildCommit modify/delete: %v", err)
	}
	if err := UpdateRefCAS(ctx, repoDir, "main", commit2, commit1); err != nil {
		t.Fatalf("UpdateRefCAS modify: %v", err)
	}
	paths, err := ListTreePaths(ctx, repoDir, commit2)
	if err != nil {
		t.Fatalf("ListTreePaths: %v", err)
	}
	if len(paths) != 1 || paths[0] != "src/a.txt" {
		t.Fatalf("paths after delete = %v", paths)
	}
	files2, err := ListTreeFiles(ctx, repoDir, commit2)
	if err != nil {
		t.Fatalf("ListTreeFiles after modify: %v", err)
	}
	if len(files2) != 1 || files2[0].SHA256 != digest(textA2) {
		t.Fatalf("files after modify = %+v", files2)
	}

	changed, err := ChangedPaths(ctx, repoDir, commit1, commit2)
	if err != nil {
		t.Fatalf("ChangedPaths: %v", err)
	}
	if len(changed) != 2 || changed[0] != "bin/data.bin" || changed[1] != "src/a.txt" {
		t.Fatalf("changed = %v", changed)
	}
	ancestor, err := IsAncestor(ctx, repoDir, commit1, commit2)
	if err != nil || !ancestor {
		t.Fatalf("IsAncestor = %v, %v", ancestor, err)
	}
	notAncestor, err := IsAncestor(ctx, repoDir, commit2, commit1)
	if err != nil || notAncestor {
		t.Fatalf("reverse IsAncestor = %v, %v", notAncestor, err)
	}

	found, err := FindCommitByIntent(ctx, repoDir, "main", "intent-2")
	if err != nil || found != commit2 {
		t.Fatalf("FindCommitByIntent = %q, %v", found, err)
	}
	missing, err := FindCommitByIntent(ctx, repoDir, "main", "missing")
	if err != nil || missing != "" {
		t.Fatalf("FindCommitByIntent missing = %q, %v", missing, err)
	}

	if err := UpdateRefCAS(ctx, repoDir, "main", commit2, commit1); err == nil {
		t.Fatal("expected CAS failure for stale expected ref")
	}
	if head, _, err := Head(ctx, repoDir, "main"); err != nil || head != commit2 {
		t.Fatalf("head changed after failed CAS: %q, %v", head, err)
	}
	if exists, err := CommitExists(ctx, repoDir, commit1); err != nil || !exists {
		t.Fatalf("CommitExists(commit1) = %v, %v", exists, err)
	}
	if exists, err := CommitExists(ctx, repoDir, strings.Repeat("a", 40)); err != nil || exists {
		t.Fatalf("CommitExists(missing) = %v, %v", exists, err)
	}
}

func TestHeadOnEmptyRepositoryIsUnborn(t *testing.T) {
	repoDir := newBare(t, 1)
	commit, exists, err := Head(context.Background(), repoDir, "main")
	if err != nil || exists || commit != "" {
		t.Fatalf("Head = %q, %v, %v", commit, exists, err)
	}
	paths, err := ListTreePaths(context.Background(), repoDir, "")
	if err != nil || len(paths) != 0 {
		t.Fatalf("ListTreePaths empty = %v, %v", paths, err)
	}
	files, err := ListTreeFiles(context.Background(), repoDir, "")
	if err != nil || len(files) != 0 {
		t.Fatalf("ListTreeFiles empty = %v, %v", files, err)
	}
}

func TestBareRepoExistsOnMain(t *testing.T) {
	repoDir := newBare(t, 7)
	if !strings.HasSuffix(repoDir, "/7.git") {
		t.Fatalf("unexpected bare path %q", repoDir)
	}
	if _, err := os.Stat(filepath.Join(repoDir, "HEAD")); err != nil {
		t.Fatalf("HEAD missing: %v", err)
	}
	if err := UpdateRefCAS(context.Background(), repoDir, "main", strings.Repeat("a", 40), ""); err == nil {
		t.Fatal("expected update-ref failure for commit object that does not exist")
	}
	if err := UpdateRefCAS(context.Background(), repoDir, "main", "", ""); err == nil {
		t.Fatal("expected invalid commit error")
	}
}

func TestBarePathIsDeterministic(t *testing.T) {
	if got := BarePath("/data/git", 42); got != filepath.Join("/data/git", "42.git") {
		t.Fatalf("BarePath = %q", got)
	}
	if _, err := os.Stat(newBare(t, 9)); err != nil {
		t.Fatalf("newBare returned missing path: %v", err)
	}
}
