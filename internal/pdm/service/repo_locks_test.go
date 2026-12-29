package service_test

import (
	"context"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func mustCheckoutRepo(t *testing.T, fx fixture, actor model.User, repoID int64, input service.CheckoutInput) service.CheckoutResult {
	t.Helper()
	result, err := fx.service.Checkout(context.Background(), actor, repoID, input, apiMeta())
	if err != nil {
		t.Fatalf("repo checkout (%s): %v", actor.Username, err)
	}
	return result
}

func TestRepoLockConflictsWithFileDependenciesAndRepoLocks(t *testing.T) {
	t.Run("repo vs file both directions", func(t *testing.T) {
		fx, owner, alice, _, _, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		aliceFile := mustCheckout(t, fx, alice, repo.ID, "docs/a.txt")
		if _, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Scope: "repo"}, apiMeta()); model.Code(err) != "lock_conflict" {
			t.Fatalf("repo checkout over file lock code = %q, want lock_conflict (err=%v)", model.Code(err), err)
		}
		mustRelease(t, fx, alice, repo.ID, aliceFile.LockGroupID)

		ownerRepo := mustCheckoutRepo(t, fx, owner, repo.ID, service.CheckoutInput{Scope: "repo"})
		if ownerRepo.LockScope != "repo" || ownerRepo.LockGroupID == "" || ownerRepo.LockExpiresAt == nil {
			t.Fatalf("unexpected repo checkout: %+v", ownerRepo)
		}
		for _, file := range ownerRepo.Files {
			if !file.Locked || !file.Writable || file.LockID == nil || file.LockGroupID != ownerRepo.LockGroupID {
				t.Fatalf("repo lock must cover tree file: %+v", file)
			}
		}
		for _, paths := range [][]string{{"docs/a.txt"}, {"new/not-in-tree.txt"}} {
			if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Scope: "file", Paths: paths}, apiMeta()); model.Code(err) != "lock_conflict" {
				t.Fatalf("file checkout %v under repo lock code = %q, want lock_conflict (err=%v)", paths, model.Code(err), err)
			}
		}
		mustRelease(t, fx, owner, repo.ID, ownerRepo.LockGroupID)
	})

	t.Run("repo vs dependencies both directions", func(t *testing.T) {
		fx, owner, alice, _, _, _, _, repo, mainCommit := prFixture(t)
		ctx := context.Background()
		if _, err := fx.service.IngestDependencyGraph(ctx, owner, repo.ID, service.DependencyGraphInput{
			CommitSHA: mainCommit,
			Source:    "local_checkin",
			Edges:     []model.DependencyEdge{{Path: "docs/a.txt", DependsOn: []string{"docs/b.txt"}}},
		}, apiMeta()); err != nil {
			t.Fatalf("IngestDependencyGraph: %v", err)
		}
		aliceDeps, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
			Scope: "dependencies", Paths: []string{"docs/a.txt"},
		}, apiMeta())
		if err != nil {
			t.Fatalf("dependency checkout: %v", err)
		}
		if _, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Scope: "repo"}, apiMeta()); model.Code(err) != "lock_conflict" {
			t.Fatalf("repo checkout over dependency lock code = %q, want lock_conflict (err=%v)", model.Code(err), err)
		}
		mustRelease(t, fx, alice, repo.ID, aliceDeps.LockGroupID)

		ownerRepo := mustCheckoutRepo(t, fx, owner, repo.ID, service.CheckoutInput{Scope: "repo"})
		if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
			Scope: "dependencies", Paths: []string{"docs/a.txt"},
		}, apiMeta()); model.Code(err) != "lock_conflict" {
			t.Fatalf("dependency checkout under repo lock code = %q, want lock_conflict (err=%v)", model.Code(err), err)
		}
		mustRelease(t, fx, owner, repo.ID, ownerRepo.LockGroupID)
	})

	t.Run("repo vs repo", func(t *testing.T) {
		fx, owner, alice, _, _, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		ownerRepo := mustCheckoutRepo(t, fx, owner, repo.ID, service.CheckoutInput{Scope: "repo"})
		if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Scope: "repo"}, apiMeta()); model.Code(err) != "lock_conflict" {
			t.Fatalf("second repo lock code = %q, want lock_conflict (err=%v)", model.Code(err), err)
		}
		mustRelease(t, fx, owner, repo.ID, ownerRepo.LockGroupID)
		aliceRepo := mustCheckoutRepo(t, fx, alice, repo.ID, service.CheckoutInput{Scope: "repo"})
		if _, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Scope: "repo"}, apiMeta()); model.Code(err) != "lock_conflict" {
			t.Fatalf("repo lock after release code = %q, want lock_conflict (err=%v)", model.Code(err), err)
		}
		mustRelease(t, fx, alice, repo.ID, aliceRepo.LockGroupID)
	})
}

func TestRepoLockAtomicBranchHeartbeatTransferAndRelease(t *testing.T) {
	fx, owner, alice, _, _, _, _, repo, _ := prFixture(t)
	ctx := context.Background()

	created := mustCheckoutRepo(t, fx, alice, repo.ID, service.CheckoutInput{
		Scope: "repo", Branch: "repo-scope-branch", CreateBranch: true,
	})
	if created.Branch != "repo-scope-branch" || created.LockScope != "repo" || created.LockGroupID == "" {
		t.Fatalf("unexpected atomic repo branch checkout: %+v", created)
	}
	if !branchExists(t, fx, repo.ID, "repo-scope-branch") {
		t.Fatal("repo-scope checkout with create_branch did not create the branch")
	}
	mustRelease(t, fx, alice, repo.ID, created.LockGroupID)

	held := mustCheckoutRepo(t, fx, owner, repo.ID, service.CheckoutInput{Scope: "repo"})
	_, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{
		Scope: "repo", Branch: "repo-conflict-branch", CreateBranch: true,
	}, apiMeta())
	if model.Code(err) != "lock_conflict" {
		t.Fatalf("conflicting repo branch creation code = %q, want lock_conflict (err=%v)", model.Code(err), err)
	}
	if branchExists(t, fx, repo.ID, "repo-conflict-branch") {
		t.Fatal("conflicting repo branch creation left a branch behind")
	}

	heartbeat, err := fx.service.HeartbeatLocks(ctx, owner, repo.ID, service.LockHeartbeatInput{LockGroupID: held.LockGroupID}, apiMeta())
	if err != nil {
		t.Fatalf("HeartbeatLocks: %v", err)
	}
	if len(heartbeat.ExtendedPaths) != 1 || heartbeat.ExtendedPaths[0] != model.RepoLockPath || heartbeat.ExpiresAt == nil {
		t.Fatalf("unexpected repo heartbeat: %+v", heartbeat)
	}

	groupLocks, err := fx.store.GetLockGroup(ctx, repo.ID, held.LockGroupID)
	if err != nil || len(groupLocks) != 1 || groupLocks[0].Scope != "repo" || groupLocks[0].Path != model.RepoLockPath {
		t.Fatalf("unexpected repo lock group: %+v err=%v", groupLocks, err)
	}
	transferred, err := fx.service.TransferLock(ctx, owner, repo.ID, groupLocks[0].ID, service.LockTransferInput{Username: "alice"}, apiMeta())
	if err != nil {
		t.Fatalf("TransferLock repo: %v", err)
	}
	if transferred.OwnerID != alice.ID || transferred.Scope != "repo" {
		t.Fatalf("unexpected transferred repo lock: %+v", transferred)
	}
	aliceHeartbeat, err := fx.service.HeartbeatLocks(ctx, alice, repo.ID, service.LockHeartbeatInput{LockGroupID: held.LockGroupID}, apiMeta())
	if err != nil || len(aliceHeartbeat.ExtendedPaths) != 1 {
		t.Fatalf("alice repo heartbeat = %+v err=%v", aliceHeartbeat, err)
	}
	released := mustRelease(t, fx, alice, repo.ID, held.LockGroupID)
	if len(released.ReleasedPaths) != 1 || released.ReleasedPaths[0] != model.RepoLockPath {
		t.Fatalf("unexpected released repo paths: %+v", released)
	}
	if count := countRepoFileLocks(t, fx, repo.ID); count != 0 {
		t.Fatalf("repo release left %d lock rows", count)
	}
}

func TestRepoLockAllowsNewFileCheckinAndClearsOnCheckinAndRelease(t *testing.T) {
	fx, owner, _, _, _, _, _, repo, mainCommit := prFixture(t)
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	ctx := context.Background()

	held := mustCheckoutRepo(t, fx, owner, repo.ID, service.CheckoutInput{Scope: "repo"})
	digest := uploadObject(t, fx, []byte("brand new file under repo lock\n"))
	result, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		BaseCommitSHA:  mainCommit,
		IdempotencyKey: "repo-lock-new-file",
		Changes:        []model.CheckinChange{{Path: "new/created-under-repo-lock.txt", Action: "add", SHA256: digest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("checkin new file under repo lock: %v", err)
	}
	if len(result.ChangedPaths) != 1 || result.ChangedPaths[0] != "new/created-under-repo-lock.txt" {
		t.Fatalf("unexpected checkin result: %+v", result)
	}
	if active, err := fx.store.ActiveLocksForRepoOwner(ctx, repo.ID, owner.ID, time.Now().UTC()); err != nil || len(active) != 0 {
		t.Fatalf("repo lock must be cleared after checkin: active=%+v err=%v", active, err)
	}
	if _, err := fx.store.GetLockGroup(ctx, repo.ID, held.LockGroupID); model.Code(err) != "not_found" {
		t.Fatalf("repo lock group after checkin code = %q, want not_found (err=%v)", model.Code(err), err)
	}

	again := mustCheckoutRepo(t, fx, owner, repo.ID, service.CheckoutInput{Scope: "repo"})
	released := mustRelease(t, fx, owner, repo.ID, again.LockGroupID)
	if len(released.ReleasedPaths) != 1 || released.ReleasedPaths[0] != model.RepoLockPath {
		t.Fatalf("unexpected release paths: %+v", released)
	}
	if count := countRepoFileLocks(t, fx, repo.ID); count != 0 {
		t.Fatalf("repo release left %d lock rows", count)
	}
	afterRelease := mustCheckoutRepo(t, fx, owner, repo.ID, service.CheckoutInput{Scope: "repo"})
	mustRelease(t, fx, owner, repo.ID, afterRelease.LockGroupID)
}

func TestRepoLockAllowsReadAccessWhileHeld(t *testing.T) {
	fx, owner, _, bob, _, _, _, repo, mainCommit := prFixture(t)
	ctx := context.Background()
	held := mustCheckoutRepo(t, fx, owner, repo.ID, service.CheckoutInput{Scope: "repo"})
	defer mustRelease(t, fx, owner, repo.ID, held.LockGroupID)

	if _, err := fx.service.ListRepositories(ctx, bob, "work"); err != nil {
		t.Fatalf("reader ListRepositories under repo lock: %v", err)
	}
	if _, err := fx.service.GetRepository(ctx, bob, "work", "part-x"); err != nil {
		t.Fatalf("reader GetRepository under repo lock: %v", err)
	}
	tree, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{Branch: "main"})
	if err != nil {
		t.Fatalf("reader ListRepositoryTree under repo lock: %v", err)
	}
	if tree.CommitSHA != mainCommit || len(tree.Entries) == 0 {
		t.Fatalf("unexpected reader tree under repo lock: %+v", tree)
	}
	if _, err := fx.service.GetRepositoryFile(ctx, bob, repo.ID, "main", "", "docs/a.txt"); err != nil {
		t.Fatalf("reader GetRepositoryFile under repo lock: %v", err)
	}
	if _, err := fx.service.ListRepositoryCommits(ctx, bob, repo.ID, "main", "", 10, 0); err != nil {
		t.Fatalf("reader ListRepositoryCommits under repo lock: %v", err)
	}
}

func TestRepoLockAllowsFirstNewFileCheckinInEmptyRepository(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	repo := setupTaskRepo(t, fx)
	held := mustCheckoutRepo(t, fx, fx.user, repo.ID, service.CheckoutInput{Scope: "repo"})
	if held.BaseCommitSHA != "" || len(held.Files) != 0 || held.LockScope != "repo" || held.LockGroupID == "" {
		t.Fatalf("unexpected empty-repo repo checkout: %+v", held)
	}
	digest := uploadObject(t, fx, []byte("first file\n"))
	result, err := fx.service.Checkin(ctx, fx.user, repo.ID, service.CheckinInput{
		BaseCommitSHA:  "",
		IdempotencyKey: "repo-lock-empty-first-file",
		Changes:        []model.CheckinChange{{Path: "first.txt", Action: "add", SHA256: digest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("first checkin under repo lock: %v", err)
	}
	if len(result.CommitSHA) != 40 || len(result.ChangedPaths) != 1 || result.ChangedPaths[0] != "first.txt" {
		t.Fatalf("unexpected first checkin result: %+v", result)
	}
	if _, err := fx.store.GetLockGroup(ctx, repo.ID, held.LockGroupID); model.Code(err) != "not_found" {
		t.Fatalf("repo lock after empty-repo checkin code = %q, want not_found (err=%v)", model.Code(err), err)
	}
}
