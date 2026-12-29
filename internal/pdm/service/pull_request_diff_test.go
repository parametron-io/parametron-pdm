package service_test

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func TestPullRequestDiffUsesMergeBaseBinarySummaryFiltersPaginationAndPermissions(t *testing.T) {
	fx, owner, alice, bob, _, dave, _, repo, mainCommit := prFixture(t)
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	ctx := context.Background()
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch feature: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "diff-a-modify", "docs/a.txt", []byte("alpha changed\n"), "modify")
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "diff-feature", "docs/feature.txt", []byte("feature line\n"), "add")
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "diff-z", "docs/z.txt", []byte("z line\n"), "add")
	binaryContent := binaryFixture(7)
	featureHead := commitBranchFile(t, fx, owner, repo.ID, "feature", "diff-binary", "parts/cad.FCStd", binaryContent, "add")
	pr, err := fx.service.CreatePullRequest(ctx, alice, repo.ID, service.CreatePullRequestInput{
		Title: "Feature diff PR", SourceBranch: "feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	result, err := fx.service.GetPullRequestDiff(ctx, bob, repo.ID, pr.Number, service.PullRequestDiffQuery{})
	if err != nil {
		t.Fatalf("GetPullRequestDiff: %v", err)
	}
	if result.RepoID != repo.ID || result.BaseSHA != mainCommit || result.CommitSHA != featureHead {
		t.Fatalf("unexpected diff refs: %+v (main=%s feature=%s)", result, mainCommit, featureHead)
	}
	if result.Total != 4 || result.Limit != service.RepoDiffLimitDefault || result.Offset != 0 || len(result.Files) != 4 {
		t.Fatalf("unexpected diff paging: %+v", result)
	}
	wantPaths := []string{"docs/a.txt", "docs/feature.txt", "docs/z.txt", "parts/cad.FCStd"}
	for i, path := range wantPaths {
		if result.Files[i].Path != path {
			t.Fatalf("file[%d] path = %q, want %q (files=%+v)", i, result.Files[i].Path, path, result.Files)
		}
	}
	if result.Files[0].ChangeType != "modified" || !strings.Contains(result.Files[0].Diff, "-alpha") || !strings.Contains(result.Files[0].Diff, "+alpha changed") {
		t.Fatalf("modified text diff = %+v", result.Files[0])
	}
	binary := result.Files[3]
	if !binary.Binary || binary.ChangeType != "added" || binary.BinarySummary != "binary file added" ||
		binary.Diff != "" || binary.NewSHA256 == "" || binary.NewSizeBytes != int64(len(binaryContent)) {
		t.Fatalf("unexpected binary diff entry: %+v", binary)
	}

	filtered, err := fx.service.GetPullRequestDiff(ctx, bob, repo.ID, pr.Number, service.PullRequestDiffQuery{Path: "parts/cad.FCStd"})
	if err != nil {
		t.Fatalf("filtered diff: %v", err)
	}
	if filtered.Total != 1 || len(filtered.Files) != 1 || filtered.Files[0].Path != "parts/cad.FCStd" || !filtered.Files[0].Binary {
		t.Fatalf("unexpected filtered diff: %+v", filtered)
	}

	page, err := fx.service.GetPullRequestDiff(ctx, bob, repo.ID, pr.Number, service.PullRequestDiffQuery{Limit: 2, Offset: 1})
	if err != nil {
		t.Fatalf("paged diff: %v", err)
	}
	if page.Total != 4 || page.Limit != 2 || page.Offset != 1 || len(page.Files) != 2 ||
		page.Files[0].Path != "docs/feature.txt" || page.Files[1].Path != "docs/z.txt" {
		t.Fatalf("unexpected diff page: %+v", page)
	}
	tail, err := fx.service.GetPullRequestDiff(ctx, bob, repo.ID, pr.Number, service.PullRequestDiffQuery{Limit: 2, Offset: 3})
	if err != nil || len(tail.Files) != 1 || tail.Files[0].Path != "parts/cad.FCStd" {
		t.Fatalf("unexpected diff tail: %+v err=%v", tail, err)
	}
	empty, err := fx.service.GetPullRequestDiff(ctx, bob, repo.ID, pr.Number, service.PullRequestDiffQuery{Offset: 10})
	if err != nil || empty.Total != 4 || empty.Files == nil || len(empty.Files) != 0 {
		t.Fatalf("unexpected empty diff page: %+v err=%v", empty, err)
	}
	repeat, err := fx.service.GetPullRequestDiff(ctx, bob, repo.ID, pr.Number, service.PullRequestDiffQuery{})
	if err != nil || !reflect.DeepEqual(result, repeat) {
		t.Fatalf("diff not deterministic: first=%+v repeat=%+v err=%v", result, repeat, err)
	}

	// Permissions and not-found classification.
	if _, err := fx.service.GetPullRequestDiff(ctx, dave, repo.ID, pr.Number, service.PullRequestDiffQuery{}); model.Code(err) != "forbidden" {
		t.Fatalf("outsider diff code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.GetPullRequestDiff(ctx, owner, 999999, pr.Number, service.PullRequestDiffQuery{}); model.Code(err) != "not_found" {
		t.Fatalf("missing repo diff code = %q, want not_found", model.Code(err))
	}
	if _, err := fx.service.GetPullRequestDiff(ctx, owner, repo.ID, 999, service.PullRequestDiffQuery{}); model.Code(err) != "work_item_not_found" {
		t.Fatalf("missing PR diff code = %q, want work_item_not_found", model.Code(err))
	}
	issue, err := fx.service.CreateIssue(ctx, alice, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "Not a PR"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	if _, err := fx.service.GetPullRequestDiff(ctx, owner, repo.ID, issue.Number, service.PullRequestDiffQuery{}); model.Code(err) != "work_item_not_found" {
		t.Fatalf("issue diff code = %q, want work_item_not_found", model.Code(err))
	}

	// Advance target/main after the PR branch was created. Merge-base must stay
	// at the original main commit, so main-only changes do not enter the diff.
	_ = commitBranchFile(t, fx, owner, repo.ID, "main", "diff-main-advance", "docs/main-only.txt", []byte("main advanced\n"), "add")
	advanced, err := fx.service.GetPullRequestDiff(ctx, bob, repo.ID, pr.Number, service.PullRequestDiffQuery{})
	if err != nil {
		t.Fatalf("diff after target advance: %v", err)
	}
	if advanced.BaseSHA != mainCommit || advanced.CommitSHA != featureHead || advanced.Total != 4 {
		t.Fatalf("merge-base moved or target changes leaked: %+v", advanced)
	}
	for _, file := range advanced.Files {
		if file.Path == "docs/main-only.txt" {
			t.Fatalf("target-only file leaked into PR diff: %+v", advanced.Files)
		}
		if file.Path == "docs/a.txt" && strings.Contains(file.Diff, "main advanced") {
			t.Fatalf("target change leaked into PR diff: %+v", file)
		}
	}
}
