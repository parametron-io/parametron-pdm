package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func setRepositoryWorkflowStatus(t *testing.T, fx fixture, actor model.User, repoID int64, status string) {
	t.Helper()
	raw, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if _, err := fx.service.UpdateRepositoryMetadata(context.Background(), actor, repoID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"status": raw},
	}, apiMeta()); err != nil {
		t.Fatalf("set repository status %s: %v", status, err)
	}
}

func TestApprovedInReviewPROwnerCanMergeAndCompletesRepoOnMerge(t *testing.T) {
	fx, owner, _, _, carol, _, _, repo, mainCommit := prFixture(t)
	ctx := context.Background()
	setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "merge-complete-feature", "docs/feature.txt", []byte("feature\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Merge completion PR", SourceBranch: "feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve review: %v", err)
	}
	released, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil {
		t.Fatalf("owner release after approval in-review repo: %v", err)
	}
	if released.State != "released" || released.Number != pr.Number {
		t.Fatalf("released PR = %+v", released)
	}
	meta, err := fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil {
		t.Fatalf("GetRepositoryMetadata: %v", err)
	}
	if got := decodeMetadataString(t, meta.Fields["status"]); got != "done" {
		t.Fatalf("repository status after merge = %q, want done", got)
	}
	_ = mainCommit
}

func TestApprovedUnmergedPRKeepsRepoWritableAndAcceptsSourceCheckin(t *testing.T) {
	fx, owner, alice, _, carol, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "approved-pr-1", "docs/approved-1.txt", []byte("one\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Approved unmerged PR", SourceBranch: "feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve: %v", err)
	}
	meta, err := fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "in-review" {
		t.Fatalf("status after approval = %+v err=%v, want in-review", meta, err)
	}
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta()); err != nil {
		t.Fatalf("approved unmerged repo should remain writable: %v", err)
	}
	if _, err := checkinBranchFile(t, fx, owner, repo.ID, "feature", pr.HeadSHA, "approved-pr-2", "docs/approved-2.txt", []byte("two\n")); err != nil {
		t.Fatalf("approved unmerged PR should accept new source checkin: %v", err)
	}
	meta, err = fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "in-review" {
		t.Fatalf("status after new checkin = %+v err=%v, want in-review", meta, err)
	}
}

func TestRepoMergedWorkflowOnlyCompletesOnDefaultBranchTarget(t *testing.T) {
	fx, owner, alice, _, carol, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
	for _, branch := range []string{"release", "feature"} {
		if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: branch, StartPoint: "main"}, apiMeta()); err != nil {
			t.Fatalf("CreateBranch %s: %v", branch, err)
		}
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "nondefault-1", "docs/nondefault.txt", []byte("nondefault\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Non-default target PR", SourceBranch: "feature", TargetBranch: "release",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release to non-default branch: %v", err)
	}
	meta, err := fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "in-review" {
		t.Fatalf("non-default merge status = %+v err=%v, want in-review", meta, err)
	}
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta()); err != nil {
		t.Fatalf("repo should not become read-only after non-default merge: %v", err)
	}
	var applied int
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'workflow.rule_applied' AND scope_id = ? AND metadata_json LIKE '%"rule":"approve-release"%'`, repo.ID,
	).Scan(&applied); err != nil || applied != 0 {
		t.Fatalf("approve-release rule applied count after non-default merge = %d err=%v, want 0", applied, err)
	}
}

func TestLegacyApprovedPolicyStillEvaluatesOnApprovalUntilMigrated(t *testing.T) {
	fx, owner, _, _, carol, _, project, repo, _ := prFixture(t)
	ctx := context.Background()
	files, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	legacy := strings.Replace(string(files["workflows/repo-lifecycle.yaml"]), "  - name: approve-release\n    event: pr.merged\n", "  - name: approve-release\n    event: pr.approved\n", 1)
	if legacy == string(files["workflows/repo-lifecycle.yaml"]) {
		t.Fatal("failed to build legacy pr.approved policy")
	}
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(legacy), "legacy-pr-approved")
	setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "legacy-feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "legacy-feature", "legacy-feature-1", "docs/legacy.txt", []byte("legacy\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Legacy policy PR", SourceBranch: "legacy-feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve with legacy policy: %v", err)
	}
	meta, err := fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "done" {
		t.Fatalf("legacy pr.approved policy status = %+v err=%v, want done on approval", meta, err)
	}
}
