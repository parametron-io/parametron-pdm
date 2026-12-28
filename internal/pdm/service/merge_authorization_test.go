package service_test

import (
	"context"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func TestNormalRepoMergeRequiresCheckinNotApprove(t *testing.T) {
	t.Run("checkin actor without approve can merge after approval", func(t *testing.T) {
		fx, owner, alice, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "merge-checkin", "merge-checkin-1", "docs/merge-checkin.txt", []byte("checkin\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		released, err := fx.service.ReleasePullRequest(ctx, alice, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if err != nil || released.State != "released" {
			t.Fatalf("alice mechanical release = %+v err=%v", released, err)
		}
	})

	t.Run("approve actor without checkin is forbidden", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "merge-approve", "merge-approve-1", "docs/merge-approve.txt", []byte("approve\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("carol approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, carol, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "forbidden" {
			t.Fatalf("carol release code = %q, want forbidden", model.Code(err))
		}
	})

	t.Run("checkin actor cannot bypass approval policy", func(t *testing.T) {
		fx, owner, alice, _, _, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "merge-no-approval", "merge-no-approval-1", "docs/merge-no-approval.txt", []byte("no approval\n"))
		if _, err := fx.service.ReleasePullRequest(ctx, alice, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("release without approval code = %q, want approval_required", model.Code(err))
		}
	})
}

func TestConfigRepoMergeAuthorizationRequiresPolicyAdminDespiteCheckin(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	project := ownedProject(t, fx, owner, "cfgmergeauth", "private")
	ctx := context.Background()
	assignTeamMembers(t, fx, owner, project.Slug, "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	files, _ := policypkg.DefaultTemplateFiles()
	lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
	pr, _ := createConfigPullRequest(t, fx, owner, project, "cfg-merge-auth", "cfg-merge-auth", lock12)
	if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("sole policy admin approval: %v", err)
	}
	// Alice has checkin (mechanical) and approve (managers manager) but no policy:admin.
	if _, err := fx.service.ReleasePullRequest(ctx, alice, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("config release by non-policy-admin with checkin+approve code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("config release by policy admin owner: %v", err)
	}
}

func TestReadOnlyRepoMergeRemainsForbidden(t *testing.T) {
	fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
	for _, branch := range []string{"first-merge", "second-merge"} {
		if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: branch, StartPoint: "main"}, apiMeta()); err != nil {
			t.Fatalf("CreateBranch %s: %v", branch, err)
		}
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "first-merge", "first-merge-1", "docs/first-merge.txt", []byte("first\n"), "add")
	_ = commitBranchFile(t, fx, owner, repo.ID, "second-merge", "second-merge-1", "docs/second-merge.txt", []byte("second\n"), "add")
	pr1, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "First merge PR", SourceBranch: "first-merge", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest pr1: %v", err)
	}
	pr2, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Second merge PR", SourceBranch: "second-merge", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest pr2: %v", err)
	}
	for _, number := range []int{pr1.Number, pr2.Number} {
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve PR %d: %v", number, err)
		}
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr1.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("first merge into in-review repo: %v", err)
	}
	meta, err := fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "done" {
		t.Fatalf("status after first merge = %+v err=%v, want done", meta, err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr2.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "repository_read_only" {
		t.Fatalf("merge into read-only repo code = %q, want repository_read_only", model.Code(err))
	}
	blocked, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr2.Number)
	if err != nil || blocked.State != "open" {
		t.Fatalf("blocked read-only PR = %+v err=%v", blocked, err)
	}
}
