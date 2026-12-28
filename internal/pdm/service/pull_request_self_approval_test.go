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

func enablePolicyAdminManagersTeam(t *testing.T, fx fixture, owner model.User, project model.Project) {
	t.Helper()
	files, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	teams := string(files["rbac/teams.yaml"])
	updated := strings.Replace(teams, "    role: manager\n", "    role: policy_admin\n", 1)
	if updated == teams {
		t.Fatal("failed to remap managers team to policy_admin role")
	}
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "rbac/teams.yaml", []byte(updated), "managers-policy-admin-"+project.Slug)
}

func createConfigPullRequest(t *testing.T, fx fixture, actor model.User, project model.Project, branch, key, lockPolicy string) (model.WorkItem, string) {
	t.Helper()
	ctx := context.Background()
	configRepoID := project.ConfigRepoID
	if _, err := fx.service.CreateBranch(ctx, actor, configRepoID, service.CreateBranchInput{Name: branch, StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch config %s: %v", branch, err)
	}
	path := "policies/lock.yaml"
	checkout, err := fx.service.Checkout(ctx, actor, configRepoID, service.CheckoutInput{Branch: branch, Paths: []string{path}}, apiMeta())
	if err != nil {
		t.Fatalf("Checkout config %s: %v", branch, err)
	}
	digest := uploadObject(t, fx, []byte(lockPolicy))
	if _, err := fx.service.Checkin(ctx, actor, configRepoID, service.CheckinInput{
		Branch: branch, BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: key,
		Changes: []model.CheckinChange{{Path: path, Action: string(model.ActionModify), SHA256: digest}},
	}, apiMeta()); err != nil {
		t.Fatalf("Checkin config %s: %v", branch, err)
	}
	if _, err := fx.service.ReleaseLockGroup(ctx, actor, configRepoID, checkout.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("ReleaseLockGroup config: %v", err)
	}
	pr, err := fx.service.CreatePullRequest(ctx, actor, configRepoID, service.CreatePullRequestInput{
		Title: "Config update " + key, SourceBranch: branch, TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest config %s: %v", branch, err)
	}
	return pr, branch
}

func latestAuditMetadata(t *testing.T, fx fixture, action string, repoID int64) string {
	t.Helper()
	var metadata string
	if err := fx.db.QueryRowContext(context.Background(),
		`SELECT metadata_json FROM audit_events WHERE action = ? AND scope_id = ? ORDER BY id DESC LIMIT 1`,
		action, repoID,
	).Scan(&metadata); err != nil {
		t.Fatalf("load audit %s for repo %d: %v", action, repoID, err)
	}
	return metadata
}

func TestConfigRepoSolePolicyAdminExceptionDeduplicatesOwnerAndTeamMembership(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	project := ownedProject(t, fx, owner, "dedupe", "private")
	enablePolicyAdminManagersTeam(t, fx, owner, project)
	assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{owner.ID}})

	files, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	lockPolicy := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
	pr, _ := createConfigPullRequest(t, fx, owner, project, "dedupe-cfg", "dedupe-config", lockPolicy)

	if _, err := fx.service.AddPullRequestReview(context.Background(), owner, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("sole policy admin self-approval should be allowed: %v", err)
	}
	if metadata := latestAuditMetadata(t, fx, "pr.approved", project.ConfigRepoID); !strings.Contains(metadata, `"solePolicyAdminException":true`) {
		t.Fatalf("missing sole-policy-admin exception audit on approval: %s", metadata)
	}
	if _, err := fx.service.ReleasePullRequest(context.Background(), owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("sole policy admin release should be allowed: %v", err)
	}
	if metadata := latestAuditMetadata(t, fx, "pr.merged", project.ConfigRepoID); !strings.Contains(metadata, `"solePolicyAdminException":true`) {
		t.Fatalf("missing sole-policy-admin exception audit on merge: %s", metadata)
	}
}

func TestConfigRepoSolePolicyAdminCountExcludesInstanceAdminAndDisabled(t *testing.T) {
	t.Run("instance admin alone is not counted", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		project := ownedProject(t, fx, owner, "instadmin", "private")
		if _, err := fx.store.CreateUser(context.Background(), "instance-only", "instance-only@example.test", true); err != nil {
			t.Fatalf("CreateUser instance admin: %v", err)
		}
		files, _ := policypkg.DefaultTemplateFiles()
		lockPolicy := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		pr, _ := createConfigPullRequest(t, fx, owner, project, "inst-cfg", "inst-config", lockPolicy)
		if _, err := fx.service.AddPullRequestReview(context.Background(), owner, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("owner sole-admin self-approval should ignore instance-admin-only user: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(context.Background(), owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("owner sole-admin release should ignore instance-admin-only user: %v", err)
		}
	})

	t.Run("disabled policy admin is not counted", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		disabled := rbacUser(t, fx, "disabled-admin")
		project := ownedProject(t, fx, owner, "disabledadmin", "private")
		enablePolicyAdminManagersTeam(t, fx, owner, project)
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{disabled.ID}})
		if _, err := fx.service.SetUserDisabled(context.Background(), fx.user, disabled.ID, true, apiMeta()); err != nil {
			t.Fatalf("SetUserDisabled: %v", err)
		}
		files, _ := policypkg.DefaultTemplateFiles()
		lockPolicy := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		pr, _ := createConfigPullRequest(t, fx, owner, project, "disabled-cfg", "disabled-config", lockPolicy)
		if _, err := fx.service.AddPullRequestReview(context.Background(), owner, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("owner sole-admin self-approval should ignore disabled admin: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(context.Background(), owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("owner sole-admin release should ignore disabled admin: %v", err)
		}
	})
}

func TestSelfApprovalRejectedOnNormalRepoAndAllowedOnlyOnConfigRepo(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	project := ownedProject(t, fx, owner, "selfrule", "private")
	ctx := context.Background()
	repo, err := fx.service.CreateRepository(ctx, owner, project.Slug, service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	_ = seedFilesBatch(t, fx, owner, repo.ID, "self-main", map[string][]byte{"docs/a.txt": []byte("a\n")})
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "self-feature", "docs/b.txt", []byte("b\n"), "add")
	normalPR, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Owner PR", SourceBranch: "feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest normal: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, owner, repo.ID, normalPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); model.Code(err) != "self_review_not_allowed" {
		t.Fatalf("normal repo owner self-approval code = %q, want self_review_not_allowed", model.Code(err))
	}
	var reviewCount, approvalAudit int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_item_reviews WHERE work_item_id = ?`, normalPR.ID).Scan(&reviewCount); err != nil || reviewCount != 0 {
		t.Fatalf("rejected self-approval review count = %d err=%v, want 0", reviewCount, err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'pr.approved' AND scope_id = ?`, repo.ID).Scan(&approvalAudit); err != nil || approvalAudit != 0 {
		t.Fatalf("rejected self-approval audit count = %d err=%v, want 0", approvalAudit, err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, owner, repo.ID, normalPR.Number, service.AddPullRequestReviewInput{Status: "commented", Body: "author note"}, apiMeta()); err != nil {
		t.Fatalf("author commented review should remain allowed: %v", err)
	}

	files, _ := policypkg.DefaultTemplateFiles()
	lockPolicy := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
	configPR, _ := createConfigPullRequest(t, fx, owner, project, "self-cfg", "self-config", lockPolicy)
	if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, configPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("config repo sole-admin self-approval should be allowed: %v", err)
	}
}

func TestConfigRepoSolePolicyAdminExceptionReevaluatedAtMerge(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	bob := rbacUser(t, fx, "bob")
	project := ownedProject(t, fx, owner, "recount", "private")
	enablePolicyAdminManagersTeam(t, fx, owner, project)
	ctx := context.Background()
	configRepoID := project.ConfigRepoID
	files, _ := policypkg.DefaultTemplateFiles()
	lockPolicy := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
	pr, _ := createConfigPullRequest(t, fx, owner, project, "recount-cfg", "recount-config", lockPolicy)
	if _, err := fx.service.AddPullRequestReview(ctx, owner, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("sole-admin self-approval should be allowed before adding second admin: %v", err)
	}
	// Add a second active policy admin after approval.
	assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{owner.ID, bob.ID}})
	if _, err := fx.service.ReleasePullRequest(ctx, owner, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
		t.Fatalf("release after second admin added code = %q, want approval_required", model.Code(err))
	}
	if _, err := fx.service.GetPullRequest(ctx, owner, configRepoID, pr.Number); err != nil {
		t.Fatalf("PR should remain open after blocked release: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, bob, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("second active policy admin approval: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release after second active policy admin approval: %v", err)
	}
	if metadata := latestAuditMetadata(t, fx, "pr.merged", configRepoID); strings.Contains(metadata, `"solePolicyAdminException":true`) {
		t.Fatalf("normal second-admin approval must not record sole-admin exception: %s", metadata)
	}
}

func TestConfigRepoHistoricalSelfApprovalIsNotCounted(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	bob := rbacUser(t, fx, "bob")
	project := ownedProject(t, fx, owner, "historical", "private")
	enablePolicyAdminManagersTeam(t, fx, owner, project)
	assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	ctx := context.Background()
	configRepoID := project.ConfigRepoID
	files, _ := policypkg.DefaultTemplateFiles()
	lockPolicy := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
	pr, _ := createConfigPullRequest(t, fx, owner, project, "historical-cfg", "historical-config", lockPolicy)
	if _, err := fx.store.AddWorkItemReview(ctx, store.AddWorkItemReviewParams{
		RepoID: configRepoID, WorkItemID: pr.ID, Number: pr.Number, ReviewerID: owner.ID,
		Status: "approved", CommitSHA: pr.HeadSHA, Origin: audit.OriginAPI, IPAddress: "127.0.0.1",
	}); err != nil {
		t.Fatalf("insert historical self-approval row: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
		t.Fatalf("release with historical self-approval code = %q, want approval_required", model.Code(err))
	}
	if _, err := fx.service.AddPullRequestReview(ctx, bob, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("bob approval: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release with other active policy admin approval: %v", err)
	}
}

func TestConfigRepoApprovalRequiresCurrentHeadAndCommentPreservesDecision(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	bob := rbacUser(t, fx, "bob")
	project := ownedProject(t, fx, owner, "stale", "private")
	enablePolicyAdminManagersTeam(t, fx, owner, project)
	assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	ctx := context.Background()
	configRepoID := project.ConfigRepoID
	files, _ := policypkg.DefaultTemplateFiles()
	lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
	lock48 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 48", 1)
	pr, branch := createConfigPullRequest(t, fx, owner, project, "stale-cfg", "stale-config", lock12)
	if _, err := fx.service.AddPullRequestReview(ctx, owner, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); model.Code(err) != "self_review_not_allowed" {
		t.Fatalf("owner self-approval with second admin active code = %q, want self_review_not_allowed", model.Code(err))
	}
	if _, err := fx.service.AddPullRequestReview(ctx, bob, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("bob approval on head 1: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, bob, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "commented", Body: "still lgtm"}, apiMeta()); err != nil {
		t.Fatalf("bob comment on head 1: %v", err)
	}
	head1 := pr.HeadSHA
	_ = commitBranchFile(t, fx, owner, configRepoID, branch, "stale-config-head2", "policies/lock.yaml", []byte(lock48), "modify")
	if _, err := fx.service.AddPullRequestReview(ctx, bob, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved", CommitSHA: head1}, apiMeta()); model.Code(err) != "invalid_review" {
		t.Fatalf("stale explicit config approval code = %q, want invalid_review", model.Code(err))
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
		t.Fatalf("release with stale approval code = %q, want approval_required", model.Code(err))
	}
	if _, err := fx.service.AddPullRequestReview(ctx, bob, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("bob approval on head 2: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, bob, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "commented", Body: "comment after approval"}, apiMeta()); err != nil {
		t.Fatalf("bob comment on head 2: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release with current-head approval preserved across comments: %v", err)
	}
}
