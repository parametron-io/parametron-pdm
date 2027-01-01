package service_test

import (
	"context"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
)

func repoBoolPtr(value bool) *bool    { return &value }
func repoInt64Ptr(value int64) *int64 { return &value }

func repositoryFileSettings(visibility, mainBranch string, maxFileMB *int64, deleteMerged bool) serverconfig.Settings {
	settings := serverconfig.BuiltinSettings()
	settings.Defaults.Project.Approvals = 0
	settings.Defaults.Repository = serverconfig.RepositoryDefaults{
		Visibility:         visibility,
		MainBranch:         mainBranch,
		MaxFileMB:          serverconfig.Limit{Set: true, Value: maxFileMB},
		DeleteMergedBranch: repoBoolPtr(deleteMerged),
	}
	return settings
}

func TestRepositoryDefaultsCopiedAndVisibilityFollowingPatch(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	configureServerLimits(t, fx, repositoryFileSettings("project", "trunk", repoInt64Ptr(1), false))

	owner := rbacUser(t, fx, "owner")
	project := ownedProject(t, fx, owner, "work", "internal")
	allowDirectDefaultBranchCheckinsForProject(t, fx.db, project.ID)

	repo, err := fx.service.CreateRepository(ctx, owner, project.Slug, service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	if repo.DefaultBranch != "trunk" || repo.Visibility != model.VisibilityInternal || !repo.VisibilityFollowsProject ||
		repo.MaxFileBytes == nil || *repo.MaxFileBytes != serverconfig.BytesPerMB || repo.DeleteMergedBranch {
		t.Fatalf("created repository = %+v", repo)
	}

	configRepo, err := fx.store.GetRepositoryBySlug(ctx, project.Slug, model.ConfigRepoSlug)
	if err != nil {
		t.Fatalf("load config repo: %v", err)
	}
	if configRepo.DefaultBranch != "main" || configRepo.Visibility != model.VisibilityInternal ||
		configRepo.MaxFileBytes != nil || !configRepo.DeleteMergedBranch || configRepo.VisibilityFollowsProject {
		t.Fatalf("config repository must not copy repository defaults: %+v", configRepo)
	}

	privateRepo, err := fx.service.CreateRepository(ctx, owner, project.Slug, service.CreateRepositoryInput{Slug: "secret", Visibility: "private"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository private: %v", err)
	}
	if privateRepo.Visibility != model.VisibilityPrivate || privateRepo.VisibilityFollowsProject {
		t.Fatalf("explicit private repository = %+v", privateRepo)
	}

	// Project visibility changes move following repositories, not private ones.
	var repoUpdatedBefore int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.updated' AND scope_id = ?`, repo.ID).Scan(&repoUpdatedBefore); err != nil {
		t.Fatalf("count repo.updated audit: %v", err)
	}
	updatedProject, err := fx.service.UpdateProject(ctx, owner, project.Slug, service.UpdateProjectInput{Visibility: strPtr("public")}, apiMeta())
	if err != nil || updatedProject.Visibility != model.VisibilityPublic {
		t.Fatalf("UpdateProject public = %+v err=%v", updatedProject, err)
	}
	following, err := fx.service.GetRepository(ctx, owner, project.Slug, repo.Slug)
	if err != nil || following.Visibility != model.VisibilityPublic || !following.VisibilityFollowsProject {
		t.Fatalf("following repository after project public = %+v err=%v", following, err)
	}
	privateAfter, err := fx.service.GetRepository(ctx, owner, project.Slug, privateRepo.Slug)
	if err != nil || privateAfter.Visibility != model.VisibilityPrivate || privateAfter.VisibilityFollowsProject {
		t.Fatalf("private repository after project public = %+v err=%v", privateAfter, err)
	}
	var repoUpdatedAfter int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.updated' AND scope_id = ?`, repo.ID).Scan(&repoUpdatedAfter); err != nil || repoUpdatedAfter != repoUpdatedBefore+1 {
		t.Fatalf("following visibility change repo.updated audits=%d want %d err=%v", repoUpdatedAfter, repoUpdatedBefore+1, err)
	}

	// visibility + visibility_follows_project:true is invalid_request.
	if _, err := fx.service.UpdateRepository(ctx, fx.user, project.Slug, repo.Slug, service.UpdateRepositoryInput{
		Visibility: strPtr("internal"), VisibilityFollowsProject: repoBoolPtr(true),
	}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("visibility + follows true code=%q err=%v", model.Code(err), err)
	}
	// visibility alone stops following.
	stopped, err := fx.service.UpdateRepository(ctx, fx.user, project.Slug, repo.Slug, service.UpdateRepositoryInput{
		Visibility: strPtr("internal"),
	}, apiMeta())
	if err != nil || stopped.Visibility != model.VisibilityInternal || stopped.VisibilityFollowsProject {
		t.Fatalf("visibility alone = %+v err=%v", stopped, err)
	}
	updatedProject, err = fx.service.UpdateProject(ctx, owner, project.Slug, service.UpdateProjectInput{Visibility: strPtr("internal")}, apiMeta())
	if err != nil || updatedProject.Visibility != model.VisibilityInternal {
		t.Fatalf("UpdateProject internal = %+v err=%v", updatedProject, err)
	}
	stoppedAfter, err := fx.service.GetRepository(ctx, owner, project.Slug, repo.Slug)
	if err != nil || stoppedAfter.Visibility != model.VisibilityInternal || stoppedAfter.VisibilityFollowsProject {
		t.Fatalf("stopped repository followed internal project = %+v err=%v", stoppedAfter, err)
	}

	// Re-enabling follow updates visibility to the current project visibility.
	followingAgain, err := fx.service.UpdateRepository(ctx, fx.user, project.Slug, repo.Slug, service.UpdateRepositoryInput{
		VisibilityFollowsProject: repoBoolPtr(true),
	}, apiMeta())
	if err != nil || !followingAgain.VisibilityFollowsProject || followingAgain.Visibility != model.VisibilityInternal {
		t.Fatalf("re-enable follow = %+v err=%v", followingAgain, err)
	}
	// A following repository does not block narrowing the project; private stays private.
	if _, err := fx.service.UpdateProject(ctx, owner, project.Slug, service.UpdateProjectInput{Visibility: strPtr("private")}, apiMeta()); err != nil {
		t.Fatalf("narrow project with following repository: %v", err)
	}
	narrowedFollowing, err := fx.service.GetRepository(ctx, owner, project.Slug, repo.Slug)
	if err != nil || narrowedFollowing.Visibility != model.VisibilityPrivate || !narrowedFollowing.VisibilityFollowsProject {
		t.Fatalf("following repository after project private = %+v err=%v", narrowedFollowing, err)
	}
	privateStill, err := fx.service.GetRepository(ctx, owner, project.Slug, privateRepo.Slug)
	if err != nil || privateStill.Visibility != model.VisibilityPrivate || privateStill.VisibilityFollowsProject {
		t.Fatalf("private repository after project private = %+v err=%v", privateStill, err)
	}

	// Admin-only settings: owner (manager) is forbidden, admin can change them.
	if _, err := fx.service.UpdateRepository(ctx, owner, project.Slug, repo.Slug, service.UpdateRepositoryInput{
		MaxFileBytes: service.OptionalInt64{Set: true, Value: repoInt64Ptr(123)},
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("non-admin max_file_bytes code=%q err=%v", model.Code(err), err)
	}
	if _, err := fx.service.UpdateRepository(ctx, fx.user, project.Slug, repo.Slug, service.UpdateRepositoryInput{
		MaxFileBytes: service.OptionalInt64{Set: true, Value: repoInt64Ptr(12345)},
	}, apiMeta()); err != nil {
		t.Fatalf("set max_file_bytes: %v", err)
	}
	if _, err := fx.service.UpdateRepository(ctx, fx.user, project.Slug, repo.Slug, service.UpdateRepositoryInput{
		MaxFileBytes: service.OptionalInt64{Set: true, Value: nil},
	}, apiMeta()); err != nil {
		t.Fatalf("clear max_file_bytes: %v", err)
	}
	if _, err := fx.service.UpdateRepository(ctx, fx.user, project.Slug, repo.Slug, service.UpdateRepositoryInput{
		MaxFileBytes: service.OptionalInt64{Set: true, Value: repoInt64Ptr(0)},
	}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("zero max_file_bytes code=%q err=%v", model.Code(err), err)
	}
	if _, err := fx.service.UpdateRepository(ctx, fx.user, project.Slug, repo.Slug, service.UpdateRepositoryInput{
		DeleteMergedBranch: repoBoolPtr(true),
	}, apiMeta()); err != nil {
		t.Fatalf("set delete_merged_branch: %v", err)
	}
	cleared, err := fx.service.GetRepository(ctx, fx.user, project.Slug, repo.Slug)
	if err != nil || cleared.MaxFileBytes != nil || !cleared.DeleteMergedBranch {
		t.Fatalf("patched repository = %+v err=%v", cleared, err)
	}
}

func TestRepositoryFileLimitUploadTargetCheckinAndExistingFiles(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	configureServerLimits(t, fx, repositoryFileSettings("private", "main", repoInt64Ptr(500), true))
	owner := rbacUser(t, fx, "owner")
	project := ownedProject(t, fx, owner, "work", "private")
	allowDirectDefaultBranchCheckinsForProject(t, fx.db, project.ID)
	repo, err := fx.service.CreateRepository(ctx, owner, project.Slug, service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	limit := int64(10)
	if _, err := fx.service.UpdateRepository(ctx, fx.user, project.Slug, repo.Slug, service.UpdateRepositoryInput{
		MaxFileBytes: service.OptionalInt64{Set: true, Value: &limit},
	}, apiMeta()); err != nil {
		t.Fatalf("set file limit: %v", err)
	}

	below := []byte("123456789")   // 9 bytes
	at := []byte("1234567890")     // 10 bytes
	above := []byte("12345678901") // 11 bytes

	// Upload target refuses above-limit sizes before upload starts.
	if _, err := fx.service.CreateUploadTarget(ctx, owner, repo.ID, digestBytes(below), int64(len(below))); err != nil {
		t.Fatalf("below upload target: %v", err)
	}
	if _, err := fx.service.CreateUploadTarget(ctx, owner, repo.ID, digestBytes(at), int64(len(at))); err != nil {
		t.Fatalf("at upload target: %v", err)
	}
	_, err = fx.service.CreateUploadTarget(ctx, owner, repo.ID, digestBytes(above), int64(len(above)))
	if model.Code(err) != "file_too_large" {
		t.Fatalf("above upload target code=%q err=%v", model.Code(err), err)
	}
	var domainErr *model.Error
	if !errorsAs(err, &domainErr) || domainErr.Details["path"] != "" ||
		domainErr.Details["size_bytes"] != int64(len(above)) || domainErr.Details["limit_bytes"] != limit {
		t.Fatalf("above upload target details = %+v", domainErr)
	}

	// Check-in add below/at works; above is refused before any commit.
	seedWith := func(path string, content []byte, key string) error {
		digest := uploadObject(t, fx, content)
		checkout := mustCheckout(t, fx, owner, repo.ID, path)
		_, checkinErr := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
			BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: key,
			Changes: []model.CheckinChange{{Path: path, Action: "add", SHA256: digest}},
		}, apiMeta())
		if checkinErr == nil {
			mustRelease(t, fx, owner, repo.ID, checkout.LockGroupID)
		}
		return checkinErr
	}
	if err := seedWith("docs/below.txt", below, "limit-below"); err != nil {
		t.Fatalf("checkin below: %v", err)
	}
	if err := seedWith("docs/at.txt", at, "limit-at"); err != nil {
		t.Fatalf("checkin at: %v", err)
	}
	headBefore := branchHead(t, fx, repo.ID, "main")
	err = seedWith("docs/above.txt", above, "limit-above")
	if model.Code(err) != "file_too_large" {
		t.Fatalf("checkin above code=%q err=%v", model.Code(err), err)
	}
	if !errorsAs(err, &domainErr) || domainErr.Details["path"] != "docs/above.txt" ||
		domainErr.Details["size_bytes"] != int64(len(above)) || domainErr.Details["limit_bytes"] != limit {
		t.Fatalf("checkin above details = %+v", domainErr)
	}
	if head := branchHead(t, fx, repo.ID, "main"); head != headBefore {
		t.Fatalf("refused checkin changed head: %s -> %s", headBefore, head)
	}
	var intentCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM checkin_intents WHERE idempotency_key = 'limit-above'`).Scan(&intentCount); err != nil || intentCount != 0 {
		t.Fatalf("refused checkin intents=%d err=%v", intentCount, err)
	}

	// Modify an existing file above the limit is also refused.
	modifyAbove := uploadObject(t, fx, above)
	checkout := mustCheckout(t, fx, owner, repo.ID, "docs/below.txt")
	_, err = fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: "limit-modify-above",
		Changes: []model.CheckinChange{{Path: "docs/below.txt", Action: "modify", SHA256: modifyAbove}},
	}, apiMeta())
	if model.Code(err) != "file_too_large" {
		t.Fatalf("modify above code=%q err=%v", model.Code(err), err)
	}
	mustRelease(t, fx, owner, repo.ID, checkout.LockGroupID)

	// Lower the limit: existing larger files keep working through checkout and merges.
	lower := int64(5)
	if _, err := fx.service.UpdateRepository(ctx, fx.user, project.Slug, repo.Slug, service.UpdateRepositoryInput{
		MaxFileBytes: service.OptionalInt64{Set: true, Value: &lower},
	}, apiMeta()); err != nil {
		t.Fatalf("lower file limit: %v", err)
	}
	checkoutMain := mustCheckout(t, fx, owner, repo.ID, "docs/at.txt")
	foundLarge := false
	for _, file := range checkoutMain.Files {
		if file.Path == "docs/at.txt" {
			foundLarge = true
			if file.SizeBytes != int64(len(at)) {
				t.Fatalf("existing large file size = %d, want %d", file.SizeBytes, len(at))
			}
		}
	}
	if !foundLarge {
		t.Fatalf("existing large file missing from checkout: %+v", checkoutMain.Files)
	}
	mustRelease(t, fx, owner, repo.ID, checkoutMain.LockGroupID)

	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch feature: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "limit-feature-small", "docs/small.txt", []byte("small"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Merge carrying existing large files", SourceBranch: "feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release merge carrying existing large file: %v", err)
	}
	if err := seedWith("docs/new-too-large.txt", []byte("sixsix"), "limit-lowered-new"); model.Code(err) != "file_too_large" {
		t.Fatalf("new file over lowered limit code=%q err=%v", model.Code(err), err)
	}

	// Config repository always has no file limit.
	configRepo, err := fx.store.GetRepositoryBySlug(ctx, project.Slug, model.ConfigRepoSlug)
	if err != nil {
		t.Fatalf("load config repo: %v", err)
	}
	if _, err := fx.service.CreateUploadTarget(ctx, owner, configRepo.ID, digestBytes(make([]byte, 64)), 64); err != nil {
		t.Fatalf("config repo upload target must not be limited: %v", err)
	}
}

func TestDeleteMergedBranchFalseNormalAndRecoveryKeepSourceBranch(t *testing.T) {
	fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	if _, err := fx.service.UpdateRepository(ctx, fx.user, "work", repo.Slug, service.UpdateRepositoryInput{
		DeleteMergedBranch: repoBoolPtr(false),
	}, apiMeta()); err != nil {
		t.Fatalf("disable merged branch delete: %v", err)
	}

	pr := openFeaturePR(t, fx, owner, repo.ID, "keep-normal", "keep-normal-1", "docs/keep-normal.txt", []byte("normal\n"))
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve normal PR: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release normal PR: %v", err)
	}
	if _, exists, err := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), "keep-normal"); err != nil || !exists {
		t.Fatalf("source branch after normal merge exists=%v err=%v, want retained", exists, err)
	}

	// Interrupted merge recovery must follow the same repository setting.
	prRecover := openFeaturePR(t, fx, owner, repo.ID, "keep-recover", "keep-recover-1", "docs/keep-recover.txt", []byte("recover\n"))
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, prRecover.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve recovery PR: %v", err)
	}
	installCrashAt(t, fx, "after_ref_update")
	releasePullRequestExpectingCrash(t, fx, owner, repo.ID, prRecover.Number)
	service.SetMergeCrashHookForTest(fx.service, nil)
	result := runMergeRecovery(t, fx, time.Now().UTC().Add(time.Hour), time.Hour)
	if result.MergesRecovered != 1 {
		t.Fatalf("recovery result = %+v", result)
	}
	if _, exists, err := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), "keep-recover"); err != nil || !exists {
		t.Fatalf("source branch after recovery exists=%v err=%v, want retained", exists, err)
	}
	released, err := fx.service.GetPullRequest(ctx, owner, repo.ID, prRecover.Number)
	if err != nil || released.State != "released" {
		t.Fatalf("PR after recovery = %+v err=%v", released, err)
	}
}

func TestRepositoryTrunkMainBranchFullRound(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	configureServerLimits(t, fx, repositoryFileSettings("project", "trunk", repoInt64Ptr(500), true))
	owner := rbacUser(t, fx, "owner")
	project := ownedProject(t, fx, owner, "trunkproj", "internal")
	allowDirectDefaultBranchCheckinsForProject(t, fx.db, project.ID)
	repo, err := fx.service.CreateRepository(ctx, owner, project.Slug, service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	if repo.DefaultBranch != "trunk" {
		t.Fatalf("default branch = %q, want trunk", repo.DefaultBranch)
	}

	// First check-in without branch defaults to trunk.
	digest := uploadObject(t, fx, []byte("base\n"))
	checkout := mustCheckout(t, fx, owner, repo.ID, "docs/base.txt")
	checkin, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
		BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: "trunk-first",
		Changes: []model.CheckinChange{{Path: "docs/base.txt", Action: "add", SHA256: digest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("first checkin on trunk: %v", err)
	}
	mustRelease(t, fx, owner, repo.ID, checkout.LockGroupID)
	if checkin.Branch != "trunk" {
		t.Fatalf("first checkin branch = %q, want trunk", checkin.Branch)
	}
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)
	if head, exists, err := gitstore.Head(ctx, repoDir, "trunk"); err != nil || !exists || head != checkin.CommitSHA {
		t.Fatalf("trunk head = %q exists=%v err=%v want %s", head, exists, err, checkin.CommitSHA)
	}
	if _, exists, err := gitstore.Head(ctx, repoDir, "main"); err != nil || exists {
		t.Fatalf("main branch must not exist: exists=%v err=%v", exists, err)
	}

	// Branch from default trunk, PR into trunk, merge.
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch feature: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "trunk-feature", "docs/feature.txt", []byte("feature\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Trunk PR", SourceBranch: "feature", TargetBranch: "trunk",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest trunk: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("ReleasePullRequest trunk: %v", err)
	}

	// Default checkout, fork, and job all use trunk.
	defaultCheckout, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Scope: "file", Paths: []string{"docs/feature.txt"}}, apiMeta())
	foundFeature := false
	if err == nil {
		for _, file := range defaultCheckout.Files {
			if file.Path == "docs/feature.txt" {
				foundFeature = true
			}
		}
	}
	if err != nil || defaultCheckout.Branch != "trunk" || !foundFeature {
		t.Fatalf("default checkout = %+v err=%v", defaultCheckout, err)
	}
	mustRelease(t, fx, owner, repo.ID, defaultCheckout.LockGroupID)

	forked, err := fx.service.ForkRepository(ctx, owner, repo.ID, service.ForkRepositoryInput{
		Project: project.Slug, Slug: "part-x-fork",
	}, apiMeta())
	if err != nil || forked.DefaultBranch != "trunk" {
		t.Fatalf("fork = %+v err=%v", forked, err)
	}
	if head, exists, err := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, forked.ID), "trunk"); err != nil || !exists || head == "" {
		t.Fatalf("fork trunk head = %q exists=%v err=%v", head, exists, err)
	}

	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "job-branch-check"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch job-branch-check: %v", err)
	}
	trunkHeadBeforeJob := branchHead(t, fx, repo.ID, "trunk")
	job, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{
		TriggerEvent: "manual", RequiredAdapters: []string{"freecad"},
	}, apiMeta())
	if err != nil || job.CommitSHA != trunkHeadBeforeJob {
		t.Fatalf("default job = %+v err=%v, want trunk head %s", job, err, trunkHeadBeforeJob)
	}
}
