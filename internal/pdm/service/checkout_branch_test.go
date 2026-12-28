package service_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func countRepoFileLocks(t *testing.T, fx fixture, repoID int64) int {
	t.Helper()
	var count int
	if err := fx.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM file_locks WHERE repo_id = ?`, repoID).Scan(&count); err != nil {
		t.Fatalf("count file locks: %v", err)
	}
	return count
}

func branchExists(t *testing.T, fx fixture, repoID int64, name string) bool {
	t.Helper()
	result, err := fx.service.ListBranches(context.Background(), fx.user, repoID)
	if err != nil {
		t.Fatalf("ListBranches: %v", err)
	}
	for _, branch := range result.Branches {
		if branch.Name == name {
			return true
		}
	}
	return false
}

func TestCheckoutCreateBranchMechanicalPermissionAndAtomicLocks(t *testing.T) {
	fx, owner, alice, bob, _, _, _, repo, mainCommit := prFixture(t)
	ctx := context.Background()
	// mechanical does not hold repo:write, so standalone branch creation is denied.
	if _, err := fx.service.CreateBranch(ctx, alice, repo.ID, service.CreateBranchInput{Name: "standalone-denied"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("mechanical standalone CreateBranch code = %q, want forbidden", model.Code(err))
	}
	result, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
		Branch: "feature-checkout", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("mechanical checkout create branch: %v", err)
	}
	if result.Branch != "feature-checkout" || result.BaseCommitSHA != mainCommit || result.LockGroupID == "" {
		t.Fatalf("unexpected create-branch checkout result: %+v", result)
	}
	branch, err := fx.service.GetBranch(ctx, alice, repo.ID, "feature-checkout")
	if err != nil || branch.HeadCommitSHA != mainCommit || branch.Default {
		t.Fatalf("created branch = %+v err=%v", branch, err)
	}
	if !branchExists(t, fx, repo.ID, "feature-checkout") {
		t.Fatal("created branch missing from branch list")
	}
	var branchAudit int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.branch_created' AND scope_id = ? AND metadata_json LIKE '%"branch":"feature-checkout"%'`, repo.ID).Scan(&branchAudit); err != nil || branchAudit != 1 {
		t.Fatalf("branch_created audit count=%d err=%v, want 1", branchAudit, err)
	}
	if _, err := fx.service.ReleaseLockGroup(ctx, alice, repo.ID, result.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("release lock group: %v", err)
	}

	// Read-only viewer cannot create a branch through checkout.
	if _, err := fx.service.Checkout(ctx, bob, repo.ID, service.CheckoutInput{
		Branch: "readonly-denied", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("read-only checkout create branch code = %q, want forbidden", model.Code(err))
	}
	if branchExists(t, fx, repo.ID, "readonly-denied") || countRepoFileLocks(t, fx, repo.ID) != 0 {
		t.Fatal("read-only checkout left branch or locks behind")
	}

	// Existing branch, invalid name, and invalid start point fail without side effects.
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
		Branch: "feature-checkout", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta()); model.Code(err) != "branch_exists" {
		t.Fatalf("existing branch checkout create code = %q, want branch_exists", model.Code(err))
	}
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
		Branch: "bad name", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta()); model.Code(err) != "invalid_branch_name" {
		t.Fatalf("invalid branch name code = %q, want invalid_branch_name", model.Code(err))
	}
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
		Branch: "missing-start", StartPoint: "no-such-branch", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta()); model.Code(err) != "invalid_branch_start" {
		t.Fatalf("invalid start point code = %q, want invalid_branch_start", model.Code(err))
	}
	if branchExists(t, fx, repo.ID, "missing-start") || countRepoFileLocks(t, fx, repo.ID) != 0 {
		t.Fatal("failed create-branch checkout leaked branch or locks")
	}
	_ = owner
}

func TestCheckoutCreateBranchLockConflictLeavesNoBranch(t *testing.T) {
	fx, owner, alice, _, _, dave, _, repo, _ := prFixture(t)
	ctx := context.Background()
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID, dave.ID}})
	held, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
	if err != nil || held.LockGroupID == "" {
		t.Fatalf("hold lock checkout = %+v err=%v", held, err)
	}
	_, err = fx.service.Checkout(ctx, dave, repo.ID, service.CheckoutInput{
		Branch: "conflict-branch", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta())
	if model.Code(err) != "lock_conflict" {
		t.Fatalf("lock conflict create branch code = %q, want lock_conflict", model.Code(err))
	}
	if branchExists(t, fx, repo.ID, "conflict-branch") {
		t.Fatal("lock conflict left a newly created branch behind")
	}
	var daveLocks int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE repo_id = ? AND owner_id = ?`, repo.ID, dave.ID).Scan(&daveLocks); err != nil || daveLocks != 0 {
		t.Fatalf("lock conflict leaked dave locks=%d err=%v", daveLocks, err)
	}
	if countRepoFileLocks(t, fx, repo.ID) != 1 {
		t.Fatalf("expected only alice's held lock, got %d", countRepoFileLocks(t, fx, repo.ID))
	}
	if _, err := fx.service.ReleaseLockGroup(ctx, alice, repo.ID, held.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("release held lock: %v", err)
	}
}

func TestCheckoutCreateBranchInterruptionRollbackAndLockRecovery(t *testing.T) {
	fx, _, alice, _, _, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	// Error between lock acquisition and branch creation rolls back locks.
	service.SetCheckoutBranchHookForTest(fx.service, func(stage string) error {
		if stage == "after_locks_acquired" {
			return errors.New("simulated checkout interruption")
		}
		return nil
	})
	_, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
		Branch: "interrupted-error", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta())
	if err == nil {
		t.Fatal("expected checkout interruption error")
	}
	service.SetCheckoutBranchHookForTest(fx.service, nil)
	if branchExists(t, fx, repo.ID, "interrupted-error") || countRepoFileLocks(t, fx, repo.ID) != 0 {
		t.Fatal("interrupted checkout left branch or locks behind")
	}

	// Simulated process crash after lock acquisition and before branch creation:
	// no branch exists, lock remains until lease expiry/recovery, then retry works.
	service.SetCheckoutBranchHookForTest(fx.service, func(stage string) error {
		if stage == "after_locks_acquired" {
			panic("simulated process crash")
		}
		return nil
	})
	func() {
		defer func() {
			if recovered := recover(); recovered == nil {
				t.Fatal("expected simulated crash panic")
			}
		}()
		_, _ = fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
			Branch: "crash-branch", CreateBranch: true, Paths: []string{"docs/a.txt"},
		}, apiMeta())
	}()
	service.SetCheckoutBranchHookForTest(fx.service, nil)
	if branchExists(t, fx, repo.ID, "crash-branch") {
		t.Fatal("crash before branch creation left branch behind")
	}
	if countRepoFileLocks(t, fx, repo.ID) != 1 {
		t.Fatalf("expected crash to leave lease-covered lock, got %d", countRepoFileLocks(t, fx, repo.ID))
	}
	recovery, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC().Add(48 * time.Hour), IntentStaleAfter: time.Hour, OrphanGrace: time.Hour,
	})
	if err != nil || recovery.ExpiredLocks == 0 || countRepoFileLocks(t, fx, repo.ID) != 0 {
		t.Fatalf("recovery expiry = %+v locks=%d err=%v", recovery, countRepoFileLocks(t, fx, repo.ID), err)
	}
	result, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
		Branch: "crash-branch", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta())
	if err != nil || result.Branch != "crash-branch" || result.LockGroupID == "" {
		t.Fatalf("retry after crash recovery = %+v err=%v", result, err)
	}
	if _, err := fx.service.ReleaseLockGroup(ctx, alice, repo.ID, result.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("release retry lock: %v", err)
	}
}

func TestCheckoutCreateBranchConcurrentSameNameOnlyOneSucceeds(t *testing.T) {
	fx, owner, alice, _, _, dave, _, repo, _ := prFixture(t)
	ctx := context.Background()
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID, dave.ID}})
	start := make(chan struct{})
	type outcome struct {
		result service.CheckoutResult
		err    error
	}
	outcomes := make(chan outcome, 2)
	var wg sync.WaitGroup
	for _, actor := range []model.User{alice, dave} {
		wg.Add(1)
		go func(actor model.User) {
			defer wg.Done()
			<-start
			result, err := fx.service.Checkout(ctx, actor, repo.ID, service.CheckoutInput{
				Branch: "race-branch", CreateBranch: true, Paths: []string{"docs/a.txt"},
			}, apiMeta())
			outcomes <- outcome{result: result, err: err}
		}(actor)
	}
	close(start)
	wg.Wait()
	close(outcomes)
	successes := 0
	failures := 0
	winnerGroup := ""
	for outcome := range outcomes {
		if outcome.err == nil {
			successes++
			winnerGroup = outcome.result.LockGroupID
			continue
		}
		failures++
		if model.Code(outcome.err) != "branch_exists" {
			t.Fatalf("concurrent loser code = %q, want branch_exists", model.Code(outcome.err))
		}
	}
	if successes != 1 || failures != 1 {
		t.Fatalf("concurrent results successes=%d failures=%d, want 1/1", successes, failures)
	}
	if !branchExists(t, fx, repo.ID, "race-branch") || countRepoFileLocks(t, fx, repo.ID) != 1 {
		t.Fatalf("concurrent state branch=%v locks=%d", branchExists(t, fx, repo.ID, "race-branch"), countRepoFileLocks(t, fx, repo.ID))
	}
	for _, actor := range []model.User{alice, dave} {
		_, _ = fx.service.ReleaseLockGroup(ctx, actor, repo.ID, winnerGroup, apiMeta())
	}
}

func TestCheckoutCreateBranchArchivedAndReadOnlyRejected(t *testing.T) {
	t.Run("archived repository", func(t *testing.T) {
		fx, owner, alice, _, _, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		if _, err := fx.service.ArchiveRepository(ctx, owner, "work", "part-x", apiMeta()); err != nil {
			t.Fatalf("ArchiveRepository: %v", err)
		}
		_, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
			Branch: "archived-branch", CreateBranch: true, Paths: []string{"docs/a.txt"},
		}, apiMeta())
		if model.Code(err) != "repository_archived" {
			t.Fatalf("archived checkout create branch code = %q, want repository_archived", model.Code(err))
		}
		if branchExists(t, fx, repo.ID, "archived-branch") || countRepoFileLocks(t, fx, repo.ID) != 0 {
			t.Fatal("archived checkout created branch or locks")
		}
	})

	t.Run("archived project", func(t *testing.T) {
		fx, owner, alice, _, _, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		if _, err := fx.service.ArchiveProject(ctx, owner, "work", apiMeta()); err != nil {
			t.Fatalf("ArchiveProject: %v", err)
		}
		_, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
			Branch: "archived-project-branch", CreateBranch: true, Paths: []string{"docs/a.txt"},
		}, apiMeta())
		if model.Code(err) != "project_archived" {
			t.Fatalf("archived project checkout create branch code = %q, want project_archived", model.Code(err))
		}
		if branchExists(t, fx, repo.ID, "archived-project-branch") || countRepoFileLocks(t, fx, repo.ID) != 0 {
			t.Fatal("archived project checkout created branch or locks")
		}
	})

	t.Run("done read-only repository", func(t *testing.T) {
		fx, owner, alice, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
		pr := openFeaturePR(t, fx, owner, repo.ID, "readonly-release", "readonly-release-1", "docs/readonly-release.txt", []byte("r\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release to done: %v", err)
		}
		_, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
			Branch: "readonly-branch", CreateBranch: true, Paths: []string{"docs/a.txt"},
		}, apiMeta())
		if model.Code(err) != "forbidden" {
			t.Fatalf("read-only checkout create branch code = %q, want forbidden", model.Code(err))
		}
		if branchExists(t, fx, repo.ID, "readonly-branch") || countRepoFileLocks(t, fx, repo.ID) != 0 {
			t.Fatal("read-only checkout created branch or locks")
		}
	})
}

func TestCheckoutCreateBranchPartialAndDependencyLockRequirements(t *testing.T) {
	t.Run("partial all conflicts", func(t *testing.T) {
		fx, owner, alice, _, _, dave, _, repo, _ := prFixture(t)
		ctx := context.Background()
		assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID, dave.ID}})
		held, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt", "docs/b.txt"}}, apiMeta())
		if err != nil || held.LockGroupID == "" {
			t.Fatalf("hold locks checkout = %+v err=%v", held, err)
		}
		_, err = fx.service.Checkout(ctx, dave, repo.ID, service.CheckoutInput{
			Branch: "partial-all-conflict", CreateBranch: true, Partial: true,
			Paths: []string{"docs/a.txt", "docs/b.txt"},
		}, apiMeta())
		if model.Code(err) != "lock_conflict" {
			t.Fatalf("partial all conflict code = %q, want lock_conflict (err=%v)", model.Code(err), err)
		}
		var domainErr *model.Error
		if !errorsAs(err, &domainErr) {
			t.Fatalf("expected domain error details, got %v", err)
		}
		conflictPaths, ok := domainErr.Details["paths"].([]string)
		if !ok || len(conflictPaths) != 2 || conflictPaths[0] != "docs/a.txt" || conflictPaths[1] != "docs/b.txt" {
			t.Fatalf("partial all conflict paths = %#v", domainErr.Details["paths"])
		}
		if _, ok := domainErr.Details["conflicts"]; !ok {
			t.Fatalf("partial all conflict missing conflicts details: %+v", domainErr.Details)
		}
		if branchExists(t, fx, repo.ID, "partial-all-conflict") {
			t.Fatal("partial all-conflict create_branch created branch")
		}
		var daveLocks int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE repo_id = ? AND owner_id = ?`, repo.ID, dave.ID).Scan(&daveLocks); err != nil || daveLocks != 0 {
			t.Fatalf("partial all-conflict leaked dave locks=%d err=%v", daveLocks, err)
		}
		mustRelease(t, fx, alice, repo.ID, held.LockGroupID)
	})

	t.Run("partial some conflicts continues", func(t *testing.T) {
		fx, owner, alice, _, _, dave, _, repo, _ := prFixture(t)
		ctx := context.Background()
		assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID, dave.ID}})
		held, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
		if err != nil || held.LockGroupID == "" {
			t.Fatalf("hold docs/a checkout = %+v err=%v", held, err)
		}
		result, err := fx.service.Checkout(ctx, dave, repo.ID, service.CheckoutInput{
			Branch: "partial-some-conflict", CreateBranch: true, Partial: true,
			Paths: []string{"docs/a.txt", "docs/b.txt"},
		}, apiMeta())
		if err != nil {
			t.Fatalf("partial some conflict checkout: %v", err)
		}
		if !result.Partial || len(result.Conflicts) != 1 || result.Conflicts[0].Path != "docs/a.txt" ||
			result.Branch != "partial-some-conflict" || !branchExists(t, fx, repo.ID, "partial-some-conflict") {
			t.Fatalf("unexpected partial some conflict checkout: %+v", result)
		}
		var daveLocks int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE repo_id = ? AND owner_id = ?`, repo.ID, dave.ID).Scan(&daveLocks); err != nil || daveLocks != 1 {
			t.Fatalf("partial some conflict dave locks=%d err=%v, want 1", daveLocks, err)
		}
		mustRelease(t, fx, dave, repo.ID, result.LockGroupID)
		mustRelease(t, fx, alice, repo.ID, held.LockGroupID)
	})

	t.Run("dependency scope all excluded", func(t *testing.T) {
		fx, owner, alice, _, _, _, _, repo, mainCommit := prFixture(t)
		ctx := context.Background()
		if _, err := fx.service.IngestDependencyGraph(ctx, owner, repo.ID, service.DependencyGraphInput{
			CommitSHA: mainCommit, Source: "local_checkin",
			Edges: []model.DependencyEdge{{Path: "library/bolt.FCStd", DependsOn: []string{"library/other.FCStd"}}},
		}, apiMeta()); err != nil {
			t.Fatalf("IngestDependencyGraph: %v", err)
		}
		_, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
			Scope: "dependencies", Branch: "dependency-excluded", CreateBranch: true,
			Paths: []string{"library/bolt.FCStd"},
		}, apiMeta())
		if model.Code(err) != "invalid_request" {
			t.Fatalf("dependency all-excluded create_branch code = %q, want invalid_request (err=%v)", model.Code(err), err)
		}
		var domainErr *model.Error
		if !errorsAs(err, &domainErr) {
			t.Fatalf("expected domain error details, got %v", err)
		}
		excluded, ok := domainErr.Details["excludedPaths"].([]string)
		if !ok || len(excluded) != 2 {
			t.Fatalf("dependency all-excluded details = %+v", domainErr.Details)
		}
		if branchExists(t, fx, repo.ID, "dependency-excluded") || countRepoFileLocks(t, fx, repo.ID) != 0 {
			t.Fatal("dependency all-excluded create_branch left branch or locks")
		}
	})
}

func TestCheckoutCreateBranchRollbackAfterBranchCreated(t *testing.T) {
	fx, _, alice, _, _, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	if _, err := fx.db.ExecContext(ctx,
		`CREATE TRIGGER cut_checkout_branch_audit BEFORE INSERT ON audit_events
		 WHEN NEW.action = 'repo.branch_created' BEGIN SELECT RAISE(ABORT, 'cut branch audit'); END`,
	); err != nil {
		t.Fatalf("create branch audit trigger: %v", err)
	}
	_, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
		Branch: "rollback-after-create", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta())
	if _, dropErr := fx.db.ExecContext(ctx, `DROP TRIGGER cut_checkout_branch_audit`); dropErr != nil {
		t.Fatalf("drop audit trigger: %v", dropErr)
	}
	if err == nil || model.Code(err) != "storage_failed" {
		t.Fatalf("audit-cut checkout error = %v code=%q, want storage_failed", err, model.Code(err))
	}
	if branchExists(t, fx, repo.ID, "rollback-after-create") {
		t.Fatal("branch remained after post-creation audit failure")
	}
	if countRepoFileLocks(t, fx, repo.ID) != 0 {
		t.Fatalf("locks remained after post-creation audit failure: %d", countRepoFileLocks(t, fx, repo.ID))
	}
}

func TestCheckoutAndCreateBranchRejectPrefixConflicts(t *testing.T) {
	fx, owner, alice, _, _, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "m1", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("create m1: %v", err)
	}
	assertConflict := func(label string, err error, expected string) {
		t.Helper()
		if model.Code(err) != "branch_exists" {
			t.Fatalf("%s code = %q, want branch_exists (err=%v)", label, model.Code(err), err)
		}
		var domainErr *model.Error
		if !errorsAs(err, &domainErr) || domainErr.Details["conflictingBranch"] != expected {
			t.Fatalf("%s details = %+v, want conflictingBranch=%q", label, domainErr, expected)
		}
		if !strings.Contains(err.Error(), expected) {
			t.Fatalf("%s error text %q does not name conflicting branch %q", label, err.Error(), expected)
		}
	}
	_, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "m1/sub", StartPoint: "main"}, apiMeta())
	assertConflict("CreateBranch m1/sub", err, "m1")
	_, err = fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
		Branch: "m1/sub", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta())
	assertConflict("Checkout m1/sub", err, "m1")
	if branchExists(t, fx, repo.ID, "m1/sub") || countRepoFileLocks(t, fx, repo.ID) != 0 {
		t.Fatal("prefix conflict left branch or locks")
	}

	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "x/y", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("create x/y: %v", err)
	}
	_, err = fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "x", StartPoint: "main"}, apiMeta())
	assertConflict("CreateBranch x", err, "x/y")
	_, err = fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
		Branch: "x", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta())
	assertConflict("Checkout x", err, "x/y")
	if branchExists(t, fx, repo.ID, "x") || countRepoFileLocks(t, fx, repo.ID) != 0 {
		t.Fatal("reverse prefix conflict left branch or locks")
	}
}

func TestCheckoutAndCreateBranchRejectPendingMergeSourceNameUnderLock(t *testing.T) {
	fx, owner, alice, _, carol, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	pr := openFeaturePR(t, fx, owner, repo.ID, "pending-recreate", "pending-recreate-1", "docs/pending-recreate.txt", []byte("p\n"))
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve: %v", err)
	}
	installCrashAt(t, fx, "after_source_delete")
	releasePullRequestExpectingCrash(t, fx, owner, repo.ID, pr.Number)
	service.SetMergeCrashHookForTest(fx.service, nil)
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "pending-recreate", StartPoint: "main"}, apiMeta()); model.Code(err) != "merge_in_progress" {
		t.Fatalf("CreateBranch pending merge name code = %q, want merge_in_progress", model.Code(err))
	}
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
		Branch: "pending-recreate", CreateBranch: true, Paths: []string{"docs/a.txt"},
	}, apiMeta()); model.Code(err) != "merge_in_progress" {
		t.Fatalf("Checkout create branch pending merge name code = %q, want merge_in_progress", model.Code(err))
	}
	if branchExists(t, fx, repo.ID, "pending-recreate") || countRepoFileLocks(t, fx, repo.ID) != 0 {
		t.Fatal("pending merge name rejection created branch or locks")
	}
	result := runMergeRecovery(t, fx, time.Now().UTC().Add(time.Hour), time.Hour)
	if result.MergesRecovered != 1 {
		t.Fatalf("recovery after pending branch recreation test = %+v", result)
	}
	released, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
	if err != nil || released.State != "released" {
		t.Fatalf("PR after recovery = %+v err=%v", released, err)
	}
}
