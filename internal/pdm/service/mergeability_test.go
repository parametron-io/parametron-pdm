package service_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func requestMergeability(t *testing.T, fx fixture, actor model.User, repoID int64, number int) *model.PullRequestMergeability {
	t.Helper()
	item, err := fx.service.GetPullRequest(context.Background(), actor, repoID, number)
	if err != nil {
		t.Fatalf("GetPullRequest mergeability: %v", err)
	}
	if item.Mergeability == nil {
		t.Fatalf("open PR mergeability missing: %+v", item)
	}
	return item.Mergeability
}

func blockerByCode(mergeability *model.PullRequestMergeability, code string) *model.PullRequestBlocker {
	for i := range mergeability.Blockers {
		if mergeability.Blockers[i].Code == code {
			return &mergeability.Blockers[i]
		}
	}
	return nil
}

func blockerCodes(mergeability *model.PullRequestMergeability) []string {
	codes := make([]string, 0, len(mergeability.Blockers))
	for _, blocker := range mergeability.Blockers {
		codes = append(codes, blocker.Code)
	}
	return codes
}

func countObjectFiles(t *testing.T, root string) int {
	t.Helper()
	count := 0
	if err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if !entry.IsDir() {
			count++
		}
		return nil
	}); err != nil {
		t.Fatalf("walk object root %s: %v", root, err)
	}
	return count
}

type mergeabilitySnapshot struct {
	mainHead     string
	prState      string
	prUpdatedAt  string
	metadata     string
	auditCount   int
	notification int
	objectFiles  int
}

func snapshotForReadOnlyCheck(t *testing.T, fx fixture, repoID int64, number int) mergeabilitySnapshot {
	t.Helper()
	ctx := context.Background()
	var snap mergeabilitySnapshot
	snap.mainHead = branchHead(t, fx, repoID, "main")
	pr, err := fx.store.GetWorkItemByNumber(ctx, repoID, number)
	if err != nil {
		t.Fatalf("snapshot PR: %v", err)
	}
	snap.prState, snap.prUpdatedAt = pr.State, pr.UpdatedAt
	values, err := fx.store.GetRepoMetadataValues(ctx, repoID)
	if err != nil {
		t.Fatalf("snapshot metadata: %v", err)
	}
	encoded, _ := json.Marshal(values)
	snap.metadata = string(encoded)
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events`).Scan(&snap.auditCount); err != nil {
		t.Fatalf("snapshot audit count: %v", err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notifications`).Scan(&snap.notification); err != nil {
		t.Fatalf("snapshot notification count: %v", err)
	}
	snap.objectFiles = countObjectFiles(t, fx.objRoot)
	return snap
}

func TestMergeabilityApprovalChangesLockAndReleaseMatch(t *testing.T) {
	t.Run("self approval and stale approval match release", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "m-approval", "m-approval-1", "docs/m-approval.txt", []byte("a\n"))
		// Legacy self-approval row is not counted.
		if _, err := fx.store.AddWorkItemReview(ctx, storeTestReviewParams(repo.ID, pr, owner.ID, "approved", pr.HeadSHA)); err != nil {
			t.Fatalf("insert self approval row: %v", err)
		}
		mergeability := requestMergeability(t, fx, owner, repo.ID, pr.Number)
		if mergeability.Mergeable {
			t.Fatal("self-approval-only PR should not be mergeable")
		}
		blocker := blockerByCode(mergeability, "approval_required")
		if blocker == nil || blocker.Details["required"] != 1 || blocker.Details["valid"] != 0 || blocker.Details["ineligibleApprovals"] != 1 {
			t.Fatalf("approval mergeability blocker = %+v", blocker)
		}
		_, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if model.Code(err) != "approval_required" {
			t.Fatalf("release code = %q, want approval_required", model.Code(err))
		}
		// Stale approval after new check-in has the same blocker.
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		_ = commitBranchFile(t, fx, owner, repo.ID, "m-approval", "m-approval-2", "docs/m-approval-2.txt", []byte("b\n"), "add")
		mergeability = requestMergeability(t, fx, owner, repo.ID, pr.Number)
		blocker = blockerByCode(mergeability, "approval_required")
		if blocker == nil || blocker.Details["staleApprovals"] != 2 || blocker.Details["valid"] != 0 {
			t.Fatalf("stale approval blocker = %+v", blocker)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("stale release code = %q, want approval_required", model.Code(err))
		}
	})

	t.Run("multiple blockers ordered and live recheck", func(t *testing.T) {
		fx, owner, alice, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
		pr := openFeaturePR(t, fx, owner, repo.ID, "m-multi", "m-multi-1", "docs/m-multi.txt", []byte("m\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("changes_requested: %v", err)
		}
		lock := mustCheckout(t, fx, alice, repo.ID, "docs/a.txt")
		snap := snapshotForReadOnlyCheck(t, fx, repo.ID, pr.Number)
		mergeability := requestMergeability(t, fx, owner, repo.ID, pr.Number)
		if after := snapshotForReadOnlyCheck(t, fx, repo.ID, pr.Number); after != snap {
			t.Fatalf("mergeability read with active lock mutated state: before=%+v after=%+v", snap, after)
		}
		wantCodes := []string{"changes_requested_blocked", "approval_required", "workflow_guard_failed"}
		if got := blockerCodes(mergeability); strings.Join(got, ",") != strings.Join(wantCodes, ",") {
			t.Fatalf("blocker codes = %v, want %v", got, wantCodes)
		}
		workflowBlocker := blockerByCode(mergeability, "workflow_guard_failed")
		if workflowBlocker == nil || workflowBlocker.Details["workflow"] != "repo-lifecycle" || workflowBlocker.Details["event"] != "pr.merged" ||
			workflowBlocker.Details["rule"] != "approve-release" || workflowBlocker.Details["guard"] != "locks_empty" {
			t.Fatalf("workflow guard blocker = %+v", workflowBlocker)
		}
		inner, ok := workflowBlocker.Details["details"].(map[string]any)
		if !ok || inner["activeLocks"] != true || inner["activeLockCount"] != 1 {
			t.Fatalf("active lock context = %#v", workflowBlocker.Details["details"])
		}
		locks, ok := inner["locks"].([]map[string]any)
		if !ok || len(locks) != 1 || locks[0]["path"] != "docs/a.txt" || locks[0]["ownerUsername"] != "alice" {
			t.Fatalf("active lock entries = %#v", inner["locks"])
		}
		// Release returns the first blocker and records the guard-failure audit
		// only when the workflow blocker is the returned failure.
		_, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if model.Code(err) != "changes_requested_blocked" {
			t.Fatalf("release first blocker code = %q, want changes_requested_blocked", model.Code(err))
		}
		// Resolve changes and approval; locks_empty remains and is now the first blocker.
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		mergeability = requestMergeability(t, fx, owner, repo.ID, pr.Number)
		if got := blockerCodes(mergeability); strings.Join(got, ",") != "workflow_guard_failed" {
			t.Fatalf("post-approval blocker codes = %v, want workflow_guard_failed", got)
		}
		_, err = fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if model.Code(err) != "workflow_guard_failed" {
			t.Fatalf("release lock guard code = %q, want workflow_guard_failed", model.Code(err))
		}
		var guardAudit int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'workflow.guard_failed' AND scope_id = ?`, repo.ID).Scan(&guardAudit); err != nil || guardAudit != 1 {
			t.Fatalf("guard failure audit count=%d err=%v, want 1", guardAudit, err)
		}
		mustRelease(t, fx, alice, repo.ID, lock.LockGroupID)
		if mergeability = requestMergeability(t, fx, owner, repo.ID, pr.Number); !mergeability.Mergeable || len(mergeability.Blockers) != 0 {
			t.Fatalf("mergeability after lock release = %+v", mergeability)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release after lock release: %v", err)
		}
	})
}

func storeTestReviewParams(repoID int64, pr model.WorkItem, reviewerID int64, status, commit string) store.AddWorkItemReviewParams {
	return store.AddWorkItemReviewParams{
		RepoID: repoID, WorkItemID: pr.ID, Number: pr.Number, ReviewerID: reviewerID,
		Status: status, CommitSHA: commit, Origin: audit.OriginAPI, IPAddress: "127.0.0.1",
	}
}

func TestMergeabilityViewerPermissionRepositoryStateAndClosedPR(t *testing.T) {
	t.Run("viewer without merge permission sees forbidden blocker", func(t *testing.T) {
		fx, owner, _, bob, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "m-viewer", "m-viewer-1", "docs/m-viewer.txt", []byte("v\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		viewerMergeability := requestMergeability(t, fx, bob, repo.ID, pr.Number)
		blocker := blockerByCode(viewerMergeability, "forbidden")
		if blocker == nil || len(viewerMergeability.Blockers) == 0 {
			t.Fatalf("viewer mergeability = %+v", viewerMergeability)
		}
		if blocker.Details["missingPermissions"] == nil {
			t.Fatalf("forbidden blocker missing permissions: %+v", blocker)
		}
		ownerMergeability := requestMergeability(t, fx, owner, repo.ID, pr.Number)
		if !ownerMergeability.Mergeable || len(ownerMergeability.Blockers) != 0 {
			t.Fatalf("owner mergeability = %+v", ownerMergeability)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, bob, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "forbidden" {
			t.Fatalf("bob release code = %q, want forbidden", model.Code(err))
		}
		released, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if err != nil || released.State != "released" {
			t.Fatalf("owner release = %+v err=%v", released, err)
		}
		releasedItem, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
		if err != nil || releasedItem.Mergeability != nil {
			t.Fatalf("released PR mergeability = %+v err=%v, want nil", releasedItem.Mergeability, err)
		}
	})

	t.Run("read-only and archived blockers and closed PR skip", func(t *testing.T) {
		fx, owner, alice, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
		for _, branch := range []string{"ro-1", "ro-2"} {
			if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: branch, StartPoint: "main"}, apiMeta()); err != nil {
				t.Fatalf("CreateBranch %s: %v", branch, err)
			}
		}
		_ = commitBranchFile(t, fx, owner, repo.ID, "ro-1", "ro-1", "docs/ro-1.txt", []byte("1\n"), "add")
		_ = commitBranchFile(t, fx, owner, repo.ID, "ro-2", "ro-2", "docs/ro-2.txt", []byte("2\n"), "add")
		pr1, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "RO1", SourceBranch: "ro-1", TargetBranch: "main"}, apiMeta())
		if err != nil {
			t.Fatalf("CreatePullRequest pr1: %v", err)
		}
		pr2, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "RO2", SourceBranch: "ro-2", TargetBranch: "main"}, apiMeta())
		if err != nil {
			t.Fatalf("CreatePullRequest pr2: %v", err)
		}
		for _, n := range []int{pr1.Number, pr2.Number} {
			if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, n, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
				t.Fatalf("approve %d: %v", n, err)
			}
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr1.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release pr1: %v", err)
		}
		readOnly := requestMergeability(t, fx, owner, repo.ID, pr2.Number)
		roBlocker := blockerByCode(readOnly, "repository_read_only")
		if roBlocker == nil || roBlocker.Details["status"] != "done" {
			t.Fatalf("read-only blocker = %+v", roBlocker)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr2.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "repository_read_only" {
			t.Fatalf("read-only release code = %q", model.Code(err))
		}
		// Archived repository returns separate blocker and skips writes.
		fx2, owner2, _, _, carol2, _, _, repo2, _ := prFixture(t)
		_ = carol2
		prArchived := openFeaturePR(t, fx2, owner2, repo2.ID, "archived", "archived-1", "docs/archived.txt", []byte("a\n"))
		if _, err := fx2.service.ArchiveRepository(ctx, owner2, "work", "part-x", apiMeta()); err != nil {
			t.Fatalf("ArchiveRepository: %v", err)
		}
		snap := snapshotForReadOnlyCheck(t, fx2, repo2.ID, prArchived.Number)
		archived := requestMergeability(t, fx2, owner2, repo2.ID, prArchived.Number)
		if blockerByCode(archived, "repository_archived") == nil {
			t.Fatalf("archived blocker missing: %+v", archived)
		}
		if after := snapshotForReadOnlyCheck(t, fx2, repo2.ID, prArchived.Number); after != snap {
			t.Fatalf("archived mergeability read mutated state: before=%+v after=%+v", snap, after)
		}
		if _, err := fx2.service.ReleasePullRequest(ctx, owner2, repo2.ID, prArchived.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "repository_archived" {
			t.Fatalf("archived release code = %q", model.Code(err))
		}
		// Closed PR skips mergeability computation entirely.
		closed := "closed"
		if _, err := fx.service.PatchWorkItem(ctx, owner, repo.ID, pr2.Number, service.PatchWorkItemInput{State: &closed}, apiMeta()); err != nil {
			t.Fatalf("close pr2: %v", err)
		}
		closedItem, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr2.Number)
		if err != nil || closedItem.Mergeability != nil {
			t.Fatalf("closed PR mergeability = %+v err=%v, want nil", closedItem.Mergeability, err)
		}
		_ = alice
	})
}

func TestMergeabilityConflictResolvableAndReadHasNoSideEffects(t *testing.T) {
	fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "main-advance", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch main-advance: %v", err)
	}
	// Diverge main through an approved PR while status is in-progress.
	_ = commitBranchFile(t, fx, owner, repo.ID, "main-advance", "main-adv-1", "docs/a.txt", []byte("main-a\n"), "modify")
	mainAdvancePR, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "Advance main", SourceBranch: "main-advance", TargetBranch: "main"}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest main advance: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, mainAdvancePR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve main advance: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, mainAdvancePR.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release main advance: %v", err)
	}
	// Create conflicting feature branch from original base? Main advanced after branch created.
	// Recreate branch from main-advance^ (previous main) is unavailable; use a fresh branch/PR conflict by modifying same file.
	// Simpler: create feature branch from main, modify docs/a.txt, then advance main again via another PR.
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "conflict-feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch feature: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "conflict-feature", "conflict-feat-1", "docs/a.txt", []byte("feature-a\n"), "modify")
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "main-advance-2", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch main-advance-2: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "main-advance-2", "main-adv-2", "docs/a.txt", []byte("main-a-2\n"), "modify")
	mainAdvance2, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "Advance main 2", SourceBranch: "main-advance-2", TargetBranch: "main"}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest main advance 2: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, mainAdvance2.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve main advance 2: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, mainAdvance2.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release main advance 2: %v", err)
	}
	setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
	conflictPR, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "Conflict PR", SourceBranch: "conflict-feature", TargetBranch: "main"}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest conflict: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, conflictPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve conflict PR: %v", err)
	}
	snap := snapshotForReadOnlyCheck(t, fx, repo.ID, conflictPR.Number)
	mergeability := requestMergeability(t, fx, owner, repo.ID, conflictPR.Number)
	conflictBlocker := blockerByCode(mergeability, "merge_conflict")
	if conflictBlocker == nil || conflictBlocker.Details["resolvableByResolution"] != true {
		t.Fatalf("conflict blocker = %+v", conflictBlocker)
	}
	conflicts, ok := conflictBlocker.Details["conflicts"].([]model.MergeConflict)
	if !ok || len(conflicts) != 1 || conflicts[0].Path != "docs/a.txt" || !conflicts[0].ResolvableByResolution ||
		len(conflicts[0].ResolutionOptions) != 2 {
		t.Fatalf("conflict entries = %#v", conflictBlocker.Details["conflicts"])
	}
	if after := snapshotForReadOnlyCheck(t, fx, repo.ID, conflictPR.Number); after != snap {
		t.Fatalf("mergeability read mutated state: before=%+v after=%+v", snap, after)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, conflictPR.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "merge_conflict" {
		t.Fatalf("conflict release code = %q, want merge_conflict", model.Code(err))
	}
	released, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, conflictPR.Number, service.ReleasePullRequestInput{Resolution: "source"}, apiMeta())
	if err != nil || released.State != "released" {
		t.Fatalf("resolved conflict release = %+v err=%v", released, err)
	}
}

func TestMergeabilityReadDoesNotWriteOnCleanAutoMergeAndRechecksAtRelease(t *testing.T) {
	fx, owner, alice, _, carol, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "clean-feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch feature: %v", err)
	}
	// Base main has docs/a.txt alpha. Feature modifies same file on disjoint line? Use second file auto merge.
	_ = commitBranchFile(t, fx, owner, repo.ID, "clean-feature", "clean-feat-1", "docs/shared.txt", []byte("line1\nline2\nline3\n"), "add")
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "clean-main", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch main: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "clean-main", "clean-main-1", "docs/shared.txt", []byte("line1\nline2\nline3\n"), "add")
	cleanMainPR, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "Clean main", SourceBranch: "clean-main", TargetBranch: "main"}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest clean main: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, cleanMainPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve clean main: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, cleanMainPR.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release clean main: %v", err)
	}
	// Feature branch diverged before main's clean-main commit? Feature was created from old main before main commit; modify line3; main clean-main has identical file; make main change line1 via new commit on nondefault main-advance? Simpler recreate feature from current main and change line3, then main change line1 via PR.
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "clean-feature2", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch clean-feature2: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "clean-feature2", "clean-feat2", "docs/shared.txt", []byte("line1\nline2\nfeature-line3\n"), "modify")
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "clean-main2", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch clean-main2: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "clean-main2", "clean-main2", "docs/shared.txt", []byte("main-line1\nline2\nline3\n"), "modify")
	cleanMain2PR, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "Clean main 2", SourceBranch: "clean-main2", TargetBranch: "main"}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest clean main 2: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, cleanMain2PR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve clean main 2: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, cleanMain2PR.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release clean main 2: %v", err)
	}
	setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
	cleanPR, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "Clean PR", SourceBranch: "clean-feature2", TargetBranch: "main"}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest clean: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, cleanPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve clean PR: %v", err)
	}
	snap := snapshotForReadOnlyCheck(t, fx, repo.ID, cleanPR.Number)
	mergeability := requestMergeability(t, fx, owner, repo.ID, cleanPR.Number)
	if !mergeability.Mergeable {
		t.Fatalf("clean auto-merge PR should be mergeable: %+v", mergeability)
	}
	if after := snapshotForReadOnlyCheck(t, fx, repo.ID, cleanPR.Number); after != snap {
		t.Fatalf("clean auto-merge mergeability read mutated state: before=%+v after=%+v", snap, after)
	}
	// Lock is acquired after mergeability was computed; ReleasePullRequest must
	// re-evaluate under locks and fail, proving no stale mergeability is trusted.
	lock := mustCheckout(t, fx, alice, repo.ID, "docs/a.txt")
	_, err = fx.service.ReleasePullRequest(ctx, owner, repo.ID, cleanPR.Number, service.ReleasePullRequestInput{}, apiMeta())
	if model.Code(err) != "workflow_guard_failed" {
		t.Fatalf("release after post-mergeability lock code = %q, want workflow_guard_failed", model.Code(err))
	}
	mustRelease(t, fx, alice, repo.ID, lock.LockGroupID)
	released, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, cleanPR.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil || released.State != "released" {
		t.Fatalf("release after lock release = %+v err=%v", released, err)
	}
}

func TestMergeabilityReleaseAccessCheckedBeforePRRead(t *testing.T) {
	fx, owner, _, bob, carol, dave, _, repo, _ := prFixture(t)
	ctx := context.Background()
	prMerged := openFeaturePR(t, fx, owner, repo.ID, "access-merged", "access-merged-1", "docs/access-merged.txt", []byte("m\n"))
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, prMerged.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("carol approval: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, prMerged.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release merged PR: %v", err)
	}
	prOpen := openFeaturePR(t, fx, owner, repo.ID, "access-open", "access-open-1", "docs/access-open.txt", []byte("o\n"))
	targets := []int{prOpen.Number, prMerged.Number, 9999}
	for _, actor := range []model.User{dave, bob} {
		firstMessage := ""
		for i, number := range targets {
			_, err := fx.service.ReleasePullRequest(ctx, actor, repo.ID, number, service.ReleasePullRequestInput{}, apiMeta())
			if model.Code(err) != "forbidden" {
				t.Fatalf("actor %s number %d code = %q, want forbidden", actor.Username, number, model.Code(err))
			}
			if i == 0 {
				firstMessage = err.Error()
			} else if err.Error() != firstMessage {
				t.Fatalf("actor %s forbidden messages differ: %q vs %q", actor.Username, firstMessage, err.Error())
			}
		}
	}
}

func TestMergeabilityArchivedAndReadOnlyKeepApprovalsAndChangesRequested(t *testing.T) {
	t.Run("archived repository", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		approvedPR := openFeaturePR(t, fx, owner, repo.ID, "arch-approved", "arch-approved-1", "docs/arch-approved.txt", []byte("a\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, approvedPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		changesPR := openFeaturePR(t, fx, owner, repo.ID, "arch-changes", "arch-changes-1", "docs/arch-changes.txt", []byte("c\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, changesPR.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("carol changes_requested: %v", err)
		}
		if _, err := fx.service.ArchiveRepository(ctx, owner, "work", "part-x", apiMeta()); err != nil {
			t.Fatalf("ArchiveRepository: %v", err)
		}
		approved := requestMergeability(t, fx, owner, repo.ID, approvedPR.Number)
		archivedBlocker := blockerByCode(approved, "repository_archived")
		if archivedBlocker == nil || archivedBlocker.Details["source"] != "repository" {
			t.Fatalf("archived repo blocker = %+v", archivedBlocker)
		}
		if blockerByCode(approved, "approval_required") != nil {
			t.Fatalf("valid approval became ineligible in archived repo: %+v", approved)
		}
		changes := requestMergeability(t, fx, owner, repo.ID, changesPR.Number)
		if blockerByCode(changes, "repository_archived") == nil || blockerByCode(changes, "changes_requested_blocked") == nil {
			t.Fatalf("archived repo changes_requested disappeared: %+v", changes)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, approvedPR.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "repository_archived" {
			t.Fatalf("archived repo release code = %q, want repository_archived", model.Code(err))
		}
	})

	t.Run("archived project", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		carol := rbacUser(t, fx, "carol")
		ownedProject(t, fx, owner, "archproj", "private")
		ctx := context.Background()
		repo, err := fx.service.CreateRepository(ctx, owner, "archproj", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateRepository: %v", err)
		}
		assignTeamMembers(t, fx, owner, "archproj", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{owner.ID}})
		assignTeamMembers(t, fx, owner, "archproj", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}})
		assignTeamMembers(t, fx, owner, "archproj", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}})
		_ = seedFilesBatch(t, fx, owner, repo.ID, "seed-archproj-main", map[string][]byte{"docs/a.txt": []byte("alpha\n")})
		approvedPR := openFeaturePR(t, fx, owner, repo.ID, "archproj-approved", "archproj-approved-1", "docs/archproj-approved.txt", []byte("a\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, approvedPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		changesPR := openFeaturePR(t, fx, owner, repo.ID, "archproj-changes", "archproj-changes-1", "docs/archproj-changes.txt", []byte("c\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, changesPR.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("carol changes_requested: %v", err)
		}
		if _, err := fx.service.ArchiveProject(ctx, owner, "archproj", apiMeta()); err != nil {
			t.Fatalf("ArchiveProject: %v", err)
		}
		approved := requestMergeability(t, fx, owner, repo.ID, approvedPR.Number)
		archivedBlocker := blockerByCode(approved, "project_archived")
		if archivedBlocker == nil || archivedBlocker.Details["source"] != "project" {
			t.Fatalf("archived project blocker = %+v", archivedBlocker)
		}
		if blockerByCode(approved, "approval_required") != nil {
			t.Fatalf("valid approval became ineligible in archived project: %+v", approved)
		}
		changes := requestMergeability(t, fx, owner, repo.ID, changesPR.Number)
		if blockerByCode(changes, "project_archived") == nil || blockerByCode(changes, "changes_requested_blocked") == nil {
			t.Fatalf("archived project changes_requested disappeared: %+v", changes)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, approvedPR.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "project_archived" {
			t.Fatalf("archived project release code = %q, want project_archived", model.Code(err))
		}
	})

	t.Run("done read-only repository", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
		releasePR := openFeaturePR(t, fx, owner, repo.ID, "done-release", "done-release-1", "docs/done-release.txt", []byte("r\n"))
		approvedPR := openFeaturePR(t, fx, owner, repo.ID, "done-approved", "done-approved-1", "docs/done-approved.txt", []byte("a\n"))
		changesPR := openFeaturePR(t, fx, owner, repo.ID, "done-changes", "done-changes-1", "docs/done-changes.txt", []byte("c\n"))
		for _, n := range []int{releasePR.Number, approvedPR.Number} {
			if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, n, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
				t.Fatalf("carol approval %d: %v", n, err)
			}
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, changesPR.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("carol changes_requested: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, releasePR.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release PR to reach done: %v", err)
		}
		approved := requestMergeability(t, fx, owner, repo.ID, approvedPR.Number)
		readOnlyBlocker := blockerByCode(approved, "repository_read_only")
		if readOnlyBlocker == nil || readOnlyBlocker.Details["status"] != "done" {
			t.Fatalf("done repo blocker = %+v", readOnlyBlocker)
		}
		if blockerByCode(approved, "approval_required") != nil {
			t.Fatalf("valid approval became ineligible in done repo: %+v", approved)
		}
		changes := requestMergeability(t, fx, owner, repo.ID, changesPR.Number)
		if blockerByCode(changes, "repository_read_only") == nil || blockerByCode(changes, "changes_requested_blocked") == nil {
			t.Fatalf("done repo changes_requested disappeared: %+v", changes)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, approvedPR.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "repository_read_only" {
			t.Fatalf("done repo release code = %q, want repository_read_only", model.Code(err))
		}
	})
}

func TestMergeabilityReturnsAllFailedWorkflowRulesAndSkipsTheirActions(t *testing.T) {
	fx, owner, alice, _, carol, _, project, repo, _ := prFixture(t)
	ctx := context.Background()
	issuesWorkflow := `apiVersion: parametron.pdm/v1
kind: IssuePRWorkflow
rules:
  - name: pr-merged-fail-a
    event: pr.merged
    guards:
      - blocking-issues-closed
    actions:
      - type: set-work-item-field
        field: card_status
        value: done
  - name: pr-merged-fail-b
    event: pr.merged
    guards:
      - blocking-issues-closed
    actions:
      - type: set-work-item-field
        field: card_status
        value: done
`
	repoWorkflow := `apiVersion: parametron.pdm/v1
kind: RepoWorkflow
approval:
  team: managers
  needed: 1
  ask_again: true
rules:
  - name: submit-for-review
    event: manual.transition
    when:
      field: status
      equals: in-progress
    guards:
      - locks_empty
    actions:
      - type: set-repo-metadata
        field: status
        value: in-review
  - name: merged-fail-a
    event: pr.merged
    when:
      field: status
      equals: in-review
    guards:
      - locks_empty
    actions:
      - type: set-repo-metadata
        field: status
        value: done
      - type: set-repo-readonly
  - name: merged-fail-b
    event: pr.merged
    when:
      field: status
      equals: in-review
    guards:
      - locks_empty
    actions:
      - type: set-repo-metadata
        field: status
        value: done
      - type: set-repo-readonly
`
	_ = updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/issues-pr.yaml", []byte(issuesWorkflow), "all-guards-issues-pr")
	_ = updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(repoWorkflow), "all-guards-repo-lifecycle")
	setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
	pr := openFeaturePR(t, fx, owner, repo.ID, "all-guards", "all-guards-1", "docs/all-guards.txt", []byte("g\n"))
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("carol approval: %v", err)
	}
	blockerIssue, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "Open blocker"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, owner, repo.ID, blockerIssue.Number, service.AddRelationInput{RelationType: "blocks", TargetNumber: pr.Number}, apiMeta()); err != nil {
		t.Fatalf("AddWorkItemRelation blocks: %v", err)
	}
	lock := mustCheckout(t, fx, alice, repo.ID, "docs/a.txt")
	snap := snapshotForReadOnlyCheck(t, fx, repo.ID, pr.Number)
	mergeability := requestMergeability(t, fx, owner, repo.ID, pr.Number)
	if after := snapshotForReadOnlyCheck(t, fx, repo.ID, pr.Number); after != snap {
		t.Fatalf("multi-guard mergeability read mutated state: before=%+v after=%+v", snap, after)
	}
	type guardIdentity struct{ workflow, rule, guard string }
	got := make([]guardIdentity, 0)
	for _, blocker := range mergeability.Blockers {
		if blocker.Code != "workflow_guard_failed" {
			t.Fatalf("unexpected blocker %+v", blocker)
		}
		got = append(got, guardIdentity{
			workflow: blocker.Details["workflow"].(string),
			rule:     blocker.Details["rule"].(string),
			guard:    blocker.Details["guard"].(string),
		})
	}
	want := []guardIdentity{
		{"issues-pr", "pr-merged-fail-a", "blocking-issues-closed"},
		{"issues-pr", "pr-merged-fail-b", "blocking-issues-closed"},
		{"repo-lifecycle", "merged-fail-a", "locks_empty"},
		{"repo-lifecycle", "merged-fail-b", "locks_empty"},
	}
	if len(got) != len(want) {
		t.Fatalf("workflow blockers = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("workflow blocker[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
	repoMeta, err := fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, repoMeta.Fields["status"]) != "in-review" {
		t.Fatalf("failed workflow rules mutated repo metadata: %+v err=%v", repoMeta, err)
	}
	item, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
	if err != nil || decodeMetadataString(t, item.Fields["card_status"]) == "done" {
		t.Fatalf("failed workflow rules mutated PR field: %+v err=%v", item, err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "workflow_guard_failed" {
		t.Fatalf("release blocked by workflow rules code = %q, want workflow_guard_failed", model.Code(err))
	}
	repoMeta, _ = fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if decodeMetadataString(t, repoMeta.Fields["status"]) != "in-review" {
		t.Fatalf("blocked release applied failed workflow actions: %+v", repoMeta.Fields)
	}
	// Retry after resolving blockers; no guard-failure audit should have been
	// written by the mergeability read itself.
	var readAudit int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'workflow.guard_failed' AND scope_id = ?`, repo.ID).Scan(&readAudit); err != nil || readAudit != 1 {
		t.Fatalf("workflow.guard_failed audit count=%d err=%v, want 1 (release only)", readAudit, err)
	}
	mustRelease(t, fx, alice, repo.ID, lock.LockGroupID)
	if _, err := fx.service.CloseWorkItem(ctx, owner, repo.ID, blockerIssue.Number, apiMeta()); err != nil {
		t.Fatalf("close blocker issue: %v", err)
	}
	if mergeability = requestMergeability(t, fx, owner, repo.ID, pr.Number); !mergeability.Mergeable || len(mergeability.Blockers) != 0 {
		t.Fatalf("mergeability after resolving workflow guards = %+v", mergeability)
	}
	released, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil || released.State != "released" {
		t.Fatalf("release after resolving workflow guards = %+v err=%v", released, err)
	}
}

func TestMergeabilityConfigRepoRealApprovalDetails(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	bob := rbacUser(t, fx, "bob")
	carol := rbacUser(t, fx, "carol")
	project := ownedProject(t, fx, owner, "mcfg", "private")
	enablePolicyAdminManagersTeam(t, fx, owner, project)
	assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID, carol.ID}})
	ctx := context.Background()
	files, _ := policypkg.DefaultTemplateFiles()
	lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
	lock48 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 48", 1)
	pr, branch := createConfigPullRequest(t, fx, owner, project, "m-cfg", "m-cfg-1", lock12)
	if _, err := fx.service.AddPullRequestReview(ctx, bob, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("bob stale approval: %v", err)
	}
	_ = commitBranchFile(t, fx, carol, project.ConfigRepoID, branch, "m-cfg-carol", "policies/lock.yaml", []byte(lock48), "modify")
	if _, err := fx.service.AddPullRequestReview(ctx, carol, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("carol last-actor approval: %v", err)
	}
	mergeability := requestMergeability(t, fx, owner, project.ConfigRepoID, pr.Number)
	blocker := blockerByCode(mergeability, "approval_required")
	if blocker == nil {
		t.Fatalf("config approval blocker missing: %+v", mergeability)
	}
	if blocker.Details["required"] != 1 || blocker.Details["valid"] != 0 || blocker.Details["missing"] != 1 ||
		blocker.Details["staleApprovals"] != 1 || blocker.Details["ineligibleApprovals"] != 1 {
		t.Fatalf("config approval details = %+v", blocker.Details)
	}
	_, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if model.Code(err) != "approval_required" {
		t.Fatalf("config release code = %q, want approval_required", model.Code(err))
	}
	var domainErr *model.Error
	if !errorsAs(err, &domainErr) || domainErr.Details["staleApprovals"] != 1 || domainErr.Details["ineligibleApprovals"] != 1 {
		t.Fatalf("config release details = %+v", domainErr)
	}
	// Bob's current-head approval is now valid; mergeability and release agree.
	if _, err := fx.service.AddPullRequestReview(ctx, bob, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("bob current approval: %v", err)
	}
	mergeability = requestMergeability(t, fx, owner, project.ConfigRepoID, pr.Number)
	if !mergeability.Mergeable || len(mergeability.Blockers) != 0 {
		t.Fatalf("config mergeability after valid approval = %+v", mergeability)
	}
	released, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil || released.State != "released" {
		t.Fatalf("config release after valid approval = %+v err=%v", released, err)
	}
}
