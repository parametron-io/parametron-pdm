package service_test

import (
	"context"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func TestLastSourceBranchCheckinActorCannotApproveOwnChange(t *testing.T) {
	t.Run("normal repository", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		bob := rbacUser(t, fx, "bob")
		project := ownedProject(t, fx, owner, "lastnormal", "private")
		enablePolicyAdminManagersTeam(t, fx, owner, project)
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
		ctx := context.Background()
		repo, err := fx.service.CreateRepository(ctx, owner, project.Slug, service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateRepository: %v", err)
		}
		_ = seedFilesBatch(t, fx, owner, repo.ID, "last-main", map[string][]byte{"docs/a.txt": []byte("a\n")})
		if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
			t.Fatalf("CreateBranch: %v", err)
		}
		_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "last-feature-owner", "docs/b.txt", []byte("owner\n"), "add")
		pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
			Title: "Owner PR with second admin checkin", SourceBranch: "feature", TargetBranch: "main",
		}, apiMeta())
		if err != nil {
			t.Fatalf("CreatePullRequest: %v", err)
		}
		_ = commitBranchFile(t, fx, bob, repo.ID, "feature", "last-feature-bob", "docs/c.txt", []byte("bob\n"), "add")
		if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("release with last-checkin actor approval code = %q, want approval_required", model.Code(err))
		}
	})

	t.Run("config repository", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		bob := rbacUser(t, fx, "bob")
		project := ownedProject(t, fx, owner, "lastconfig", "private")
		enablePolicyAdminManagersTeam(t, fx, owner, project)
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
		ctx := context.Background()
		configRepoID := project.ConfigRepoID
		files, _ := policypkg.DefaultTemplateFiles()
		lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		lock48 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 48", 1)
		pr, branch := createConfigPullRequest(t, fx, owner, project, "last-cfg", "last-config", lock12)
		_ = commitBranchFile(t, fx, bob, configRepoID, branch, "last-config-bob", "policies/lock.yaml", []byte(lock48), "modify")
		if _, err := fx.service.AddPullRequestReview(ctx, bob, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob config approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("config release with last-checkin actor approval code = %q, want approval_required", model.Code(err))
		}
	})
}

func TestLastCheckinActorRuleDoesNotBlockNeededZero(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	bob := rbacUser(t, fx, "bob")
	project := ownedProject(t, fx, owner, "neededzero", "private")
	enablePolicyAdminManagersTeam(t, fx, owner, project)
	files, _ := policypkg.DefaultTemplateFiles()
	workflow := strings.Replace(string(files["workflows/repo-lifecycle.yaml"]), "  needed: 1\n", "  needed: 0\n", 1)
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(workflow), "needed-zero-checkin-rule")
	assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	ctx := context.Background()
	repo, err := fx.service.CreateRepository(ctx, owner, project.Slug, service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	_ = seedFilesBatch(t, fx, owner, repo.ID, "neededzero-main", map[string][]byte{"docs/a.txt": []byte("a\n")})
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "neededzero-owner", "docs/b.txt", []byte("owner\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "Zero PR", SourceBranch: "feature", TargetBranch: "main"}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	_ = commitBranchFile(t, fx, bob, repo.ID, "feature", "neededzero-bob", "docs/c.txt", []byte("bob\n"), "add")
	if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("bob approval: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("needed-zero release must not be blocked by last-checkin rule: %v", err)
	}
}
