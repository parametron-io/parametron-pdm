package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func branchProjectFixture(t *testing.T) (fixture, model.User, model.Project, model.Repository, string) {
	t.Helper()
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	project := ownedProject(t, fx, owner, "work", "private")
	repo, err := fx.service.CreateRepository(context.Background(), owner, "work", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	commit := seedRepoFile(t, fx, owner, repo.ID, "docs/a.txt", "seed-main", []byte("main-content\n"))
	return fx, owner, project, repo, commit
}

func TestBranchLifecycleValidationPermissionsAndAudit(t *testing.T) {
	fx, owner, _, repo, _ := branchProjectFixture(t)
	ctx := context.Background()

	// Fresh repositories expose the logical unborn default branch.
	unbornRepo, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "empty-repo"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository empty: %v", err)
	}
	list, err := fx.service.ListBranches(ctx, owner, unbornRepo.ID)
	if err != nil {
		t.Fatalf("ListBranches unborn: %v", err)
	}
	if len(list.Branches) != 1 || list.Branches[0].Name != "main" || !list.Branches[0].Default || list.Branches[0].HeadCommitSHA != "" {
		t.Fatalf("unexpected unborn branches: %+v", list.Branches)
	}
	mainBranch, err := fx.service.GetBranch(ctx, owner, unbornRepo.ID, "main")
	if err != nil || mainBranch.Name != "main" || mainBranch.HeadCommitSHA != "" || !mainBranch.Default {
		t.Fatalf("GetBranch unborn main = %+v err=%v", mainBranch, err)
	}
	if _, err := fx.service.GetBranch(ctx, owner, unbornRepo.ID, "missing"); model.Code(err) != "branch_not_found" {
		t.Fatalf("missing branch code = %q, want branch_not_found", model.Code(err))
	}
	if _, err := fx.service.GetBranch(ctx, owner, unbornRepo.ID, "bad name"); model.Code(err) != "invalid_branch_name" {
		t.Fatalf("invalid branch name code = %q, want invalid_branch_name", model.Code(err))
	}
	if _, err := fx.service.CreateBranch(ctx, owner, unbornRepo.ID, service.CreateBranchInput{Name: "main"}, apiMeta()); model.Code(err) != "branch_exists" {
		t.Fatalf("create default branch code = %q, want branch_exists", model.Code(err))
	}
	if _, err := fx.service.CreateBranch(ctx, owner, unbornRepo.ID, service.CreateBranchInput{Name: "feature"}, apiMeta()); model.Code(err) != "invalid_branch_start" {
		t.Fatalf("unborn branch start code = %q, want invalid_branch_start", model.Code(err))
	}
	if _, err := fx.service.DeleteBranch(ctx, owner, unbornRepo.ID, "main", apiMeta()); model.Code(err) != "default_branch_protected" {
		t.Fatalf("delete default code = %q, want default_branch_protected", model.Code(err))
	}
	if _, err := fx.service.DeleteBranch(ctx, owner, unbornRepo.ID, "feature", apiMeta()); model.Code(err) != "branch_not_found" {
		t.Fatalf("delete missing branch code = %q, want branch_not_found", model.Code(err))
	}
	for _, badName := range []string{"", "-bad", "a..b", "feature/", ".hidden", "foo.lock", "HEAD", "bad name"} {
		if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: badName}, apiMeta()); model.Code(err) != "invalid_branch_name" {
			t.Fatalf("CreateBranch(%q) code = %q, want invalid_branch_name", badName, model.Code(err))
		}
	}

	// Branch creation from default head, branch name, and commit SHA.
	feature, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateBranch feature: %v", err)
	}
	mainHead, err := fx.service.GetBranch(ctx, owner, repo.ID, "main")
	if err != nil {
		t.Fatalf("GetBranch main: %v", err)
	}
	if feature.Name != "feature" || feature.HeadCommitSHA != mainHead.HeadCommitSHA || feature.HeadCommitSHA == "" || feature.Default {
		t.Fatalf("unexpected feature branch: %+v main=%+v", feature, mainHead)
	}
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature"}, apiMeta()); model.Code(err) != "branch_exists" {
		t.Fatalf("duplicate branch code = %q, want branch_exists", model.Code(err))
	}
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature-two/sub", StartPoint: "feature"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch feature/sub: %v", err)
	}
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "from-sha", StartPoint: mainHead.HeadCommitSHA}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch from-sha: %v", err)
	}
	for _, badStart := range []string{"missing-branch", "not-a-commit", "deadbeef"} {
		if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "bad-" + badStart, StartPoint: badStart}, apiMeta()); model.Code(err) != "invalid_branch_start" {
			t.Fatalf("bad start %q code = %q, want invalid_branch_start", badStart, model.Code(err))
		}
	}

	list, err = fx.service.ListBranches(ctx, owner, repo.ID)
	if err != nil {
		t.Fatalf("ListBranches: %v", err)
	}
	names := make([]string, 0, len(list.Branches))
	for _, branch := range list.Branches {
		names = append(names, branch.Name)
		if branch.Name == "main" && !branch.Default {
			t.Fatalf("main branch must be default: %+v", branch)
		}
		if branch.Name != "main" && branch.Default {
			t.Fatalf("non-default branch marked default: %+v", branch)
		}
	}
	if strings.Join(names, ",") != "feature,feature-two/sub,from-sha,main" {
		t.Fatalf("branch order = %v", names)
	}

	// Permissions: read requires repo:read, create/delete require repo:write.
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	dave := rbacUser(t, fx, "dave")
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, "work", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	if _, err := fx.service.ListBranches(ctx, bob, repo.ID); err != nil {
		t.Fatalf("bob ListBranches: %v", err)
	}
	if _, err := fx.service.CreateBranch(ctx, bob, repo.ID, service.CreateBranchInput{Name: "bob-branch"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob CreateBranch code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.CreateBranch(ctx, alice, repo.ID, service.CreateBranchInput{Name: "alice-branch"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice CreateBranch code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ListBranches(ctx, dave, repo.ID); model.Code(err) != "forbidden" {
		t.Fatalf("dave ListBranches code = %q, want forbidden", model.Code(err))
	}

	// Branch delete with CAS and audit.
	deleted, err := fx.service.DeleteBranch(ctx, owner, repo.ID, "feature-two/sub", apiMeta())
	if err != nil {
		t.Fatalf("DeleteBranch feature/sub: %v", err)
	}
	if deleted.Name != "feature-two/sub" || !deleted.Deleted || deleted.PreviousHeadCommitSHA != mainHead.HeadCommitSHA {
		t.Fatalf("unexpected delete result: %+v", deleted)
	}
	if _, err := fx.service.GetBranch(ctx, owner, repo.ID, "feature-two/sub"); model.Code(err) != "branch_not_found" {
		t.Fatalf("deleted branch get code = %q, want branch_not_found", model.Code(err))
	}
	if _, err := fx.service.DeleteBranch(ctx, owner, repo.ID, "feature-two/sub", apiMeta()); model.Code(err) != "branch_not_found" {
		t.Fatalf("second delete code = %q, want branch_not_found", model.Code(err))
	}

	// Prepared-intent safety blocks deleting a branch with an intent in flight.
	busy, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "busy"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateBranch busy: %v", err)
	}
	now := time.Now().UTC()
	if _, err := fx.store.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: owner.ID, LockGroupID: "busy-lock", Branch: "busy",
		Paths: []string{"busy.txt"}, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	}); err != nil {
		t.Fatalf("AcquireFileLocks busy: %v", err)
	}
	busyDigest := digestBytes([]byte("busy\n"))
	busyChanges := []model.CheckinChange{{Path: "busy.txt", Action: "add", SHA256: busyDigest}}
	busyChangesJSON, _ := json.Marshal(busyChanges)
	if err := fx.store.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: "busy-intent", RepoID: repo.ID, Branch: "busy",
		RequestHash: "hash-busy", BaseCommitSHA: busy.HeadCommitSHA,
		ChangesJSON: string(busyChangesJSON), Changes: busyChanges,
		ActorID: owner.ID, Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("CreateCheckinIntent busy: %v", err)
	}
	if _, err := fx.service.DeleteBranch(ctx, owner, repo.ID, "busy", apiMeta()); model.Code(err) != "branch_in_use" {
		t.Fatalf("delete busy branch code = %q, want branch_in_use", model.Code(err))
	}
	if err := fx.store.FailCheckinIntent(ctx, "busy-intent", now); err != nil {
		t.Fatalf("FailCheckinIntent: %v", err)
	}
	mustRelease(t, fx, owner, repo.ID, "busy-lock")
	if _, err := fx.service.DeleteBranch(ctx, owner, repo.ID, "busy", apiMeta()); err != nil {
		t.Fatalf("delete busy branch after intent failed: %v", err)
	}

	// Branch create/delete audit events include the branch metadata.
	var createdMetadata, deletedMetadata string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'repo.branch_created' ORDER BY id ASC LIMIT 1`).Scan(&createdMetadata); err != nil {
		t.Fatalf("load branch_created audit: %v", err)
	}
	if !strings.Contains(createdMetadata, `"branch":"feature"`) || !strings.Contains(createdMetadata, `"startCommitSha":"`+mainHead.HeadCommitSHA+`"`) {
		t.Fatalf("unexpected branch_created metadata: %s", createdMetadata)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'repo.branch_deleted' ORDER BY id ASC LIMIT 1`).Scan(&deletedMetadata); err != nil {
		t.Fatalf("load branch_deleted audit: %v", err)
	}
	if !strings.Contains(deletedMetadata, `"branch":"feature-two/sub"`) || !strings.Contains(deletedMetadata, `"previousHeadCommitSha":"`+mainHead.HeadCommitSHA+`"`) {
		t.Fatalf("unexpected branch_deleted metadata: %s", deletedMetadata)
	}
}

func TestBranchWorkspaceCheckoutCheckinLocksAndStaleBase(t *testing.T) {
	fx, owner, _, repo, mainCommit := branchProjectFixture(t)
	ctx := context.Background()
	alice := rbacUser(t, fx, "alice")
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})

	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch feature: %v", err)
	}
	featureCheckout := func(actor model.User, paths ...string) service.CheckoutResult {
		t.Helper()
		result, err := fx.service.Checkout(ctx, actor, repo.ID, service.CheckoutInput{Branch: "feature", Paths: paths}, apiMeta())
		if err != nil {
			t.Fatalf("checkout feature: %v", err)
		}
		return result
	}

	// Checkout/check-in on feature branch does not move main.
	checkout := featureCheckout(owner, "docs/feature.txt")
	if checkout.Branch != "feature" || checkout.BaseCommitSHA != mainCommit {
		t.Fatalf("unexpected feature checkout: %+v", checkout)
	}
	featureDigest := uploadObject(t, fx, []byte("feature-content\n"))
	featureResult, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		Branch: "feature", BaseCommitSHA: mainCommit, IdempotencyKey: "feature-1",
		Changes: []model.CheckinChange{{Path: "docs/feature.txt", Action: "add", SHA256: featureDigest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("feature checkin: %v", err)
	}
	mustRelease(t, fx, owner, repo.ID, checkout.LockGroupID)
	if featureResult.Branch != "feature" || featureResult.CommitSHA == "" || featureResult.CommitSHA == mainCommit {
		t.Fatalf("unexpected feature result: %+v", featureResult)
	}
	mainBranch, err := fx.service.GetBranch(ctx, owner, repo.ID, "main")
	if err != nil || mainBranch.HeadCommitSHA != mainCommit {
		t.Fatalf("main moved after feature commit: %+v err=%v", mainBranch, err)
	}
	featureBranch, err := fx.service.GetBranch(ctx, owner, repo.ID, "feature")
	if err != nil || featureBranch.HeadCommitSHA != featureResult.CommitSHA {
		t.Fatalf("feature head = %+v err=%v, want %q", featureBranch, err, featureResult.CommitSHA)
	}

	// Default checkout still targets main and sees the main tree only.
	defaultCheckout, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Paths: []string{"docs/another.txt"}}, apiMeta())
	if err != nil {
		t.Fatalf("default checkout: %v", err)
	}
	if defaultCheckout.Branch != "main" || defaultCheckout.BaseCommitSHA != mainCommit {
		t.Fatalf("unexpected default checkout: %+v", defaultCheckout)
	}
	for _, file := range defaultCheckout.Files {
		if file.Path == "docs/feature.txt" {
			t.Fatalf("main checkout leaked feature file: %+v", defaultCheckout.Files)
		}
	}
	mustRelease(t, fx, owner, repo.ID, defaultCheckout.LockGroupID)

	// Branch-aware checkout returns feature base and tree with the feature file.
	featureCheckoutNow, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Branch: "feature", Paths: []string{"docs/f2.txt"}}, apiMeta())
	if err != nil {
		t.Fatalf("feature checkout 2: %v", err)
	}
	if featureCheckoutNow.BaseCommitSHA != featureResult.CommitSHA {
		t.Fatalf("feature checkout base = %q, want %q", featureCheckoutNow.BaseCommitSHA, featureResult.CommitSHA)
	}
	foundFeatureFile := false
	for _, file := range featureCheckoutNow.Files {
		if file.Path == "docs/feature.txt" {
			foundFeatureFile = true
		}
	}
	if !foundFeatureFile {
		t.Fatalf("feature tree missing docs/feature.txt: %+v", featureCheckoutNow.Files)
	}
	mustRelease(t, fx, owner, repo.ID, featureCheckoutNow.LockGroupID)

	// Idempotent replay on the branch returns the same commit identity.
	replay, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		Branch: "feature", BaseCommitSHA: mainCommit, IdempotencyKey: "feature-1",
		Changes: []model.CheckinChange{{Path: "docs/feature.txt", Action: "add", SHA256: featureDigest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("feature replay: %v", err)
	}
	if replay.CommitSHA != featureResult.CommitSHA || replay.RequestHash != featureResult.RequestHash || replay.Branch != "feature" {
		t.Fatalf("replay mismatch: %+v vs %+v", replay, featureResult)
	}
	// Same idempotency key/request shape on another branch conflicts, and the
	// branch is part of the request hash.
	if _, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		Branch: "main", BaseCommitSHA: mainCommit, IdempotencyKey: "feature-1",
		Changes: []model.CheckinChange{{Path: "docs/feature.txt", Action: "add", SHA256: featureDigest}},
	}, apiMeta()); model.Code(err) != "request_hash_mismatch" {
		t.Fatalf("cross-branch idempotency code = %q, want request_hash_mismatch", model.Code(err))
	}
	if _, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		Branch: "main", BaseCommitSHA: mainCommit, IdempotencyKey: "main-wrong-hash",
		RequestHash: featureResult.RequestHash,
		Changes:     []model.CheckinChange{{Path: "docs/feature.txt", Action: "add", SHA256: featureDigest}},
	}, apiMeta()); model.Code(err) != "request_hash_mismatch" {
		t.Fatalf("branch request hash code = %q, want request_hash_mismatch", model.Code(err))
	}

	// Missing/invalid branch selection errors are deterministic.
	if _, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Branch: "missing", Paths: []string{"x.txt"}}, apiMeta()); model.Code(err) != "branch_not_found" {
		t.Fatalf("checkout missing branch code = %q, want branch_not_found", model.Code(err))
	}
	if _, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Branch: "bad name", Paths: []string{"x.txt"}}, apiMeta()); model.Code(err) != "invalid_branch_name" {
		t.Fatalf("checkout invalid branch code = %q, want invalid_branch_name", model.Code(err))
	}

	// Locks remain repository-global across branches.
	mainLockCheckout := mustCheckout(t, fx, owner, repo.ID, "docs/shared.txt")
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Branch: "feature", Paths: []string{"docs/shared.txt"}}, apiMeta()); model.Code(err) != "lock_conflict" {
		t.Fatalf("cross-branch lock conflict code = %q, want lock_conflict", model.Code(err))
	}
	mustRelease(t, fx, owner, repo.ID, mainLockCheckout.LockGroupID)
	aliceLock := featureCheckout(alice, "docs/shared.txt")
	mustRelease(t, fx, alice, repo.ID, aliceLock.LockGroupID)

	// Disjoint stale-base check-ins on a branch rebase onto the advanced head.
	ownerDisjoint := featureCheckout(owner, "docs/owner-disjoint.txt")
	aliceDisjoint := featureCheckout(alice, "docs/alice-disjoint.txt")
	aliceDigest := uploadObject(t, fx, []byte("alice-disjoint\n"))
	aliceResult, err := fx.service.Checkin(ctx, alice, repo.ID, service.CheckinInput{
		Branch: "feature", BaseCommitSHA: featureResult.CommitSHA, IdempotencyKey: "feature-alice-disjoint",
		Changes: []model.CheckinChange{{Path: "docs/alice-disjoint.txt", Action: "add", SHA256: aliceDigest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("alice disjoint checkin: %v", err)
	}
	ownerDigest := uploadObject(t, fx, []byte("owner-disjoint\n"))
	ownerResult, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		Branch: "feature", BaseCommitSHA: featureResult.CommitSHA, IdempotencyKey: "feature-owner-disjoint",
		Changes: []model.CheckinChange{{Path: "docs/owner-disjoint.txt", Action: "add", SHA256: ownerDigest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("owner disjoint checkin: %v", err)
	}
	if ownerResult.CommitSHA == aliceResult.CommitSHA {
		t.Fatalf("disjoint checkin did not create new commit")
	}
	mustRelease(t, fx, owner, repo.ID, ownerDisjoint.LockGroupID)
	mustRelease(t, fx, alice, repo.ID, aliceDisjoint.LockGroupID)
	featureAfterDisjoint, _ := fx.service.GetBranch(ctx, owner, repo.ID, "feature")
	if featureAfterDisjoint.HeadCommitSHA != ownerResult.CommitSHA {
		t.Fatalf("feature head = %q, want %q", featureAfterDisjoint.HeadCommitSHA, ownerResult.CommitSHA)
	}
	mainAfter, _ := fx.service.GetBranch(ctx, owner, repo.ID, "main")
	if mainAfter.HeadCommitSHA != mainCommit {
		t.Fatalf("main head moved: %q", mainAfter.HeadCommitSHA)
	}

	// Overlapping stale base on the branch returns stale_base with conflict paths.
	overlapCheckout := featureCheckout(owner, "docs/feature.txt")
	overlapDigest := uploadObject(t, fx, []byte("overlap\n"))
	_, err = fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		Branch: "feature", BaseCommitSHA: mainCommit, IdempotencyKey: "feature-stale-overlap",
		Changes: []model.CheckinChange{{Path: "docs/feature.txt", Action: "modify", SHA256: overlapDigest}},
	}, apiMeta())
	if model.Code(err) != "stale_base" {
		t.Fatalf("overlap stale code = %q, want stale_base (err=%v)", model.Code(err), err)
	}
	var staleDetail *model.Error
	if !errorsAs(err, &staleDetail) || staleDetail.Details["current_head"] != featureAfterDisjoint.HeadCommitSHA {
		t.Fatalf("unexpected stale details: %+v", staleDetail)
	}
	conflicts, _ := staleDetail.Details["conflicting_paths"].([]string)
	if len(conflicts) != 1 || conflicts[0] != "docs/feature.txt" {
		t.Fatalf("unexpected conflicting paths: %+v", staleDetail.Details)
	}
	mustRelease(t, fx, owner, repo.ID, overlapCheckout.LockGroupID)
}

func errorsAs(err error, target **model.Error) bool {
	domainErr, ok := err.(*model.Error)
	if ok {
		*target = domainErr
	}
	return ok
}

func TestBranchRecoveryAndBranchAwareJobs(t *testing.T) {
	fx, owner, _, repo, mainCommit := branchProjectFixture(t)
	ctx := context.Background()
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch feature: %v", err)
	}
	featureCheckout := mustCheckoutBranch(t, fx, owner, repo.ID, "feature", "docs/feature.txt")
	featureDigest := uploadObject(t, fx, []byte("feature\n"))
	featureResult, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		Branch: "feature", BaseCommitSHA: mainCommit, IdempotencyKey: "feature-seed",
		Changes: []model.CheckinChange{{Path: "docs/feature.txt", Action: "add", SHA256: featureDigest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("feature seed checkin: %v", err)
	}
	mustRelease(t, fx, owner, repo.ID, featureCheckout.LockGroupID)

	// Recovery finalizes a prepared intent against the branch recorded in the intent.
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "recover", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch recover: %v", err)
	}
	recoverContent := []byte("recover-content\n")
	recoverDigest := uploadObject(t, fx, recoverContent)
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)
	recoverHead, exists, err := gitstore.Head(ctx, repoDir, "recover")
	if err != nil || !exists || recoverHead != mainCommit {
		t.Fatalf("recover head = %q exists=%v err=%v", recoverHead, exists, err)
	}
	recoverCommit, _, err := gitstore.BuildCommit(ctx, gitstore.BuildCommitParams{
		RepoDir: repoDir, Parent: mainCommit, IdempotencyKey: "recover-branch-intent",
		AuthorDate: time.Now().UTC(),
		Changes: []gitstore.CommitChange{{
			Path: "recovery/note.txt", Action: "add", Content: recoverContent, SHA256: recoverDigest,
		}},
	})
	if err != nil {
		t.Fatalf("BuildCommit recover: %v", err)
	}
	if err := gitstore.UpdateRefCAS(ctx, repoDir, "recover", recoverCommit, mainCommit); err != nil {
		t.Fatalf("UpdateRefCAS recover: %v", err)
	}
	now := time.Now().UTC()
	if _, err := fx.store.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: owner.ID, LockGroupID: "recover-lock", Branch: "recover",
		Paths: []string{"recovery/note.txt"}, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	}); err != nil {
		t.Fatalf("AcquireFileLocks recover: %v", err)
	}
	recoverChanges := []model.CheckinChange{{Path: "recovery/note.txt", Action: "add", SHA256: recoverDigest}}
	recoverChangesJSON, _ := json.Marshal(recoverChanges)
	if err := fx.store.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: "recover-branch-intent", RepoID: repo.ID, Branch: "recover",
		RequestHash: "hash-recover-branch", BaseCommitSHA: mainCommit,
		ChangesJSON: string(recoverChangesJSON), Changes: recoverChanges,
		ActorID: owner.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now.Add(-time.Hour),
	}); err != nil {
		t.Fatalf("CreateCheckinIntent recover: %v", err)
	}
	recovery, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC(), IntentStaleAfter: 0, OrphanGrace: time.Hour,
	})
	if err != nil {
		t.Fatalf("RunRecovery: %v", err)
	}
	if recovery.IntentsCommitted != 1 {
		t.Fatalf("recovery result = %+v, want 1 committed", recovery)
	}
	recoveredIntent, err := fx.store.GetCheckinIntent(ctx, "recover-branch-intent")
	if err != nil {
		t.Fatalf("GetCheckinIntent: %v", err)
	}
	if recoveredIntent.Status != "committed" || recoveredIntent.CommitSHA != recoverCommit || recoveredIntent.Branch != "recover" {
		t.Fatalf("unexpected recovered intent: %+v", recoveredIntent)
	}
	recoverHeadAfter, _ := fx.service.GetBranch(ctx, owner, repo.ID, "recover")
	if recoverHeadAfter.HeadCommitSHA != recoverCommit {
		t.Fatalf("recover head = %q, want %q", recoverHeadAfter.HeadCommitSHA, recoverCommit)
	}
	mainAfter, _ := fx.service.GetBranch(ctx, owner, repo.ID, "main")
	featureAfter, _ := fx.service.GetBranch(ctx, owner, repo.ID, "feature")
	if mainAfter.HeadCommitSHA != mainCommit || featureAfter.HeadCommitSHA != featureResult.CommitSHA {
		t.Fatalf("recovery moved wrong branch: main=%q feature=%q", mainAfter.HeadCommitSHA, featureAfter.HeadCommitSHA)
	}
	var recoverAudit string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'repo.checkin' AND metadata_json LIKE '%"branch":"recover"%' ORDER BY id DESC LIMIT 1`,
	).Scan(&recoverAudit); err != nil {
		t.Fatalf("load recover checkin audit: %v", err)
	}
	if !strings.Contains(recoverAudit, `"commitSha":"`+recoverCommit+`"`) || !strings.Contains(recoverAudit, `"branch":"recover"`) {
		t.Fatalf("unexpected recover audit: %s", recoverAudit)
	}

	// Branch-aware job triggering resolves the requested branch head and audits branch.
	bob := rbacUser(t, fx, "bob")
	assignTeamMembers(t, fx, owner, "work", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	featureJob, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{Branch: "feature"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateJob feature: %v", err)
	}
	if featureJob.CommitSHA != featureResult.CommitSHA {
		t.Fatalf("feature job commit = %q, want %q", featureJob.CommitSHA, featureResult.CommitSHA)
	}
	mainJob, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{Branch: "main"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateJob main: %v", err)
	}
	if mainJob.CommitSHA != mainCommit {
		t.Fatalf("main job commit = %q, want %q", mainJob.CommitSHA, mainCommit)
	}
	explicitJob, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{CommitSHA: featureResult.CommitSHA}, apiMeta())
	if err != nil || explicitJob.CommitSHA != featureResult.CommitSHA {
		t.Fatalf("explicit commit job = %+v err=%v", explicitJob, err)
	}
	if _, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{Branch: "missing"}, apiMeta()); model.Code(err) != "branch_not_found" {
		t.Fatalf("missing branch job code = %q, want branch_not_found", model.Code(err))
	}
	if _, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{Branch: "bad name"}, apiMeta()); model.Code(err) != "invalid_branch_name" {
		t.Fatalf("invalid branch job code = %q, want invalid_branch_name", model.Code(err))
	}
	if _, err := fx.service.CreateJob(ctx, bob, repo.ID, service.CreateJobInput{Branch: "feature"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob CreateJob code = %q, want forbidden", model.Code(err))
	}
	var queuedAudit string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'job.queued' AND metadata_json LIKE '%"jobId":`+intString(featureJob.ID)+`,%'`,
	).Scan(&queuedAudit); err != nil {
		t.Fatalf("load feature job audit: %v", err)
	}
	if !strings.Contains(queuedAudit, `"branch":"feature"`) || !strings.Contains(queuedAudit, `"commitSha":"`+featureResult.CommitSHA+`"`) {
		t.Fatalf("unexpected job audit metadata: %s", queuedAudit)
	}
}

func mustCheckoutBranch(t *testing.T, fx fixture, actor model.User, repoID int64, branch string, paths ...string) service.CheckoutResult {
	t.Helper()
	result, err := fx.service.Checkout(context.Background(), actor, repoID, service.CheckoutInput{Branch: branch, Paths: paths}, apiMeta())
	if err != nil {
		t.Fatalf("Checkout(branch=%s, paths=%v): %v", branch, paths, err)
	}
	return result
}

func intString(value int64) string {
	encoded, _ := json.Marshal(value)
	return string(encoded)
}
