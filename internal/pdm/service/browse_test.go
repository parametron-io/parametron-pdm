package service_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/url"
	"strings"
	"testing"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func browseDigest(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func checkinBrowseFiles(t *testing.T, fx fixture, actor model.User, repoID int64, base, key string, files map[string][]byte, deletes []string) service.CheckinResult {
	t.Helper()
	ctx := context.Background()
	changes := make([]model.CheckinChange, 0, len(files)+len(deletes))
	lockPaths := make([]string, 0, len(files)+len(deletes))
	for path := range files {
		lockPaths = append(lockPaths, path)
	}
	lockPaths = append(lockPaths, deletes...)
	checkout, err := fx.service.Checkout(ctx, actor, repoID, service.CheckoutInput{Paths: lockPaths}, apiMeta())
	if err != nil {
		t.Fatalf("Checkout browse %s: %v", key, err)
	}
	for path, content := range files {
		digest := browseDigest(content)
		if _, err := fx.objects.Put(ctx, digest, bytes.NewReader(content)); err != nil {
			t.Fatalf("put object %s: %v", path, err)
		}
		action := "add"
		if base != "" {
			// Caller supplies whether path existed via action hint below; default modify
			// unless the path is new (docs/new.txt handled by caller map convention).
			if path != "docs/new.txt" {
				action = "modify"
			}
		}
		changes = append(changes, model.CheckinChange{Path: path, Action: action, SHA256: digest})
	}
	for _, path := range deletes {
		changes = append(changes, model.CheckinChange{Path: path, Action: "delete"})
	}
	result, err := fx.service.Checkin(ctx, actor, repoID, service.CheckinInput{
		BaseCommitSHA: base, IdempotencyKey: key, Changes: changes,
	}, apiMeta())
	if err != nil {
		t.Fatalf("Checkin %s: %v", key, err)
	}
	if checkout.LockGroupID != "" {
		if _, err := fx.service.ReleaseLockGroup(ctx, actor, repoID, checkout.LockGroupID, apiMeta()); err != nil {
			t.Fatalf("ReleaseLockGroup %s: %v", key, err)
		}
	}
	return result
}

func TestRepositoryBrowseTreeFilesCommitHistoryAndDiffs(t *testing.T) {
	fx, owner, alice, bob, dave, repo := workItemFixture(t)
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	ctx := context.Background()
	readme1 := []byte("line one\nline two\n")
	spec1 := []byte("spec v1\n")
	main1 := []byte("main v1\n")
	logo1 := []byte{0x89, 'P', 'N', 'G', 0x00, 0x01, 0x02, 0x03}
	commit1 := checkinBrowseFiles(t, fx, alice, repo.ID, "", "browse-commit-1", map[string][]byte{
		"docs/readme.md":       readme1,
		"docs/nested/spec.txt": spec1,
		"src/main.txt":         main1,
		"assets/logo.bin":      logo1,
	}, nil)
	readme2 := []byte("line one\nline two changed\n")
	logo2 := []byte{0x89, 'P', 'N', 'G', 0x00, 0x09}
	newFile := []byte("new file\n")
	commit2 := checkinBrowseFiles(t, fx, alice, repo.ID, commit1.CommitSHA, "browse-commit-2", map[string][]byte{
		"docs/readme.md":  readme2,
		"assets/logo.bin": logo2,
		"docs/new.txt":    newFile,
	}, []string{"src/main.txt"})

	// Tree listing root non-recursive: deterministic directory/file entries + pagination.
	tree, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{})
	if err != nil {
		t.Fatalf("ListRepositoryTree root: %v", err)
	}
	if tree.RepoID != repo.ID || tree.Branch != repo.DefaultBranch || tree.CommitSHA != commit2.CommitSHA ||
		tree.Path != "" || tree.Recursive || tree.Total != 2 || len(tree.Entries) != 2 ||
		tree.Limit != service.RepoTreeLimitDefault || tree.Offset != 0 {
		t.Fatalf("unexpected root tree: %+v", tree)
	}
	if tree.Entries[0].Path != "assets" || tree.Entries[0].Type != "directory" ||
		tree.Entries[1].Path != "docs" || tree.Entries[1].Type != "directory" {
		t.Fatalf("root entries not sorted directories: %+v", tree.Entries)
	}
	page, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Limit: 1, Offset: 0})
	if err != nil || page.Total != 2 || len(page.Entries) != 1 || page.Entries[0].Path != "assets" {
		t.Fatalf("root page0 = %+v err=%v", page, err)
	}
	page2, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Limit: 1, Offset: 1})
	if err != nil || page2.Total != 2 || len(page2.Entries) != 1 || page2.Entries[0].Path != "docs" {
		t.Fatalf("root page1 = %+v err=%v", page2, err)
	}
	// Directory browsing + recursive flat file listing + historical commit tree.
	docs, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Path: "docs"})
	if err != nil || docs.Path != "docs" || docs.Total != 3 || len(docs.Entries) != 3 {
		t.Fatalf("docs tree = %+v err=%v", docs, err)
	}
	if docs.Entries[0].Path != "docs/nested" || docs.Entries[0].Type != "directory" ||
		docs.Entries[1].Path != "docs/new.txt" || docs.Entries[1].Type != "file" ||
		docs.Entries[2].Path != "docs/readme.md" || docs.Entries[2].Type != "file" ||
		docs.Entries[2].SHA256 != browseDigest(readme2) || docs.Entries[2].SizeBytes == nil || *docs.Entries[2].SizeBytes != int64(len(readme2)) {
		t.Fatalf("docs entries = %+v", docs.Entries)
	}
	recursive, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Recursive: true})
	if err != nil || recursive.Total != 4 || len(recursive.Entries) != 4 {
		t.Fatalf("recursive tree = %+v err=%v", recursive, err)
	}
	wantPaths := []string{"assets/logo.bin", "docs/nested/spec.txt", "docs/new.txt", "docs/readme.md"}
	for i, want := range wantPaths {
		if recursive.Entries[i].Path != want || recursive.Entries[i].Type != "file" {
			t.Fatalf("recursive entries[%d] = %+v want path=%s", i, recursive.Entries[i], want)
		}
	}
	oldTree, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Commit: commit1.CommitSHA, Recursive: true})
	if err != nil || len(oldTree.Entries) != 4 {
		t.Fatalf("commit1 tree = %+v err=%v", oldTree, err)
	}
	for _, entry := range oldTree.Entries {
		if entry.Path == "src/main.txt" {
			// present in old commit
			goto oldTreeOK
		}
	}
	t.Fatal("commit1 tree missing deleted src/main.txt")
oldTreeOK:
	emptyPathTree, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Path: "missing-dir"})
	if err != nil || emptyPathTree.Total != 0 || len(emptyPathTree.Entries) != 0 {
		t.Fatalf("missing dir tree = %+v err=%v", emptyPathTree, err)
	}

	// File metadata + presigned download content, binary detection, historical path.
	readmeMeta, err := fx.service.GetRepositoryFile(ctx, bob, repo.ID, "", commit2.CommitSHA, "docs/readme.md")
	if err != nil || readmeMeta.SHA256 != browseDigest(readme2) || readmeMeta.SizeBytes != int64(len(readme2)) ||
		readmeMeta.Binary || readmeMeta.DownloadURL == "" || readmeMeta.DownloadExpiresAt == "" || readmeMeta.CommitSHA != commit2.CommitSHA {
		t.Fatalf("readme metadata = %+v err=%v", readmeMeta, err)
	}
	downloadURL, _ := url.Parse(readmeMeta.DownloadURL)
	reader, info, err := fx.service.OpenObject(ctx, browseDigest(readme2), downloadURL.Query().Get("expires"), downloadURL.Query().Get("signature"))
	if err != nil || info.SizeBytes != int64(len(readme2)) {
		t.Fatalf("OpenObject readme = %+v err=%v", info, err)
	}
	readmeBytes, _ := io.ReadAll(reader)
	reader.Close()
	if !bytes.Equal(readmeBytes, readme2) {
		t.Fatalf("downloaded readme = %q", readmeBytes)
	}
	oldReadme, err := fx.service.GetRepositoryFile(ctx, bob, repo.ID, "", commit1.CommitSHA, "docs/readme.md")
	if err != nil || oldReadme.SHA256 != browseDigest(readme1) {
		t.Fatalf("historical readme = %+v err=%v", oldReadme, err)
	}
	binaryMeta, err := fx.service.GetRepositoryFile(ctx, bob, repo.ID, "", "", "assets/logo.bin")
	if err != nil || !binaryMeta.Binary || binaryMeta.SHA256 != browseDigest(logo2) || binaryMeta.SizeBytes != int64(len(logo2)) {
		t.Fatalf("binary metadata = %+v err=%v", binaryMeta, err)
	}
	downloadTarget, err := fx.service.GetRepositoryFileDownloadTarget(ctx, bob, repo.ID, "", commit2.CommitSHA, "assets/logo.bin")
	if err != nil || !downloadTarget.Binary || downloadTarget.DownloadURL == "" || downloadTarget.ExpiresAt == "" ||
		downloadTarget.SHA256 != browseDigest(logo2) || downloadTarget.SizeBytes != int64(len(logo2)) || downloadTarget.Path != "assets/logo.bin" {
		t.Fatalf("download target = %+v err=%v", downloadTarget, err)
	}
	// Commit list/get metadata, parents, deterministic newest-first pagination.
	history, err := fx.service.ListRepositoryCommits(ctx, bob, repo.ID, "", "", 0, 0)
	if err != nil || history.Total != 2 || len(history.Commits) != 2 || history.StartCommitSHA != commit2.CommitSHA {
		t.Fatalf("commit history = %+v err=%v", history, err)
	}
	if history.Commits[0].SHA != commit2.CommitSHA || history.Commits[1].SHA != commit1.CommitSHA ||
		len(history.Commits[0].Parents) != 1 || history.Commits[0].Parents[0] != commit1.CommitSHA ||
		len(history.Commits[1].Parents) != 0 || history.Commits[0].AuthorName != "Parametron PDM" ||
		history.Commits[0].AuthorEmail != "pdm@parametron.local" || history.Commits[0].AuthoredAt == "" ||
		history.Commits[0].CommittedAt == "" || history.Commits[0].TreeSHA == "" ||
		!strings.Contains(history.Commits[0].Message, "browse-commit-2") {
		t.Fatalf("unexpected history commits: %+v", history.Commits)
	}
	historyPage, err := fx.service.ListRepositoryCommits(ctx, bob, repo.ID, "", "", 1, 1)
	if err != nil || historyPage.Total != 2 || len(historyPage.Commits) != 1 || historyPage.Commits[0].SHA != commit1.CommitSHA {
		t.Fatalf("history page = %+v err=%v", historyPage, err)
	}
	fromCommit1, err := fx.service.ListRepositoryCommits(ctx, bob, repo.ID, "", commit1.CommitSHA, 0, 0)
	if err != nil || fromCommit1.Total != 1 || len(fromCommit1.Commits) != 1 || fromCommit1.Commits[0].SHA != commit1.CommitSHA {
		t.Fatalf("history from commit1 = %+v err=%v", fromCommit1, err)
	}
	commitMeta, err := fx.service.GetRepositoryCommit(ctx, bob, repo.ID, commit2.CommitSHA)
	if err != nil || commitMeta.SHA != commit2.CommitSHA || commitMeta.TreeSHA != history.Commits[0].TreeSHA {
		t.Fatalf("get commit = %+v err=%v", commitMeta, err)
	}

	// Changed paths for commit2 vs first parent, pagination/filter, binary flags.
	changes, err := fx.service.ListRepositoryCommitChanges(ctx, bob, repo.ID, commit2.CommitSHA, "", "", 0, 0)
	if err != nil || changes.Total != 4 || len(changes.Changes) != 4 || changes.BaseSHA != commit1.CommitSHA {
		t.Fatalf("commit changes = %+v err=%v", changes, err)
	}
	if changes.Changes[0].Path != "assets/logo.bin" || changes.Changes[0].ChangeType != "modified" || !changes.Changes[0].Binary ||
		changes.Changes[0].OldSHA256 != browseDigest(logo1) || changes.Changes[0].NewSHA256 != browseDigest(logo2) ||
		changes.Changes[0].OldSizeBytes != int64(len(logo1)) || changes.Changes[0].NewSizeBytes != int64(len(logo2)) ||
		changes.Changes[1].Path != "docs/new.txt" || changes.Changes[1].ChangeType != "added" || changes.Changes[1].Binary ||
		changes.Changes[1].OldSHA256 != "" || changes.Changes[1].NewSHA256 != browseDigest(newFile) ||
		changes.Changes[2].Path != "docs/readme.md" || changes.Changes[2].ChangeType != "modified" || changes.Changes[2].Binary ||
		changes.Changes[3].Path != "src/main.txt" || changes.Changes[3].ChangeType != "deleted" || changes.Changes[3].NewSHA256 != "" ||
		changes.Changes[3].OldSHA256 != browseDigest(main1) {
		t.Fatalf("unexpected changes: %+v", changes.Changes)
	}
	changesFiltered, err := fx.service.ListRepositoryCommitChanges(ctx, bob, repo.ID, commit2.CommitSHA, "", "docs/readme.md", 0, 0)
	if err != nil || changesFiltered.Total != 1 || len(changesFiltered.Changes) != 1 || changesFiltered.Changes[0].Path != "docs/readme.md" {
		t.Fatalf("filtered changes = %+v err=%v", changesFiltered, err)
	}
	changesPage, err := fx.service.ListRepositoryCommitChanges(ctx, bob, repo.ID, commit2.CommitSHA, "", "", 2, 1)
	if err != nil || changesPage.Total != 4 || len(changesPage.Changes) != 2 || changesPage.Changes[0].Path != "docs/new.txt" {
		t.Fatalf("changes page = %+v err=%v", changesPage, err)
	}
	rootChanges, err := fx.service.ListRepositoryCommitChanges(ctx, bob, repo.ID, commit1.CommitSHA, "", "", 0, 0)
	if err != nil || rootChanges.Total != 4 || rootChanges.BaseSHA != "" {
		t.Fatalf("root changes = %+v err=%v", rootChanges, err)
	}
	for _, change := range rootChanges.Changes {
		if change.ChangeType != "added" {
			t.Fatalf("root change %+v not added", change)
		}
	}

	// Text/binary-aware diffs for commit, root commit, compare endpoint, filter/pagination.
	diff, err := fx.service.GetRepositoryCommitDiff(ctx, bob, repo.ID, commit2.CommitSHA, "", "", 0, 0)
	if err != nil || diff.Total != 4 || len(diff.Files) != 4 || diff.BaseSHA != commit1.CommitSHA || diff.CommitSHA != commit2.CommitSHA {
		t.Fatalf("commit diff = %+v err=%v", diff, err)
	}
	if diff.Files[0].Path != "assets/logo.bin" || !diff.Files[0].Binary || diff.Files[0].Diff != "" ||
		diff.Files[0].BinarySummary != "binary files differ" || diff.Files[0].OldSHA256 != browseDigest(logo1) ||
		diff.Files[1].Path != "docs/new.txt" || diff.Files[1].Binary || !strings.Contains(diff.Files[1].Diff, "+new file") ||
		diff.Files[2].Path != "docs/readme.md" || diff.Files[2].Binary ||
		!strings.Contains(diff.Files[2].Diff, "-line two") || !strings.Contains(diff.Files[2].Diff, "+line two changed") ||
		!strings.Contains(diff.Files[2].Diff, "line one") ||
		diff.Files[3].Path != "src/main.txt" || diff.Files[3].Binary || !strings.Contains(diff.Files[3].Diff, "-main v1") {
		t.Fatalf("unexpected commit diff files: %+v", diff.Files)
	}
	rootDiff, err := fx.service.GetRepositoryCommitDiff(ctx, bob, repo.ID, commit1.CommitSHA, "", "", 0, 0)
	if err != nil || rootDiff.Total != 4 || rootDiff.BaseSHA != "" {
		t.Fatalf("root commit diff = %+v err=%v", rootDiff, err)
	}
	for _, file := range rootDiff.Files {
		if file.Path == "assets/logo.bin" {
			if !file.Binary || file.BinarySummary != "binary file added" || file.Diff != "" {
				t.Fatalf("root binary diff = %+v", file)
			}
		} else if file.Diff == "" || !strings.Contains(file.Diff, "new file mode") {
			t.Fatalf("root text diff = %+v", file)
		}
	}
	filteredDiff, err := fx.service.GetRepositoryCommitDiff(ctx, bob, repo.ID, commit2.CommitSHA, "", "docs/readme.md", 0, 0)
	if err != nil || filteredDiff.Total != 1 || len(filteredDiff.Files) != 1 || filteredDiff.Files[0].Path != "docs/readme.md" {
		t.Fatalf("filtered diff = %+v err=%v", filteredDiff, err)
	}
	noMatchDiff, err := fx.service.GetRepositoryCommitDiff(ctx, bob, repo.ID, commit2.CommitSHA, "", "docs/nested/spec.txt", 0, 0)
	if err != nil || noMatchDiff.Total != 0 || len(noMatchDiff.Files) != 0 {
		t.Fatalf("no-match diff = %+v err=%v", noMatchDiff, err)
	}
	diffPage, err := fx.service.GetRepositoryCommitDiff(ctx, bob, repo.ID, commit2.CommitSHA, "", "", 2, 1)
	if err != nil || diffPage.Total != 4 || len(diffPage.Files) != 2 || diffPage.Files[0].Path != "docs/new.txt" {
		t.Fatalf("diff page = %+v err=%v", diffPage, err)
	}
	compare, err := fx.service.CompareRepositoryCommits(ctx, bob, repo.ID, service.RepoDiffQuery{Base: commit1.CommitSHA, Head: commit2.CommitSHA})
	if err != nil || compare.Total != 4 || compare.CommitSHA != commit2.CommitSHA || compare.BaseSHA != commit1.CommitSHA ||
		len(compare.Files) != 4 || compare.Files[0].Path != "assets/logo.bin" {
		t.Fatalf("compare diff = %+v err=%v", compare, err)
	}

	// Invalid paths/commits/branches and RBAC/visibility; no locks or Git mutation.
	for _, path := range []string{"../escape", "/abs/path", "a/../b", "a\\b"} {
		if _, err := fx.service.GetRepositoryFile(ctx, bob, repo.ID, "", "", path); model.Code(err) != "invalid_path" {
			t.Fatalf("file invalid path %q code = %q", path, model.Code(err))
		}
		if _, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Path: path}); model.Code(err) != "invalid_path" {
			t.Fatalf("tree invalid path %q code = %q", path, model.Code(err))
		}
	}
	if _, err := fx.service.GetRepositoryFile(ctx, bob, repo.ID, "", "", "docs/missing.txt"); model.Code(err) != "file_not_found" {
		t.Fatalf("missing file code = %q", model.Code(err))
	}
	if _, err := fx.service.GetRepositoryFile(ctx, bob, repo.ID, "", "", "docs"); model.Code(err) != "file_not_found" {
		t.Fatalf("directory file lookup code = %q", model.Code(err))
	}
	if _, err := fx.service.GetRepositoryCommit(ctx, bob, repo.ID, "bad"); model.Code(err) != "invalid_commit" {
		t.Fatalf("invalid commit get code = %q", model.Code(err))
	}
	if _, err := fx.service.GetRepositoryCommit(ctx, bob, repo.ID, strings.Repeat("a", 40)); model.Code(err) != "commit_not_found" {
		t.Fatalf("missing commit get code = %q", model.Code(err))
	}
	if _, err := fx.service.GetRepositoryCommitDiff(ctx, bob, repo.ID, "bad", "", "", 0, 0); model.Code(err) != "invalid_commit" {
		t.Fatalf("invalid commit diff code = %q", model.Code(err))
	}
	if _, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Branch: "no-such-branch"}); model.Code(err) != "branch_not_found" {
		t.Fatalf("missing branch code = %q", model.Code(err))
	}
	if _, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Branch: "main", Commit: commit1.CommitSHA}); model.Code(err) != "invalid_request" {
		t.Fatalf("branch+commit code = %q", model.Code(err))
	}
	if _, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Limit: service.RepoTreeLimitMax + 1}); model.Code(err) != "invalid_request" {
		t.Fatalf("tree limit code = %q", model.Code(err))
	}
	if _, err := fx.service.GetRepositoryCommitDiff(ctx, bob, repo.ID, commit2.CommitSHA, "", "../bad", 0, 0); model.Code(err) != "invalid_path" {
		t.Fatalf("diff path filter code = %q", model.Code(err))
	}
	// Unborn default branch returns empty tree/history without errors.
	emptyRepo, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "empty-repo"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository empty: %v", err)
	}
	emptyTree, err := fx.service.ListRepositoryTree(ctx, bob, emptyRepo.ID, service.RepoTreeQuery{})
	if err != nil || emptyTree.CommitSHA != "" || emptyTree.Total != 0 || len(emptyTree.Entries) != 0 {
		t.Fatalf("unborn tree = %+v err=%v", emptyTree, err)
	}
	emptyHistory, err := fx.service.ListRepositoryCommits(ctx, bob, emptyRepo.ID, "", "", 0, 0)
	if err != nil || emptyHistory.StartCommitSHA != "" || emptyHistory.Total != 0 || len(emptyHistory.Commits) != 0 {
		t.Fatalf("unborn history = %+v err=%v", emptyHistory, err)
	}
	if _, err := fx.service.GetRepositoryFile(ctx, bob, emptyRepo.ID, "", "", "a.txt"); model.Code(err) != "file_not_found" {
		t.Fatalf("unborn file code = %q", model.Code(err))
	}

	// No locks created and no Git/audit mutation from any browse call.
	var lockCount, auditCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE repo_id = ?`, repo.ID).Scan(&lockCount); err != nil || lockCount != 0 {
		t.Fatalf("browse created file locks: count=%d err=%v", lockCount, err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events`).Scan(&auditCount); err != nil {
		t.Fatalf("count audit: %v", err)
	}
	beforeAudit := auditCount
	if _, err := fx.service.ListRepositoryTree(ctx, alice, repo.ID, service.RepoTreeQuery{Recursive: true}); err != nil {
		t.Fatalf("alice tree browse: %v", err)
	}
	if _, err := fx.service.ListRepositoryCommits(ctx, alice, repo.ID, "", "", 0, 0); err != nil {
		t.Fatalf("alice commit browse: %v", err)
	}
	if _, err := fx.service.GetRepositoryCommitDiff(ctx, alice, repo.ID, commit2.CommitSHA, "", "", 0, 0); err != nil {
		t.Fatalf("alice diff browse: %v", err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events`).Scan(&auditCount); err != nil || auditCount != beforeAudit {
		t.Fatalf("browse emitted audit events: before=%d after=%d err=%v", beforeAudit, auditCount, err)
	}
	headAfter, exists, err := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), repo.DefaultBranch)
	if err != nil || !exists || headAfter != commit2.CommitSHA {
		t.Fatalf("browse mutated branch head: head=%q exists=%v err=%v", headAfter, exists, err)
	}
	// Outsider and hidden in-revision visibility enforcement.
	if _, err := fx.service.ListRepositoryTree(ctx, dave, repo.ID, service.RepoTreeQuery{}); model.Code(err) != "forbidden" {
		t.Fatalf("dave tree code = %q", model.Code(err))
	}
	if _, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Recursive: true}); err != nil {
		t.Fatalf("bob before hide: %v", err)
	}
	setRepoStatus(t, fx, repo.ID, owner.ID, "in-revision")
	for _, call := range []func() error{
		func() error {
			_, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{})
			return err
		},
		func() error {
			_, err := fx.service.ListRepositoryCommits(ctx, bob, repo.ID, "", "", 0, 0)
			return err
		},
		func() error {
			_, err := fx.service.GetRepositoryCommitDiff(ctx, bob, repo.ID, commit2.CommitSHA, "", "", 0, 0)
			return err
		},
	} {
		if err := call(); model.Code(err) != "forbidden" {
			t.Fatalf("hidden repo browse code = %q", model.Code(err))
		}
	}
	if _, err := fx.service.ListRepositoryTree(ctx, alice, repo.ID, service.RepoTreeQuery{}); err != nil {
		t.Fatalf("mechanical hidden-team member should still browse: %v", err)
	}
}
