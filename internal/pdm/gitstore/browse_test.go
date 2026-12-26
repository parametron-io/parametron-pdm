package gitstore

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestBrowseCommitMetadataChangedPathsAndBinaryAwareDiff(t *testing.T) {
	ctx := context.Background()
	repoDir := newBare(t, 7)
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	text1 := []byte("alpha\nbeta\n")
	text2 := []byte("alpha\nbeta changed\n")
	binary1 := []byte{0x00, 0x01, 0x02, 0x03}
	binary2 := []byte{0x00, 0x01, 0x09}
	commit1, _, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: repoDir, IdempotencyKey: "intent-1", AuthorDate: at,
		Message: "initial message\n\nbody line",
		Changes: []CommitChange{
			{Path: "docs/a.txt", Action: "add", Content: text1, SHA256: digest(text1)},
			{Path: "bin/b.bin", Action: "add", Content: binary1, SHA256: digest(binary1)},
		},
	})
	if err != nil {
		t.Fatalf("BuildCommit initial: %v", err)
	}
	if err := UpdateRefCAS(ctx, repoDir, "main", commit1, ""); err != nil {
		t.Fatalf("UpdateRefCAS: %v", err)
	}
	at2 := at.Add(time.Minute)
	commit2, _, err := BuildCommit(ctx, BuildCommitParams{
		RepoDir: repoDir, Parent: commit1, IdempotencyKey: "intent-2", AuthorDate: at2,
		Changes: []CommitChange{
			{Path: "docs/a.txt", Action: "modify", Content: text2, SHA256: digest(text2)},
			{Path: "bin/b.bin", Action: "modify", Content: binary2, SHA256: digest(binary2)},
			{Path: "docs/new.txt", Action: "add", Content: []byte("new\n"), SHA256: digest([]byte("new\n"))},
		},
	})
	if err != nil {
		t.Fatalf("BuildCommit second: %v", err)
	}
	if err := UpdateRefCAS(ctx, repoDir, "main", commit2, commit1); err != nil {
		t.Fatalf("UpdateRefCAS second: %v", err)
	}

	// Tree metadata and binary detection resolve LFS pointers to real content identity.
	fileMeta, err := FileMetadataAtCommit(ctx, repoDir, commit2, "docs/a.txt")
	if err != nil || fileMeta.SHA256 != digest(text2) || fileMeta.SizeBytes != int64(len(text2)) || fileMeta.Binary {
		t.Fatalf("text file metadata = %+v err=%v", fileMeta, err)
	}
	binaryMeta, err := FileMetadataAtCommit(ctx, repoDir, commit2, "bin/b.bin")
	if err != nil || binaryMeta.SHA256 != digest(binary2) || binaryMeta.SizeBytes != int64(len(binary2)) || !binaryMeta.Binary {
		t.Fatalf("binary file metadata = %+v err=%v", binaryMeta, err)
	}
	if _, err := FileMetadataAtCommit(ctx, repoDir, commit2, "docs/missing.txt"); !errors.Is(err, ErrPathNotFound) {
		t.Fatalf("missing path err = %v", err)
	}
	if _, err := FileMetadataAtCommit(ctx, repoDir, commit2, "../escape"); !errors.Is(err, ErrPathNotFound) {
		t.Fatalf("traversal path err = %v", err)
	}

	meta, err := GetCommit(ctx, repoDir, commit2)
	if err != nil || meta.SHA != commit2 || len(meta.Parents) != 1 || meta.Parents[0] != commit1 ||
		meta.AuthorName != CommitAuthorName || meta.AuthorEmail != CommitAuthorEmail ||
		meta.AuthoredAt != at2.UTC().Format(time.RFC3339) || meta.Subject != "checkin: intent-2" ||
		!strings.Contains(meta.Message, "Parametron-Intent: intent-2") {
		t.Fatalf("GetCommit = %+v err=%v", meta, err)
	}
	if _, err := GetCommit(ctx, repoDir, "bad"); err == nil {
		t.Fatal("invalid commit id accepted")
	}
	if _, err := GetCommit(ctx, repoDir, strings.Repeat("a", 40)); !errors.Is(err, ErrCommitNotFound) {
		t.Fatalf("missing commit err = %v", err)
	}

	commits, total, err := ListCommits(ctx, repoDir, commit2, 1, 0)
	if err != nil || total != 2 || len(commits) != 1 || commits[0].SHA != commit2 {
		t.Fatalf("ListCommits page0 = %+v total=%d err=%v", commits, total, err)
	}
	commits, total, err = ListCommits(ctx, repoDir, commit2, 1, 1)
	if err != nil || total != 2 || len(commits) != 1 || commits[0].SHA != commit1 || len(commits[0].Parents) != 0 {
		t.Fatalf("ListCommits page1 = %+v total=%d err=%v", commits, total, err)
	}
	if _, _, err = ListCommits(ctx, repoDir, strings.Repeat("a", 40), 1, 0); !errors.Is(err, ErrCommitNotFound) {
		t.Fatalf("missing history commit err = %v", err)
	}

	changes, err := ListCommitFileChanges(ctx, repoDir, commit1, commit2)
	if err != nil || len(changes) != 3 {
		t.Fatalf("ListCommitFileChanges = %+v err=%v", changes, err)
	}
	if changes[0].Path != "bin/b.bin" || !changes[0].Binary || changes[0].ChangeType != "modified" ||
		changes[0].Old.SHA256 != digest(binary1) || changes[0].New.SHA256 != digest(binary2) ||
		changes[1].Path != "docs/a.txt" || changes[1].Binary || changes[1].ChangeType != "modified" ||
		changes[2].Path != "docs/new.txt" || changes[2].ChangeType != "added" || changes[2].Old != nil {
		t.Fatalf("unexpected changes: %+v", changes)
	}
	rootChanges, err := ListCommitFileChanges(ctx, repoDir, "", commit1)
	if err != nil || len(rootChanges) != 2 {
		t.Fatalf("root changes = %+v err=%v", rootChanges, err)
	}
	for _, change := range rootChanges {
		if change.ChangeType != "added" || change.Old != nil || change.New == nil {
			t.Fatalf("root change = %+v", change)
		}
	}

	textDiff, err := CommitFileDiffText(ctx, repoDir, commit1, commit2, "docs/a.txt")
	if err != nil || !strings.Contains(textDiff, "-beta") || !strings.Contains(textDiff, "+beta changed") {
		t.Fatalf("text diff = %q err=%v", textDiff, err)
	}
	rootTextDiff, err := CommitFileDiffText(ctx, repoDir, "", commit1, "docs/a.txt")
	if err != nil || !strings.Contains(rootTextDiff, "+alpha") || !strings.Contains(rootTextDiff, "+beta") {
		t.Fatalf("root text diff = %q err=%v", rootTextDiff, err)
	}
}

func TestValidCommitIDAndBrowsePathConfinement(t *testing.T) {
	if !ValidCommitID(strings.Repeat("a", 40)) || ValidCommitID("short") || ValidCommitID(strings.Repeat("A", 40)) {
		t.Fatal("ValidCommitID mismatch")
	}
	for _, path := range []string{"", ".", "..", "../a", "a/../b", "a//b", "/a", "a/", "a\\b", "a\nb"} {
		if err := validateBrowsePath(path); err == nil {
			t.Fatalf("validateBrowsePath(%q) expected error", path)
		}
	}
	if err := validateBrowsePath("docs/a.txt"); err != nil {
		t.Fatalf("valid browse path rejected: %v", err)
	}
}
