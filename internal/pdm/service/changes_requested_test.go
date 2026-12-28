package service_test

import (
	"context"
	"strings"
	"testing"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func assertChangesRequestedBlocked(t *testing.T, err error, sourceHead string, reviewerID int64, reviewerUsername, commitSHA string) {
	t.Helper()
	if model.Code(err) != "changes_requested_blocked" {
		t.Fatalf("release code = %q, want changes_requested_blocked (err=%v)", model.Code(err), err)
	}
	var domainErr *model.Error
	if !errorsAs(err, &domainErr) {
		t.Fatalf("expected domain error, got %T %v", err, err)
	}
	if domainErr.Details["sourceHead"] != sourceHead {
		t.Fatalf("blocker sourceHead = %#v, want %q", domainErr.Details["sourceHead"], sourceHead)
	}
	blockers, ok := domainErr.Details["blockers"].([]map[string]any)
	if !ok || len(blockers) != 1 {
		t.Fatalf("blockers = %#v", domainErr.Details["blockers"])
	}
	blocker := blockers[0]
	if blocker["reviewerId"] != reviewerID || blocker["reviewerUsername"] != reviewerUsername || blocker["commitSha"] != commitSHA {
		t.Fatalf("unexpected blocker = %#v", blocker)
	}
}

func TestChangesRequestedBlocksNormalReleaseEvenWhenNeededZeroOrApprovalsMet(t *testing.T) {
	t.Run("needed zero", func(t *testing.T) {
		fx, owner, _, _, carol, _, project, repo, _ := prFixture(t)
		setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
			return strings.Replace(wf, "  needed: 1\n", "  needed: 0\n", 1)
		}, "cr-needed-zero")
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "cr-zero", "cr-zero-1", "docs/cr-zero.txt", []byte("zero\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested", Body: "needs work"}, apiMeta()); err != nil {
			t.Fatalf("carol changes_requested: %v", err)
		}
		mainBefore := branchHead(t, fx, repo.ID, "main")
		_, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		assertChangesRequestedBlocked(t, err, pr.HeadSHA, carol.ID, "carol", pr.HeadSHA)
		stillOpen, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
		if err != nil || stillOpen.State != "open" {
			t.Fatalf("blocked PR state = %+v err=%v", stillOpen, err)
		}
		if mainAfter := branchHead(t, fx, repo.ID, "main"); mainAfter != mainBefore {
			t.Fatalf("target branch changed on blocked release: before=%s after=%s", mainBefore, mainAfter)
		}
	})

	t.Run("required approvals met by unrelated reviewer", func(t *testing.T) {
		fx, owner, _, bob, carol, _, project, repo, _ := prFixture(t)
		_ = project
		ctx := context.Background()
		assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID, bob.ID}})
		pr := openFeaturePR(t, fx, owner, repo.ID, "cr-met", "cr-met-1", "docs/cr-met.txt", []byte("met\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested", Body: "fix"}, apiMeta()); err != nil {
			t.Fatalf("carol changes_requested: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob approval: %v", err)
		}
		_, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		assertChangesRequestedBlocked(t, err, pr.HeadSHA, carol.ID, "carol", pr.HeadSHA)
	})
}

func TestChangesRequestedResolutionCommentAndUnrelatedApproval(t *testing.T) {
	t.Run("normal repository", func(t *testing.T) {
		fx, owner, _, bob, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID, bob.ID}})
		pr := openFeaturePR(t, fx, owner, repo.ID, "cr-resolve", "cr-resolve-1", "docs/cr-resolve.txt", []byte("resolve\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested", Body: "please change"}, apiMeta()); err != nil {
			t.Fatalf("carol changes_requested: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "changes_requested_blocked" {
			t.Fatalf("unrelated approval release code = %q, want changes_requested_blocked", model.Code(err))
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "commented", Body: "still thinking"}, apiMeta()); err != nil {
			t.Fatalf("carol comment: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "changes_requested_blocked" {
			t.Fatalf("commented release code = %q, want changes_requested_blocked", model.Code(err))
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved", Body: "addressed"}, apiMeta()); err != nil {
			t.Fatalf("carol resolve approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release after same reviewer approval: %v", err)
		}
	})

	t.Run("config repository", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		bob := rbacUser(t, fx, "bob")
		carol := rbacUser(t, fx, "carol")
		project := ownedProject(t, fx, owner, "crrescfg", "private")
		enablePolicyAdminManagersTeam(t, fx, owner, project)
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID, carol.ID}})
		ctx := context.Background()
		files, _ := policypkg.DefaultTemplateFiles()
		lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		pr, _ := createConfigPullRequest(t, fx, owner, project, "cr-res-cfg", "cr-res-config", lock12)
		if _, err := fx.service.AddPullRequestReview(ctx, carol, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("carol config changes_requested: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, bob, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob config approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "changes_requested_blocked" {
			t.Fatalf("config unrelated approval release code = %q, want changes_requested_blocked", model.Code(err))
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "commented", Body: "note"}, apiMeta()); err != nil {
			t.Fatalf("carol config comment: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "changes_requested_blocked" {
			t.Fatalf("config commented release code = %q, want changes_requested_blocked", model.Code(err))
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol config resolve approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("config release after same reviewer approval: %v", err)
		}
	})
}

func TestSelfChangesRequestedRejectedAndLegacyRowIgnored(t *testing.T) {
	t.Run("normal repository", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "cr-self-normal", "cr-self-normal-1", "docs/cr-self.txt", []byte("self\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, owner, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); model.Code(err) != "self_review_not_allowed" {
			t.Fatalf("author changes_requested code = %q, want self_review_not_allowed", model.Code(err))
		}
		reviews, err := fx.service.ListPullRequestReviews(ctx, owner, repo.ID, pr.Number)
		if err != nil || len(reviews) != 0 {
			t.Fatalf("rejected self changes_requested reviews = %+v err=%v", reviews, err)
		}
		if _, err := fx.store.AddWorkItemReview(ctx, store.AddWorkItemReviewParams{
			RepoID: repo.ID, WorkItemID: pr.ID, Number: pr.Number, ReviewerID: owner.ID,
			Status: "changes_requested", CommitSHA: pr.HeadSHA, Origin: audit.OriginAPI, IPAddress: "127.0.0.1",
		}); err != nil {
			t.Fatalf("insert legacy author changes_requested: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release with legacy author changes_requested should succeed: %v", err)
		}
	})

	t.Run("config repository", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		bob := rbacUser(t, fx, "bob")
		project := ownedProject(t, fx, owner, "crselfcfg", "private")
		enablePolicyAdminManagersTeam(t, fx, owner, project)
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
		ctx := context.Background()
		files, _ := policypkg.DefaultTemplateFiles()
		lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		pr, _ := createConfigPullRequest(t, fx, owner, project, "cr-self-cfg", "cr-self-config", lock12)
		if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); model.Code(err) != "self_review_not_allowed" {
			t.Fatalf("config author changes_requested code = %q, want self_review_not_allowed", model.Code(err))
		}
		if _, err := fx.store.AddWorkItemReview(ctx, store.AddWorkItemReviewParams{
			RepoID: project.ConfigRepoID, WorkItemID: pr.ID, Number: pr.Number, ReviewerID: owner.ID,
			Status: "changes_requested", CommitSHA: pr.HeadSHA, Origin: audit.OriginAPI, IPAddress: "127.0.0.1",
		}); err != nil {
			t.Fatalf("insert legacy config author changes_requested: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, bob, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob config approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("config release with legacy author changes_requested should succeed: %v", err)
		}
	})
}

func TestChangesRequestedRequesterDisabledOrNoApprovePermissionIgnored(t *testing.T) {
	t.Run("normal disabled requester", func(t *testing.T) {
		fx, owner, _, _, carol, _, project, repo, _ := prFixture(t)
		_ = project
		setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
			return strings.Replace(wf, "  needed: 1\n", "  needed: 0\n", 1)
		}, "cr-disabled-normal")
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "cr-disabled", "cr-disabled-1", "docs/cr-disabled.txt", []byte("disabled\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("carol changes_requested: %v", err)
		}
		if _, err := fx.service.SetUserDisabled(ctx, fx.user, carol.ID, true, apiMeta()); err != nil {
			t.Fatalf("SetUserDisabled carol: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release should ignore disabled requester: %v", err)
		}
	})

	t.Run("normal requester without repo:approve", func(t *testing.T) {
		fx, owner, _, _, carol, _, project, repo, _ := prFixture(t)
		setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
			return strings.Replace(wf, "  needed: 1\n", "  needed: 0\n", 1)
		}, "cr-perm-normal")
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "cr-perm", "cr-perm-1", "docs/cr-perm.txt", []byte("perm\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("carol changes_requested: %v", err)
		}
		files, _ := policypkg.DefaultTemplateFiles()
		roles := string(files["rbac/roles.yaml"])
		updated := strings.Replace(roles, "  manager:\n    permissions:\n      - repo:read\n      - repo:approve\n", "  manager:\n    permissions:\n      - repo:read\n", 1)
		if updated == roles {
			t.Fatal("failed to remove manager repo:approve")
		}
		updateConfigFile(t, fx, owner, project.ConfigRepoID, "rbac/roles.yaml", []byte(updated), "cr-manager-no-approve")
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release should ignore requester without repo:approve: %v", err)
		}
	})

	t.Run("config requester without repo:approve", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		carol := rbacUser(t, fx, "carol")
		project := ownedProject(t, fx, owner, "crpermcfg", "private")
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}})
		ctx := context.Background()
		files, _ := policypkg.DefaultTemplateFiles()
		lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		pr, _ := createConfigPullRequest(t, fx, owner, project, "cr-perm-cfg", "cr-perm-config", lock12)
		// Legacy row from manager carol (repo:approve but not policy admin), then remove manager repo:approve.
		if _, err := fx.store.AddWorkItemReview(ctx, store.AddWorkItemReviewParams{
			RepoID: project.ConfigRepoID, WorkItemID: pr.ID, Number: pr.Number, ReviewerID: carol.ID,
			Status: "changes_requested", CommitSHA: pr.HeadSHA, Origin: audit.OriginAPI, IPAddress: "127.0.0.1",
		}); err != nil {
			t.Fatalf("insert config changes_requested: %v", err)
		}
		roles := string(files["rbac/roles.yaml"])
		updated := strings.Replace(roles, "  manager:\n    permissions:\n      - repo:read\n      - repo:approve\n", "  manager:\n    permissions:\n      - repo:read\n", 1)
		if updated == roles {
			t.Fatal("failed to remove manager repo:approve")
		}
		updateConfigFile(t, fx, owner, project.ConfigRepoID, "rbac/roles.yaml", []byte(updated), "cr-manager-no-approve-cfg")
		if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("sole policy admin self approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("config release should ignore requester without repo:approve: %v", err)
		}
	})

	t.Run("config disabled requester", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		bob := rbacUser(t, fx, "bob")
		carol := rbacUser(t, fx, "carol")
		project := ownedProject(t, fx, owner, "crdisabledcfg", "private")
		enablePolicyAdminManagersTeam(t, fx, owner, project)
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID, carol.ID}})
		ctx := context.Background()
		files, _ := policypkg.DefaultTemplateFiles()
		lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		pr, _ := createConfigPullRequest(t, fx, owner, project, "cr-disabled-cfg", "cr-disabled-config", lock12)
		if _, err := fx.service.AddPullRequestReview(ctx, carol, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("carol config changes_requested: %v", err)
		}
		if _, err := fx.service.SetUserDisabled(ctx, fx.user, carol.ID, true, apiMeta()); err != nil {
			t.Fatalf("SetUserDisabled carol: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, bob, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob config approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("config release should ignore disabled requester: %v", err)
		}
	})
}

func TestLastCheckinActorApprovalNotCountedButResolvesOwnChangesRequested(t *testing.T) {
	t.Run("normal repository", func(t *testing.T) {
		fx, owner, _, bob, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
		assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID, bob.ID}})
		pr := openFeaturePR(t, fx, owner, repo.ID, "cr-lastactor", "cr-lastactor-owner", "docs/cr-last-owner.txt", []byte("owner\n"))
		lastHead := commitBranchFile(t, fx, bob, repo.ID, "cr-lastactor", "cr-lastactor-bob", "docs/cr-last-bob.txt", []byte("bob\n"), "add")
		if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("bob changes_requested: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob resolving approval: %v", err)
		}
		_, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if model.Code(err) != "approval_required" {
			t.Fatalf("release after last checkin actor resolved own request code = %q, want approval_required (err=%v)", model.Code(err), err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release with carol approval after bob resolution: %v", err)
		}
		_ = lastHead
	})

	t.Run("config repository", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		bob := rbacUser(t, fx, "bob")
		carol := rbacUser(t, fx, "carol")
		project := ownedProject(t, fx, owner, "crlastcfg", "private")
		enablePolicyAdminManagersTeam(t, fx, owner, project)
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID, carol.ID}})
		ctx := context.Background()
		files, _ := policypkg.DefaultTemplateFiles()
		lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		lock48 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 48", 1)
		pr, branch := createConfigPullRequest(t, fx, owner, project, "cr-last-cfg", "cr-last-config", lock12)
		_ = commitBranchFile(t, fx, bob, project.ConfigRepoID, branch, "cr-last-config-bob", "policies/lock.yaml", []byte(lock48), "modify")
		if _, err := fx.service.AddPullRequestReview(ctx, bob, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("bob config changes_requested: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, bob, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob config resolving approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("config release after last checkin actor resolved own request code = %q, want approval_required", model.Code(err))
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol config approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("config release with carol approval after bob resolution: %v", err)
		}
	})
}

func TestConfigSolePolicyAdminExceptionDoesNotBypassChangesRequested(t *testing.T) {
	fx, owner, _, carol, _, _, project, repo, mainCommit := prFixture(t)
	_ = repo
	_ = mainCommit
	ctx := context.Background()
	_ = carol
	// Use a fresh project so the owner is the sole active policy admin.
	fx = newFixture(t)
	owner = rbacUser(t, fx, "owner")
	carol = rbacUser(t, fx, "carol")
	project = ownedProject(t, fx, owner, "crsolecfg", "private")
	assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}})
	files, _ := policypkg.DefaultTemplateFiles()
	lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
	pr, _ := createConfigPullRequest(t, fx, owner, project, "cr-sole-cfg", "cr-sole-config", lock12)
	// Legacy changes_requested row from an active repo:approve reviewer who is not a policy admin.
	if _, err := fx.store.AddWorkItemReview(ctx, store.AddWorkItemReviewParams{
		RepoID: project.ConfigRepoID, WorkItemID: pr.ID, Number: pr.Number, ReviewerID: carol.ID,
		Status: "changes_requested", CommitSHA: pr.HeadSHA, Origin: audit.OriginAPI, IPAddress: "127.0.0.1",
	}); err != nil {
		t.Fatalf("insert config changes_requested: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("sole policy admin self approval: %v", err)
	}
	_, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	assertChangesRequestedBlocked(t, err, pr.HeadSHA, carol.ID, "carol", pr.HeadSHA)
}
