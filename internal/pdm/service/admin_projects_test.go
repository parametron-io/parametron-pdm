package service_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

func findAdminProjectRepo(t *testing.T, detail model.AdminProjectDetail, slug string) model.AdminProjectRepository {
	t.Helper()
	for _, repo := range detail.RepositoryList {
		if repo.Slug == slug {
			return repo
		}
	}
	t.Fatalf("repository %s not found in %+v", slug, detail.RepositoryList)
	return model.AdminProjectRepository{}
}

func newQuietFixture(t *testing.T) fixture {
	t.Helper()
	dataDir := t.TempDir()
	db, err := storage.Open(filepath.Join(dataDir, "pdm.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	st := store.New(db)
	user, err := st.EnsureBootstrapUser(context.Background(), "admin", "admin@parametron.local")
	if err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	gitRoot := filepath.Join(dataDir, "git")
	objRoot := filepath.Join(dataDir, "objects")
	objects := objstore.NewLocal(objRoot)
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	return fixture{
		service: service.New(st, gitRoot, objects, presigner),
		store:   st, db: db, user: user, gitRoot: gitRoot, objRoot: objRoot,
		objects: objects, presigner: presigner,
	}
}

func measureAll(t *testing.T, fx fixture) {
	t.Helper()
	if err := fx.service.MeasureMarkedRepositories(context.Background()); err != nil {
		t.Fatalf("MeasureMarkedRepositories: %v", err)
	}
}

func looseObjectFiles(t *testing.T, repoDir string) map[string]struct{} {
	t.Helper()
	files := map[string]struct{}{}
	root := filepath.Join(repoDir, "objects")
	err := filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if info.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		parts := strings.Split(rel, string(os.PathSeparator))
		if len(parts) == 2 && len(parts[0]) == 2 && len(parts[1]) == 38 {
			files[path] = struct{}{}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk loose objects: %v", err)
	}
	return files
}

type movedObject struct {
	path   string
	backup string
}

// moveNewLooseObjects moves newly created loose objects out of the repository
// so measurement fails even when tests run as root (mode bits do not stop root).
func moveNewLooseObjects(t *testing.T, repoDir string, before map[string]struct{}) []movedObject {
	t.Helper()
	after := looseObjectFiles(t, repoDir)
	backupRoot := t.TempDir()
	moved := []movedObject{}
	for path := range after {
		if _, existed := before[path]; existed {
			continue
		}
		rel, err := filepath.Rel(repoDir, path)
		if err != nil {
			t.Fatalf("relative object path: %v", err)
		}
		backup := filepath.Join(backupRoot, rel)
		if err := os.MkdirAll(filepath.Dir(backup), 0o755); err != nil {
			t.Fatalf("create object backup directory: %v", err)
		}
		if err := os.Rename(path, backup); err != nil {
			t.Fatalf("move object away: %v", err)
		}
		moved = append(moved, movedObject{path: path, backup: backup})
	}
	if len(moved) == 0 {
		t.Fatalf("no new loose objects found in %s", repoDir)
	}
	return moved
}

func restoreMovedObjects(t *testing.T, moved []movedObject) {
	t.Helper()
	for _, object := range moved {
		if err := os.MkdirAll(filepath.Dir(object.path), 0o755); err != nil {
			t.Fatalf("restore object directory: %v", err)
		}
		if err := os.Rename(object.backup, object.path); err != nil {
			t.Fatalf("restore moved object: %v", err)
		}
	}
}

func TestAdminProjectSizesAfterCheckinMergeBranchDeleteAndBackfill(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 0
	askAgain := false
	settings.Defaults.Project.AskAgain = &askAgain
	configureServerLimits(t, fx, settings)

	project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "work", Name: "Work"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	repo, err := fx.service.CreateRepository(ctx, fx.user, project.Slug, service.CreateRepositoryInput{Slug: "part-a"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	measureAll(t, fx)
	detail, err := fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if err != nil {
		t.Fatalf("GetAdminProjectDetail empty: %v", err)
	}
	if detail.Approvals != 0 || detail.AskAgain {
		t.Fatalf("approval detail = %+v", detail)
	}
	if emptyRepo := findAdminProjectRepo(t, detail, "part-a"); emptyRepo.SizeBytes != 0 {
		t.Fatalf("empty repository size = %d, want 0", emptyRepo.SizeBytes)
	}
	content := []byte("small content for metrics\n")
	seedRepoFile(t, fx, fx.user, repo.ID, "docs/a.txt", "metrics-seed", content)
	measureAll(t, fx)
	detail, err = fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if err != nil {
		t.Fatalf("detail after seed: %v", err)
	}
	afterSeed := findAdminProjectRepo(t, detail, "part-a")
	if afterSeed.SizeBytes <= int64(len(content)) || afterSeed.LastChangeAt == nil {
		t.Fatalf("after seed repo = %+v", afterSeed)
	}

	// Branch check-in marks the repository; measurement updates Git disk usage.
	if _, err := fx.service.CreateBranch(ctx, fx.user, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	big := make([]byte, 4096)
	for i := range big {
		big[i] = byte('a' + i%26)
	}
	commitBranchFile(t, fx, fx.user, repo.ID, "feature", "metrics-branch", "docs/big.txt", big, "add")
	measureAll(t, fx)
	detail, _ = fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	withBranch := findAdminProjectRepo(t, detail, "part-a").SizeBytes
	if withBranch <= afterSeed.SizeBytes {
		t.Fatalf("with branch size %d <= after seed %d", withBranch, afterSeed.SizeBytes)
	}
	if _, err := fx.service.DeleteBranch(ctx, fx.user, repo.ID, "feature", apiMeta()); err != nil {
		t.Fatalf("DeleteBranch: %v", err)
	}
	measureAll(t, fx)
	detail, _ = fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	afterBranchDelete := findAdminProjectRepo(t, detail, "part-a")
	if afterBranchDelete.SizeBytes >= withBranch || afterBranchDelete.SizeBytes < afterSeed.SizeBytes {
		t.Fatalf("size after branch delete=%d, want between %d and %d", afterBranchDelete.SizeBytes, afterSeed.SizeBytes, withBranch)
	}

	// Merge marks the repository again and updates last_change_at.
	if _, err := fx.service.CreateBranch(ctx, fx.user, repo.ID, service.CreateBranchInput{Name: "merge-me", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch merge-me: %v", err)
	}
	mergeContent := []byte("merged content unique\n")
	commitBranchFile(t, fx, fx.user, repo.ID, "merge-me", "metrics-merge", "docs/merged.txt", mergeContent, "add")
	pr, err := fx.service.CreatePullRequest(ctx, fx.user, repo.ID, service.CreatePullRequestInput{
		Title: "merge metrics", Body: "merge", SourceBranch: "merge-me", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	detail, _ = fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	beforeMerge := findAdminProjectRepo(t, detail, "part-a")
	time.Sleep(time.Millisecond)
	if _, err := fx.service.ReleasePullRequest(ctx, fx.user, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("ReleasePullRequest: %v", err)
	}
	measureAll(t, fx)
	detail, _ = fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	afterMerge := findAdminProjectRepo(t, detail, "part-a")
	if afterMerge.SizeBytes <= 0 || afterMerge.LastChangeAt == nil || beforeMerge.LastChangeAt == nil ||
		*afterMerge.LastChangeAt == *beforeMerge.LastChangeAt {
		t.Fatalf("after merge repo = %+v before=%+v", afterMerge, beforeMerge)
	}

	// Pre-update data: a repository with a pending measurement mark is measured
	// by the next worker pass/start.
	expectedSize := afterMerge.SizeBytes
	if _, err := fx.db.ExecContext(ctx,
		`UPDATE repositories SET git_size_bytes = 0, size_measure_mark = 1 WHERE id = ?`, repo.ID); err != nil {
		t.Fatalf("reset repository metrics: %v", err)
	}
	reloaded := service.New(fx.store, fx.gitRoot, fx.objects, fx.presigner)
	if err := reloaded.MeasureMarkedRepositories(ctx); err != nil {
		t.Fatalf("measure backfilled repository: %v", err)
	}
	detail, err = reloaded.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if err != nil {
		t.Fatalf("detail after backfill: %v", err)
	}
	backfilled := findAdminProjectRepo(t, detail, "part-a")
	if backfilled.SizeBytes != expectedSize {
		t.Fatalf("backfilled size = %d, want %d", backfilled.SizeBytes, expectedSize)
	}
	gitSize, err := gitstore.RepositoryDiskUsage(ctx, gitstore.BarePath(fx.gitRoot, repo.ID))
	if err != nil || gitSize == 0 {
		t.Fatalf("git disk usage = %d err=%v", gitSize, err)
	}
	var storedGit, mark int64
	if err := fx.db.QueryRowContext(ctx, `SELECT git_size_bytes, size_measure_mark FROM repositories WHERE id = ?`, repo.ID).Scan(&storedGit, &mark); err != nil || storedGit != gitSize || mark != 0 {
		t.Fatalf("stored git bytes=%d want %d mark=%d err=%v", storedGit, gitSize, mark, err)
	}

	// Repository deletion removes its contribution from project storage counts.
	repoB, err := fx.service.CreateRepository(ctx, fx.user, project.Slug, service.CreateRepositoryInput{Slug: "part-b"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository part-b: %v", err)
	}
	contentB := []byte("part b unique content\n")
	seedRepoFile(t, fx, fx.user, repoB.ID, "docs/b.txt", "metrics-b-seed", contentB)
	beforeDelete, _ := fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if beforeDelete.Repositories != 2 || beforeDelete.StorageUsedBytes < int64(len(contentB)) {
		t.Fatalf("before repo delete detail = %+v", beforeDelete)
	}
	if _, err := fx.service.DeleteRepository(ctx, fx.user, project.Slug, "part-b",
		service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta()); err != nil {
		t.Fatalf("DeleteRepository: %v", err)
	}
	afterDelete, _ := fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if afterDelete.Repositories != 1 || afterDelete.StorageUsedBytes >= beforeDelete.StorageUsedBytes ||
		beforeDelete.StorageUsedBytes-afterDelete.StorageUsedBytes < int64(len(contentB)) {
		t.Fatalf("after repo delete detail = %+v before=%+v", afterDelete, beforeDelete)
	}
}

func TestAdminProjectMeasurementFailureDoesNotBreakMutationsAndRetriesLater(t *testing.T) {
	fx := newQuietFixture(t)
	ctx := context.Background()
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 0
	configureServerLimits(t, fx, settings)
	project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "work", Name: "Work"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	repo, err := fx.service.CreateRepository(ctx, fx.user, project.Slug, service.CreateRepositoryInput{Slug: "part-a"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	seedRepoFile(t, fx, fx.user, repo.ID, "docs/base.txt", "failure-base", []byte("base content\n"))
	if err := fx.service.MeasureMarkedRepositories(ctx); err != nil {
		t.Fatalf("initial measure: %v", err)
	}
	var oldGit int64
	if err := fx.db.QueryRowContext(ctx, `SELECT git_size_bytes FROM repositories WHERE id = ?`, repo.ID).Scan(&oldGit); err != nil || oldGit == 0 {
		t.Fatalf("initial git size=%d err=%v", oldGit, err)
	}
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)
	// Create a deletable branch and a broken branch with a unique commit/blob.
	if _, err := fx.service.CreateBranch(ctx, fx.user, repo.ID, service.CreateBranchInput{Name: "deleteme", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch deleteme: %v", err)
	}
	commitBranchFile(t, fx, fx.user, repo.ID, "deleteme", "failure-del", "docs/del.txt", []byte("delete me\n"), "add")
	if _, err := fx.service.CreateBranch(ctx, fx.user, repo.ID, service.CreateBranchInput{Name: "broken", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch broken: %v", err)
	}
	beforeObjects := looseObjectFiles(t, repoDir)
	commitBranchFile(t, fx, fx.user, repo.ID, "broken", "failure-broken", "docs/broken.txt", []byte("broken object\n"), "add")
	brokenObjects := moveNewLooseObjects(t, repoDir, beforeObjects)
	if err := fx.service.MeasureMarkedRepositories(ctx); err == nil {
		// Measurement failures are logged and leave marks; this call should keep the mark.
	}
	var gitAfterFailure, markAfterFailure int64
	if err := fx.db.QueryRowContext(ctx, `SELECT git_size_bytes, size_measure_mark FROM repositories WHERE id = ?`, repo.ID).Scan(&gitAfterFailure, &markAfterFailure); err != nil {
		t.Fatalf("query after failed measurement: %v", err)
	}
	if gitAfterFailure != oldGit || markAfterFailure == 0 {
		t.Fatalf("failed measurement changed git=%d want %d mark=%d", gitAfterFailure, oldGit, markAfterFailure)
	}

	// Check-in while measurement is failing succeeds and keeps advancing mark.
	seedRepoFile(t, fx, fx.user, repo.ID, "docs/while-broken.txt", "failure-checkin", []byte("checkin while broken\n"))
	// Merge while measurement is failing succeeds with audit.
	if _, err := fx.service.CreateBranch(ctx, fx.user, repo.ID, service.CreateBranchInput{Name: "merge-me", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch merge-me: %v", err)
	}
	mergeContent := []byte("merge while broken\n")
	commitBranchFile(t, fx, fx.user, repo.ID, "merge-me", "failure-merge", "docs/merge-broken.txt", mergeContent, "add")
	pr, err := fx.service.CreatePullRequest(ctx, fx.user, repo.ID, service.CreatePullRequestInput{
		Title: "merge broken", Body: "merge", SourceBranch: "merge-me", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, fx.user, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("ReleasePullRequest while measure fails: %v", err)
	}
	// Branch deletion while measurement is failing succeeds with audit event.
	if _, err := fx.service.DeleteBranch(ctx, fx.user, repo.ID, "deleteme", apiMeta()); err != nil {
		t.Fatalf("DeleteBranch while measure fails: %v", err)
	}
	for _, action := range []string{"repo.checkin", "pr.merged", "repo.branch_deleted"} {
		var count int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(&count); err != nil || count == 0 {
			t.Fatalf("missing audit %s count=%d err=%v", action, count, err)
		}
	}
	if err := fx.service.MeasureMarkedRepositories(ctx); err != nil {
		t.Fatalf("measure while broken: %v", err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT git_size_bytes, size_measure_mark FROM repositories WHERE id = ?`, repo.ID).Scan(&gitAfterFailure, &markAfterFailure); err != nil || gitAfterFailure != oldGit || markAfterFailure == 0 {
		t.Fatalf("failed measurements changed git=%d want %d mark=%d err=%v", gitAfterFailure, oldGit, markAfterFailure, err)
	}
	restoreMovedObjects(t, brokenObjects)
	if err := fx.service.MeasureMarkedRepositories(ctx); err != nil {
		t.Fatalf("measure after fix: %v", err)
	}
	var newGit, markAfterFix int64
	if err := fx.db.QueryRowContext(ctx, `SELECT git_size_bytes, size_measure_mark FROM repositories WHERE id = ?`, repo.ID).Scan(&newGit, &markAfterFix); err != nil || newGit <= oldGit || markAfterFix != 0 {
		t.Fatalf("size later: git=%d old=%d mark=%d err=%v", newGit, oldGit, markAfterFix, err)
	}
}

func TestAdminProjectFailedFirstMeasurementRetriedAfterNextStart(t *testing.T) {
	fx := newQuietFixture(t)
	ctx := context.Background()
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 0
	configureServerLimits(t, fx, settings)
	project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "work", Name: "Work"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	repo, err := fx.service.CreateRepository(ctx, fx.user, project.Slug, service.CreateRepositoryInput{Slug: "part-a"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	seedRepoFile(t, fx, fx.user, repo.ID, "docs/base.txt", "startup-base", []byte("base content\n"))
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)
	beforeObjects := looseObjectFiles(t, repoDir)
	if _, err := fx.service.CreateBranch(ctx, fx.user, repo.ID, service.CreateBranchInput{Name: "broken", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	commitBranchFile(t, fx, fx.user, repo.ID, "broken", "startup-broken", "docs/broken.txt", []byte("broken object\n"), "add")
	brokenObjects := moveNewLooseObjects(t, repoDir, beforeObjects)
	if err := fx.service.MeasureMarkedRepositories(ctx); err != nil {
		t.Fatalf("first measure pass: %v", err)
	}
	var mark int64
	var gitBytes int64
	if err := fx.db.QueryRowContext(ctx, `SELECT git_size_bytes, size_measure_mark FROM repositories WHERE id = ?`, repo.ID).Scan(&gitBytes, &mark); err != nil || mark == 0 || gitBytes != 0 {
		t.Fatalf("after failed first measurement git=%d mark=%d err=%v", gitBytes, mark, err)
	}
	restoreMovedObjects(t, brokenObjects)
	restarted := service.New(fx.store, fx.gitRoot, fx.objects, fx.presigner)
	workerCtx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		restarted.WaitGitSizeWorker()
	}()
	restarted.StartGitSizeWorker(workerCtx)
	deadline := time.Now().Add(4 * time.Second)
	for {
		if err := fx.db.QueryRowContext(ctx, `SELECT git_size_bytes, size_measure_mark FROM repositories WHERE id = ?`, repo.ID).Scan(&gitBytes, &mark); err != nil {
			t.Fatalf("query retry state: %v", err)
		}
		if mark == 0 && gitBytes > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("next start did not measure repository: git=%d mark=%d", gitBytes, mark)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAdminProjectImmediateFileSizesAttachmentsAndLastChangeOnNewRepoAndFork(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 0
	configureServerLimits(t, fx, settings)
	project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "work", Name: "Work"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	beforeRepo, err := fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if err != nil || beforeRepo.LastChangeAt == nil {
		t.Fatalf("project detail before repo: %+v err=%v", beforeRepo, err)
	}
	time.Sleep(2 * time.Millisecond)
	repo, err := fx.service.CreateRepository(ctx, fx.user, project.Slug, service.CreateRepositoryInput{Slug: "part-a"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	afterRepo, err := fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
	if err != nil || afterRepo.LastChangeAt == nil || *afterRepo.LastChangeAt == *beforeRepo.LastChangeAt {
		t.Fatalf("project last_change_at after new repo = %v before=%v err=%v", afterRepo.LastChangeAt, beforeRepo.LastChangeAt, err)
	}
	seedRepoFile(t, fx, fx.user, repo.ID, "docs/a.txt", "immediate-seed", []byte("file content\n"))
	measureAll(t, fx)
	base := findAdminProjectRepo(t, mustAdminProjectDetail(t, fx, project.Slug), "part-a")
	if base.LastChangeAt == nil {
		t.Fatalf("repo last_change_at missing: %+v", base)
	}
	// Attachment added and removed changes size_bytes immediately without measuring Git.
	issue, err := fx.service.CreateIssue(ctx, fx.user, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "attached", Body: "body"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	attachmentSize := int64(3 * 1024 * 1024)
	attachmentSHA := strings.Repeat("a", 64)
	if _, err := fx.db.ExecContext(ctx,
		`INSERT INTO work_item_attachments (work_item_id, repo_id, project_id, path, content_type, size_bytes, sha256, uploaded_by, created_at)
		 VALUES (?, ?, ?, 'report.bin', 'application/octet-stream', ?, ?, ?, ?)`,
		issue.ID, repo.ID, project.ID, attachmentSize, attachmentSHA, fx.user.ID, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("insert attachment: %v", err)
	}
	withAttachment := findAdminProjectRepo(t, mustAdminProjectDetail(t, fx, project.Slug), "part-a")
	if withAttachment.SizeBytes < base.SizeBytes+attachmentSize {
		t.Fatalf("attachment not reflected at once: before=%d after=%d size=%d", base.SizeBytes, withAttachment.SizeBytes, attachmentSize)
	}
	// Job result artifact also counts immediately while the file-part SQL runs.
	nowText := time.Now().UTC().Format(time.RFC3339Nano)
	jobResult, err := fx.db.ExecContext(ctx,
		`INSERT INTO jobs (repo_id, commit_sha, trigger_event, workflow_name, status, created_at)
		 VALUES (?, ?, 'checkin', 'ci', 'passed', ?)`, repo.ID, strings.Repeat("0", 40), nowText)
	if err != nil {
		t.Fatalf("insert job: %v", err)
	}
	jobID, _ := jobResult.LastInsertId()
	artifactSize := int64(2 * 1024 * 1024)
	artifactSHA := strings.Repeat("b", 64)
	if _, err := fx.db.ExecContext(ctx,
		`INSERT INTO artifacts (job_id, repo_id, commit_sha, name, content_type, size_bytes, storage_key, sha256, created_at)
		 VALUES (?, ?, ?, 'result.bin', 'application/octet-stream', ?, ?, ?, ?)`,
		jobID, repo.ID, strings.Repeat("0", 40), artifactSize, artifactSHA[:2]+"/"+artifactSHA, artifactSHA, nowText); err != nil {
		t.Fatalf("insert artifact: %v", err)
	}
	withResult := findAdminProjectRepo(t, mustAdminProjectDetail(t, fx, project.Slug), "part-a")
	if withResult.SizeBytes < base.SizeBytes+attachmentSize+artifactSize {
		t.Fatalf("job result not reflected at once: before=%d after=%d attachment=%d artifact=%d", base.SizeBytes, withResult.SizeBytes, attachmentSize, artifactSize)
	}
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM work_item_attachments WHERE work_item_id = ?`, issue.ID); err != nil {
		t.Fatalf("delete attachment: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM artifacts WHERE job_id = ?`, jobID); err != nil {
		t.Fatalf("delete artifact: %v", err)
	}
	afterAttachmentDelete := findAdminProjectRepo(t, mustAdminProjectDetail(t, fx, project.Slug), "part-a")
	if afterAttachmentDelete.SizeBytes != base.SizeBytes {
		t.Fatalf("attachment/result removal size=%d want %d", afterAttachmentDelete.SizeBytes, base.SizeBytes)
	}
	// Fork also updates project last_change_at and new repo last_change_at.
	projectBeforeFork := mustAdminProjectDetail(t, fx, project.Slug)
	time.Sleep(2 * time.Millisecond)
	forked, err := fx.service.ForkRepository(ctx, fx.user, repo.ID, service.ForkRepositoryInput{Slug: "forked"}, apiMeta())
	if err != nil {
		t.Fatalf("ForkRepository: %v", err)
	}
	afterFork := mustAdminProjectDetail(t, fx, project.Slug)
	if afterFork.LastChangeAt == nil || *afterFork.LastChangeAt == *projectBeforeFork.LastChangeAt {
		t.Fatalf("project last_change_at after fork = %v before=%v", afterFork.LastChangeAt, projectBeforeFork.LastChangeAt)
	}
	forkedRepo := findAdminProjectRepo(t, afterFork, forked.Slug)
	if forkedRepo.LastChangeAt == nil {
		t.Fatalf("forked repo last_change_at missing: %+v", forkedRepo)
	}
}

func mustAdminProjectDetail(t *testing.T, fx fixture, slug string) model.AdminProjectDetail {
	t.Helper()
	detail, err := fx.service.GetAdminProjectDetail(context.Background(), fx.user, slug)
	if err != nil {
		t.Fatalf("GetAdminProjectDetail: %v", err)
	}
	return detail
}

func TestAdminProjectSizeMarkNotLostWhenChangedDuringMeasurement(t *testing.T) {
	fx := newQuietFixture(t)
	ctx := context.Background()
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 0
	configureServerLimits(t, fx, settings)
	project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "work", Name: "Work"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if err := fx.service.MeasureMarkedRepositories(ctx); err != nil {
		t.Fatalf("measure initial project config repo: %v", err)
	}
	repo, err := fx.service.CreateRepository(ctx, fx.user, project.Slug, service.CreateRepositoryInput{Slug: "part-a"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	marked, err := fx.store.ListMarkedRepositories(ctx)
	if err != nil || len(marked) != 1 || marked[0].ID != repo.ID || marked[0].Mark != 1 {
		t.Fatalf("marked before measurement = %+v err=%v", marked, err)
	}
	observedMark := marked[0].Mark
	// Simulate a change arriving while measurement is running: mark increments.
	if _, err := fx.db.ExecContext(ctx, `UPDATE repositories SET size_measure_mark = size_measure_mark + 1 WHERE id = ?`, repo.ID); err != nil {
		t.Fatalf("increment mark: %v", err)
	}
	stored, err := fx.store.StoreRepositoryGitSize(ctx, repo.ID, 1234, observedMark)
	if err != nil || stored {
		t.Fatalf("stale mark store stored=%v err=%v, want false", stored, err)
	}
	var gitBytes, mark int64
	if err := fx.db.QueryRowContext(ctx, `SELECT git_size_bytes, size_measure_mark FROM repositories WHERE id = ?`, repo.ID).Scan(&gitBytes, &mark); err != nil || gitBytes != 0 || mark != 2 {
		t.Fatalf("stale mark state git=%d mark=%d err=%v", gitBytes, mark, err)
	}
	stored, err = fx.store.StoreRepositoryGitSize(ctx, repo.ID, 1234, mark)
	if err != nil || !stored {
		t.Fatalf("current mark store stored=%v err=%v", stored, err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT git_size_bytes, size_measure_mark FROM repositories WHERE id = ?`, repo.ID).Scan(&gitBytes, &mark); err != nil || gitBytes != 1234 || mark != 0 {
		t.Fatalf("current mark state git=%d mark=%d err=%v", gitBytes, mark, err)
	}
}

func TestAdminProjectOwnerChangeAndDeactivationConcurrentNeverHalf(t *testing.T) {
	for iteration := 0; iteration < 1; iteration++ {
		fx := newFixture(t)
		ctx := context.Background()
		settings := serverconfig.BuiltinSettings()
		settings.Defaults.Project.Approvals = 0
		configureServerLimits(t, fx, settings)
		falseValue := false
		target, err := fx.service.CreateUser(ctx, fx.user, service.CreateUserInput{
			Username: "target", Email: "target@example.test", Password: "TargetPass1!",
			Role: strPtr("member"), MustChangePassword: &falseValue,
		}, apiMeta())
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "work", Name: "Work"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var patchErr error
		var disabled model.User
		var disableErr error
		newName := "Renamed"
		go func() {
			defer wg.Done()
			<-start
			_, patchErr = fx.service.AdminUpdateProject(ctx, fx.user, project.Slug, service.AdminUpdateProjectInput{
				Name: &newName, OwnerID: &target.ID,
			}, apiMeta())
		}()
		go func() {
			defer wg.Done()
			<-start
			disabled, disableErr = fx.service.SetUserDisabledWithReleaseLocks(ctx, fx.user, target.ID, true, false, apiMeta())
		}()
		close(start)
		wg.Wait()
		if disableErr != nil || !disabled.Disabled {
			t.Fatalf("iteration %d disable result=%+v err=%v", iteration, disabled, disableErr)
		}
		detail, err := fx.service.GetAdminProjectDetail(ctx, fx.user, project.Slug)
		if err != nil {
			t.Fatalf("iteration %d detail: %v", iteration, err)
		}
		if patchErr == nil {
			if detail.Owner.ID != target.ID || detail.Name != "Renamed" || !detail.Owner.Disabled {
				t.Fatalf("iteration %d successful patch final state = %+v", iteration, detail)
			}
		} else {
			if model.Code(patchErr) != "user_disabled" {
				t.Fatalf("iteration %d patch error code=%q err=%v", iteration, model.Code(patchErr), patchErr)
			}
			if detail.Owner.ID != fx.user.ID || detail.Name != "Work" {
				t.Fatalf("iteration %d failed patch left partial state = %+v", iteration, detail)
			}
		}
	}
}

func TestAdminReleaseLocksAndCheckinConcurrentNeverHalf(t *testing.T) {
	for iteration := 0; iteration < 1; iteration++ {
		fx := newFixture(t)
		ctx := context.Background()
		settings := serverconfig.BuiltinSettings()
		settings.Defaults.Project.Approvals = 0
		configureServerLimits(t, fx, settings)
		falseValue := false
		target, err := fx.service.CreateUser(ctx, fx.user, service.CreateUserInput{
			Username: "worker", Email: "worker@example.test", Password: "WorkerPass1!",
			Role: strPtr("member"), MustChangePassword: &falseValue,
		}, apiMeta())
		if err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "work", Name: "Work"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateProject: %v", err)
		}
		repo, err := fx.service.CreateRepository(ctx, fx.user, project.Slug, service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateRepository: %v", err)
		}
		seedRepoFile(t, fx, fx.user, repo.ID, "docs/base.txt", "race-base", []byte("base\n"))
		if _, err := fx.service.ReplaceTeamMembers(ctx, fx.user, project.Slug, "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{target.ID}}, apiMeta()); err != nil {
			t.Fatalf("ReplaceTeamMembers: %v", err)
		}
		checkout := mustCheckout(t, fx, target, repo.ID, "docs/race.txt")
		content := []byte("race content\n")
		digest := uploadObject(t, fx, content)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		var checkinResult service.CheckinResult
		var checkinErr error
		var releaseErr error
		go func() {
			defer wg.Done()
			<-start
			checkinResult, checkinErr = fx.service.Checkin(ctx, target, repo.ID, service.CheckinInput{
				BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: "release-race",
				Changes: []model.CheckinChange{{Path: "docs/race.txt", Action: "add", SHA256: digest}},
			}, apiMeta())
		}()
		go func() {
			defer wg.Done()
			<-start
			releaseErr = fx.service.AdminReleaseRepositoryLocks(ctx, fx.user, project.Slug, "part-x",
				service.AdminReleaseRepositoryLocksInput{UserID: target.ID}, apiMeta())
		}()
		close(start)
		wg.Wait()
		if releaseErr != nil {
			t.Fatalf("iteration %d release error: %v", iteration, releaseErr)
		}
		var locks, prepared int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE owner_id = ? AND repo_id = ?`, target.ID, repo.ID).Scan(&locks); err != nil || locks != 0 {
			t.Fatalf("iteration %d locks=%d err=%v", iteration, locks, err)
		}
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE repo_id = ? AND status = 'prepared'`, repo.ID).Scan(&prepared); err != nil || prepared != 0 {
			t.Fatalf("iteration %d prepared intents=%d err=%v", iteration, prepared, err)
		}
		head, _, _ := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), "main")
		if checkinErr == nil {
			if checkinResult.CommitSHA == "" || head != checkinResult.CommitSHA {
				t.Fatalf("iteration %d successful checkin commit=%q head=%q", iteration, checkinResult.CommitSHA, head)
			}
			var status string
			if err := fx.db.QueryRowContext(ctx, `SELECT status FROM checkin_intents WHERE idempotency_key = 'release-race'`).Scan(&status); err != nil || status != "committed" {
				t.Fatalf("iteration %d intent status=%q err=%v", iteration, status, err)
			}
		} else {
			if model.Code(checkinErr) != "lock_not_held" {
				t.Fatalf("iteration %d checkin code=%q err=%v", iteration, model.Code(checkinErr), checkinErr)
			}
			var intents int
			if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE idempotency_key = 'release-race'`).Scan(&intents); err != nil || intents != 0 {
				t.Fatalf("iteration %d failed checkin left %d intents err=%v", iteration, intents, err)
			}
		}
	}
}
