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

func setApprovalWorkflow(t *testing.T, fx fixture, owner model.User, project model.Project, edit func(string) string, key string) {
	t.Helper()
	files, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	workflow := string(files["workflows/repo-lifecycle.yaml"])
	updated := edit(workflow)
	if updated == workflow {
		t.Fatalf("workflow edit %s made no change", key)
	}
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(updated), key)
}

func openFeaturePR(t *testing.T, fx fixture, actor model.User, repoID int64, branch, key, path string, content []byte) model.WorkItem {
	t.Helper()
	ctx := context.Background()
	if _, err := fx.service.CreateBranch(ctx, actor, repoID, service.CreateBranchInput{Name: branch, StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch %s: %v", branch, err)
	}
	_ = commitBranchFile(t, fx, actor, repoID, branch, key, path, content, "add")
	pr, err := fx.service.CreatePullRequest(ctx, actor, repoID, service.CreatePullRequestInput{
		Title: "PR " + branch, SourceBranch: branch, TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest %s: %v", branch, err)
	}
	return pr
}

func TestApprovalRequiredCountsDistinctEligibleCurrentHeadApprovals(t *testing.T) {
	fx, owner, _, bob, carol, _, project, repo, _ := prFixture(t)
	ctx := context.Background()
	_ = project
	assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID, bob.ID}})

	// needed: 2, same reviewer twice counts once; second distinct reviewer satisfies.
	setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
		return strings.Replace(wf, "  needed: 1\n", "  needed: 2\n", 1)
	}, "approval-needed-two")
	pr := openFeaturePR(t, fx, owner, repo.ID, "needed-two", "needed-two-1", "docs/two.txt", []byte("two\n"))
	for i := 0; i < 2; i++ {
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval %d: %v", i, err)
		}
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
		t.Fatalf("release with duplicate reviewer code = %q, want approval_required", model.Code(err))
	} else {
		var approvalErr *model.Error
		if !errorsAs(err, &approvalErr) || approvalErr.Details["required"] != 2 || approvalErr.Details["valid"] != 1 {
			t.Fatalf("approval blockers = %+v", approvalErr)
		}
	}
	if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("bob approval: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release with two distinct approvals: %v", err)
	}
}

func TestApprovalOwnerCountsAndNonTeamReviewerDoesNot(t *testing.T) {
	fx, owner, _, bob, carol, _, project, repo, _ := prFixture(t)
	ctx := context.Background()
	_ = carol
	_ = project

	// Owner approval counts when PR author is another user (alice).
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "owner-review", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch owner-review: %v", err)
	}
	// Use the fixture's alice by looking her up from the repo team membership.
	members, err := fx.service.ListTeamMembers(ctx, owner, "work", "mechanical")
	if err != nil || len(members.Members) != 1 {
		t.Fatalf("mechanical members = %+v err=%v", members, err)
	}
	alice, err := fx.store.GetUserByID(ctx, members.Members[0].UserID)
	if err != nil {
		t.Fatalf("load alice: %v", err)
	}
	// Recreate branch commit as alice (mechanical can check out/checkin).
	_ = commitBranchFile(t, fx, alice, repo.ID, "owner-review", "owner-review-alice", "docs/owner-review-2.txt", []byte("alice\n"), "add")
	ownerReviewPR, err := fx.service.CreatePullRequest(ctx, alice, repo.ID, service.CreatePullRequestInput{
		Title: "Alice PR", SourceBranch: "owner-review", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest alice: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, owner, repo.ID, ownerReviewPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("owner approval: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, ownerReviewPR.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release with owner approval: %v", err)
	}

	// bob gets repo:approve via a non-approval team (reviewers role manager), so
	// his approval must not count because he is not in the configured managers team.
	files, _ := policypkg.DefaultTemplateFiles()
	teams := string(files["rbac/teams.yaml"])
	teams += "  - slug: reviewers\n    name: Reviewers\n    description: Other approvers\n    role: manager\n"
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "rbac/teams.yaml", []byte(teams), "extra-reviewers-team")
	assignTeamMembers(t, fx, owner, "work", "reviewers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	nonTeamPR := openFeaturePR(t, fx, owner, repo.ID, "nonteam", "nonteam-1", "docs/nonteam.txt", []byte("nonteam\n"))
	if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, nonTeamPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("bob reviewers approval: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, nonTeamPR.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
		t.Fatalf("release with non-approval-team reviewer code = %q, want approval_required", model.Code(err))
	}
}

func TestApprovalMergeTimeEligibilityAndCommentedSemantics(t *testing.T) {
	t.Run("removed team membership does not count", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "removed-team", "removed-team-1", "docs/removed-team.txt", []byte("x\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{})
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("release after reviewer removed from team code = %q, want approval_required", model.Code(err))
		}
	})

	t.Run("removed repo:approve does not count", func(t *testing.T) {
		fx, owner, _, _, carol, _, project, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "removed-perm", "removed-perm-1", "docs/removed-perm.txt", []byte("y\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		files, _ := policypkg.DefaultTemplateFiles()
		roles := string(files["rbac/roles.yaml"])
		updated := strings.Replace(roles, "  manager:\n    permissions:\n      - repo:read\n      - repo:approve\n", "  manager:\n    permissions:\n      - repo:read\n", 1)
		if updated == roles {
			t.Fatal("failed to remove manager repo:approve")
		}
		updateConfigFile(t, fx, owner, project.ConfigRepoID, "rbac/roles.yaml", []byte(updated), "manager-no-approve")
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("release after repo:approve removed code = %q, want approval_required", model.Code(err))
		}
	})

	t.Run("reviewer added to team before merge counts", func(t *testing.T) {
		fx, owner, _, bob, _, _, project, repo, _ := prFixture(t)
		ctx := context.Background()
		files, _ := policypkg.DefaultTemplateFiles()
		teams := string(files["rbac/teams.yaml"])
		teams += "  - slug: reviewers\n    name: Reviewers\n    description: Other approvers\n    role: manager\n"
		updateConfigFile(t, fx, owner, project.ConfigRepoID, "rbac/teams.yaml", []byte(teams), "reviewers-for-add")
		assignTeamMembers(t, fx, owner, "work", "reviewers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
		pr := openFeaturePR(t, fx, owner, repo.ID, "added-team", "added-team-1", "docs/added-team.txt", []byte("z\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob approval: %v", err)
		}
		// Bob joins the configured managers team before merge; eligibility is checked at merge time.
		members, err := fx.service.ListTeamMembers(ctx, owner, "work", "managers")
		if err != nil {
			t.Fatalf("ListTeamMembers managers: %v", err)
		}
		ids := make([]int64, 0, len(members.Members)+1)
		for _, member := range members.Members {
			ids = append(ids, member.UserID)
		}
		ids = append(ids, bob.ID)
		assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: ids})
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release after reviewer joined approval team: %v", err)
		}
	})

	t.Run("commented preserves approval decision", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "commented", "commented-1", "docs/commented.txt", []byte("c\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "commented", Body: "note"}, apiMeta()); err != nil {
			t.Fatalf("carol comment: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release after comment preserved approval: %v", err)
		}
	})
}

func TestApprovalPolicyChangesLiveAskAgainAndFallback(t *testing.T) {
	t.Run("policy 1 to 0 makes open PR releasable", func(t *testing.T) {
		fx, owner, _, _, _, _, project, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "policy-zero", "policy-zero-1", "docs/p0.txt", []byte("p0\n"))
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("release with needed 1 code = %q, want approval_required", model.Code(err))
		}
		setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
			return strings.Replace(wf, "  needed: 1\n", "  needed: 0\n", 1)
		}, "policy-to-zero")
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release after policy 1->0: %v", err)
		}
	})

	t.Run("policy 0 to 1 blocks open PR", func(t *testing.T) {
		fx, owner, _, _, _, _, project, repo, _ := prFixture(t)
		ctx := context.Background()
		setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
			return strings.Replace(wf, "  needed: 1\n", "  needed: 0\n", 1)
		}, "policy-to-zero-before-pr")
		pr := openFeaturePR(t, fx, owner, repo.ID, "policy-one", "policy-one-1", "docs/p1.txt", []byte("p1\n"))
		defaultFiles, err := policypkg.DefaultTemplateFiles()
		if err != nil {
			t.Fatalf("DefaultTemplateFiles: %v", err)
		}
		updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", defaultFiles["workflows/repo-lifecycle.yaml"], "policy-to-one")
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("release after policy 0->1 code = %q, want approval_required", model.Code(err))
		}
	})

	t.Run("ask_again false keeps prior approval across new version", func(t *testing.T) {
		fx, owner, _, _, carol, _, project, repo, _ := prFixture(t)
		ctx := context.Background()
		setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
			return strings.Replace(wf, "  ask_again: true\n", "  ask_again: false\n", 1)
		}, "ask-again-false")
		pr := openFeaturePR(t, fx, owner, repo.ID, "old-approval", "old-approval-1", "docs/old-approval.txt", []byte("o\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		_ = commitBranchFile(t, fx, owner, repo.ID, "old-approval", "old-approval-2", "docs/old-approval-2.txt", []byte("o2\n"), "add")
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release with ask_again false prior approval: %v", err)
		}
	})

	t.Run("ask_again true blocks stale approval and details report it", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "stale-approval", "stale-approval-1", "docs/stale.txt", []byte("s\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		_ = commitBranchFile(t, fx, owner, repo.ID, "stale-approval", "stale-approval-2", "docs/stale-2.txt", []byte("s2\n"), "add")
		_, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if model.Code(err) != "approval_required" {
			t.Fatalf("release with stale approval code = %q, want approval_required", model.Code(err))
		}
		var approvalErr *model.Error
		if !errorsAs(err, &approvalErr) || approvalErr.Details["required"] != 1 || approvalErr.Details["staleApprovals"] != 1 {
			t.Fatalf("stale approval blockers = %+v", approvalErr)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol re-approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release after current-head re-approval: %v", err)
		}
	})

	t.Run("fallback missing approval rejects zero approvals and one approval succeeds", func(t *testing.T) {
		fx, owner, _, _, carol, _, project, repo, _ := prFixture(t)
		ctx := context.Background()
		setApprovalWorkflow(t, fx, owner, project, func(wf string) string {
			return strings.Replace(wf, "approval:\n  team: managers\n  needed: 1\n  ask_again: true\n", "", 1)
		}, "approval-removed-fallback")
		pr := openFeaturePR(t, fx, owner, repo.ID, "fallback", "fallback-1", "docs/fallback.txt", []byte("f\n"))
		_, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if model.Code(err) != "approval_required" {
			t.Fatalf("fallback zero-approval release code = %q, want approval_required", model.Code(err))
		}
		var approvalErr *model.Error
		if !errorsAs(err, &approvalErr) || approvalErr.Details["reason"] != policypkg.ApprovalPolicyFallbackReason ||
			approvalErr.Details["defaulted"] != true || approvalErr.Details["required"] != 1 {
			t.Fatalf("fallback blockers = %+v", approvalErr)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("fallback approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("fallback release with one approval: %v", err)
		}
	})
}

func TestHistoricalSelfApprovalIsNotCountedOnNormalRepo(t *testing.T) {
	fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	_ = carol
	pr := openFeaturePR(t, fx, owner, repo.ID, "historical-normal", "historical-normal-1", "docs/historical.txt", []byte("h\n"))
	if _, err := fx.store.AddWorkItemReview(ctx, store.AddWorkItemReviewParams{
		RepoID: repo.ID, WorkItemID: pr.ID, Number: pr.Number, ReviewerID: owner.ID,
		Status: "approved", CommitSHA: pr.HeadSHA, Origin: audit.OriginAPI, IPAddress: "127.0.0.1",
	}); err != nil {
		t.Fatalf("insert historical self approval: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
		t.Fatalf("release with historical self approval code = %q, want approval_required", model.Code(err))
	}
}

func TestHistoricalSelfApprovalNotCountedWhenLastCheckinByAnotherUser(t *testing.T) {
	t.Run("normal repository", func(t *testing.T) {
		fx, owner, alice, _, _, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "hist-other", "hist-other-owner", "docs/hist-owner.txt", []byte("owner\n"))
		lastHead := commitBranchFile(t, fx, alice, repo.ID, "hist-other", "hist-other-alice", "docs/hist-alice.txt", []byte("alice\n"), "add")
		// Simulate a historical self-approval row from the PR author at the current head.
		if _, err := fx.store.AddWorkItemReview(ctx, store.AddWorkItemReviewParams{
			RepoID: repo.ID, WorkItemID: pr.ID, Number: pr.Number, ReviewerID: owner.ID,
			Status: "approved", CommitSHA: lastHead, Origin: audit.OriginAPI, IPAddress: "127.0.0.1",
		}); err != nil {
			t.Fatalf("insert author approval row: %v", err)
		}
		_, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if model.Code(err) != "approval_required" {
			t.Fatalf("author self-approval with other user last checkin code = %q, want approval_required", model.Code(err))
		}
		var domainErr *model.Error
		if !errorsAs(err, &domainErr) || domainErr.Details["ineligibleApprovals"] != 1 || domainErr.Details["valid"] != 0 {
			t.Fatalf("author self-approval blockers = %+v", domainErr)
		}
	})

	t.Run("config repository", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		bob := rbacUser(t, fx, "bob")
		project := ownedProject(t, fx, owner, "histcfg", "private")
		enablePolicyAdminManagersTeam(t, fx, owner, project)
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
		ctx := context.Background()
		files, _ := policypkg.DefaultTemplateFiles()
		lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		lock48 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 48", 1)
		pr, branch := createConfigPullRequest(t, fx, owner, project, "hist-cfg", "hist-config", lock12)
		lastHead := commitBranchFile(t, fx, bob, project.ConfigRepoID, branch, "hist-config-bob", "policies/lock.yaml", []byte(lock48), "modify")
		if _, err := fx.store.AddWorkItemReview(ctx, store.AddWorkItemReviewParams{
			RepoID: project.ConfigRepoID, WorkItemID: pr.ID, Number: pr.Number, ReviewerID: owner.ID,
			Status: "approved", CommitSHA: lastHead, Origin: audit.OriginAPI, IPAddress: "127.0.0.1",
		}); err != nil {
			t.Fatalf("insert config author approval row: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("config author self-approval with bob last checkin code = %q, want approval_required", model.Code(err))
		}
	})
}

func TestDisabledReviewerApprovalNotCounted(t *testing.T) {
	t.Run("normal repository", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "disabled-review", "disabled-review-1", "docs/disabled.txt", []byte("d\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		if _, err := fx.service.SetUserDisabled(ctx, fx.user, carol.ID, true, apiMeta()); err != nil {
			t.Fatalf("SetUserDisabled carol: %v", err)
		}
		_, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if model.Code(err) != "approval_required" {
			t.Fatalf("disabled reviewer release code = %q, want approval_required", model.Code(err))
		}
		var domainErr *model.Error
		if !errorsAs(err, &domainErr) || domainErr.Details["ineligibleApprovals"] != 1 || domainErr.Details["valid"] != 0 {
			t.Fatalf("disabled reviewer blockers = %+v", domainErr)
		}
	})

	t.Run("config repository", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		bob := rbacUser(t, fx, "bob")
		project := ownedProject(t, fx, owner, "disabledcfg", "private")
		enablePolicyAdminManagersTeam(t, fx, owner, project)
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
		ctx := context.Background()
		files, _ := policypkg.DefaultTemplateFiles()
		lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		pr, _ := createConfigPullRequest(t, fx, owner, project, "disabled-cfg", "disabled-config", lock12)
		if _, err := fx.service.AddPullRequestReview(ctx, bob, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob config approval: %v", err)
		}
		if _, err := fx.service.SetUserDisabled(ctx, fx.user, bob.ID, true, apiMeta()); err != nil {
			t.Fatalf("SetUserDisabled bob: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("disabled config reviewer release code = %q, want approval_required", model.Code(err))
		}
	})
}
