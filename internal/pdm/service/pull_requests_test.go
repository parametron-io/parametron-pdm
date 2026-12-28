package service_test

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func prFixture(t *testing.T) (fixture, model.User, model.User, model.User, model.User, model.User, model.Project, model.Repository, string) {
	t.Helper()
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	carol := rbacUser(t, fx, "carol")
	dave := rbacUser(t, fx, "dave")
	project := ownedProject(t, fx, owner, "work", "private")
	repo, err := fx.service.CreateRepository(context.Background(), owner, "work", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, "work", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}})
	mainCommit := seedFilesBatch(t, fx, owner, repo.ID, "seed-pr-main", map[string][]byte{
		"docs/a.txt": []byte("alpha\n"),
	})
	return fx, owner, alice, bob, carol, dave, project, repo, mainCommit
}

func commitBranchFile(t *testing.T, fx fixture, actor model.User, repoID int64, branch, key, path string, content []byte, action string) string {
	t.Helper()
	ctx := context.Background()
	checkout := mustCheckoutBranch(t, fx, actor, repoID, branch, path)
	digest := ""
	if action != "delete" {
		digest = uploadObject(t, fx, content)
	}
	change := model.CheckinChange{Path: path, Action: action}
	if action != "delete" {
		change.SHA256 = digest
	}
	result, err := fx.service.Checkin(ctx, actor, repoID, service.CheckinInput{
		Branch: branch, BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: key,
		Changes: []model.CheckinChange{change},
	}, apiMeta())
	if err != nil {
		t.Fatalf("branch %s checkin %s %s: %v", branch, action, path, err)
	}
	mustRelease(t, fx, actor, repoID, checkout.LockGroupID)
	return result.CommitSHA
}

func branchHead(t *testing.T, fx fixture, repoID int64, branch string) string {
	t.Helper()
	head, err := fx.service.GetBranch(context.Background(), fx.user, repoID, branch)
	if err != nil {
		t.Fatalf("GetBranch(%s): %v", branch, err)
	}
	return head.HeadCommitSHA
}

func repoFileContent(t *testing.T, fx fixture, repoID int64, branch, path string) ([]byte, bool) {
	t.Helper()
	head := branchHead(t, fx, repoID, branch)
	repoDir := gitstore.BarePath(fx.gitRoot, repoID)
	files, err := gitstore.ListTreeFiles(context.Background(), repoDir, head)
	if err != nil {
		t.Fatalf("ListTreeFiles(%s): %v", branch, err)
	}
	for _, file := range files {
		if file.Path == path {
			content, err := fx.objects.Read(context.Background(), file.SHA256)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			return content, true
		}
	}
	return nil, false
}

func binaryFixture(seed byte) []byte {
	content := make([]byte, 256)
	for i := range content {
		content[i] = byte(i)
	}
	content[0] = 0
	content[1] = seed
	content[255] = seed
	return content
}

func TestPullRequestLifecycleReviewsHeadTrackingAndRBAC(t *testing.T) {
	fx, owner, alice, bob, carol, dave, _, repo, mainCommit := prFixture(t)
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	ctx := context.Background()
	created, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta())
	if err != nil || created.HeadCommitSHA != mainCommit {
		t.Fatalf("CreateBranch feature = %+v err=%v", created, err)
	}
	featureHead1 := commitBranchFile(t, fx, owner, repo.ID, "feature", "feature-1", "docs/feature.txt", []byte("feature\n"), "add")

	// Permissions: mechanical can open PRs; product-team read only; outsider hidden.
	if _, err := fx.service.CreatePullRequest(ctx, bob, repo.ID, service.CreatePullRequestInput{
		Title: "Bob PR", SourceBranch: "feature", TargetBranch: "main",
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob create PR code = %q, want forbidden", model.Code(err))
	}
	pr, err := fx.service.CreatePullRequest(ctx, alice, repo.ID, service.CreatePullRequestInput{
		Title: "Feature PR", Body: "PR body", SourceBranch: "feature", TargetBranch: "main", Labels: []string{"bug"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if pr.Number != 1 || pr.Kind != "pr" || pr.State != "open" || pr.SourceBranch != "feature" || pr.TargetBranch != "main" ||
		pr.HeadSHA != featureHead1 || pr.AuthorID != alice.ID || len(pr.Labels) != 1 || pr.Labels[0] != "bug" {
		t.Fatalf("unexpected PR: %+v", pr)
	}
	var openedMetadata string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'pr.opened' AND scope_id = ?`, repo.ID).Scan(&openedMetadata); err != nil {
		t.Fatalf("load pr.opened audit: %v", err)
	}
	if !strings.Contains(openedMetadata, `"sourceBranch":"feature"`) || !strings.Contains(openedMetadata, `"targetBranch":"main"`) ||
		!strings.Contains(openedMetadata, `"headSha":"`+featureHead1+`"`) {
		t.Fatalf("unexpected pr.opened metadata: %s", openedMetadata)
	}

	// Validation errors for PR creation.
	for _, tc := range []struct {
		input service.CreatePullRequestInput
		code  string
	}{
		{service.CreatePullRequestInput{Title: "x", SourceBranch: "feature", TargetBranch: "feature"}, "invalid_pull_request"},
		{service.CreatePullRequestInput{Title: "x", SourceBranch: "missing", TargetBranch: "main"}, "branch_not_found"},
		{service.CreatePullRequestInput{Title: " ", SourceBranch: "feature", TargetBranch: "main"}, "invalid_request"},
	} {
		if _, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, tc.input, apiMeta()); model.Code(err) != tc.code {
			t.Fatalf("create PR %+v code = %q, want %q (err=%v)", tc.input, model.Code(err), tc.code, err)
		}
	}

	// List/get and read permissions; non-PR items reject PR-only operations.
	if _, err := fx.service.ListPullRequests(ctx, bob, repo.ID, ""); err != nil {
		t.Fatalf("bob ListPullRequests: %v", err)
	}
	if _, err := fx.service.GetPullRequest(ctx, dave, repo.ID, 1); model.Code(err) != "forbidden" {
		t.Fatalf("dave GetPullRequest code = %q, want forbidden", model.Code(err))
	}
	issue, err := fx.service.CreateIssue(ctx, alice, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "Issue"}, apiMeta())
	if err != nil || issue.Number != 2 {
		t.Fatalf("CreateIssue = %+v err=%v", issue, err)
	}
	if _, err := fx.service.GetPullRequest(ctx, owner, repo.ID, issue.Number); model.Code(err) != "invalid_pull_request" {
		t.Fatalf("GetPullRequest on issue code = %q", model.Code(err))
	}
	if _, err := fx.service.AddPullRequestReview(ctx, owner, repo.ID, issue.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); model.Code(err) != "invalid_pull_request" {
		t.Fatalf("review issue code = %q", model.Code(err))
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, issue.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "invalid_pull_request" {
		t.Fatalf("release issue code = %q", model.Code(err))
	}

	// PR head tracking follows the source branch head live.
	featureHead2 := commitBranchFile(t, fx, owner, repo.ID, "feature", "feature-2", "docs/feature2.txt", []byte("feature2\n"), "add")
	tracked, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
	if err != nil || tracked.HeadSHA != featureHead2 {
		t.Fatalf("PR head tracking = %+v err=%v, want %q", tracked, err, featureHead2)
	}

	// Reviews: require repo:approve; status/commit validation; events.
	if _, err := fx.service.AddPullRequestReview(ctx, alice, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice review code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob review code = %q, want forbidden", model.Code(err))
	}
	commented, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "commented", Body: "looks ok"}, apiMeta())
	if err != nil || commented.Status != "commented" || commented.CommitSHA != featureHead2 || commented.ReviewerUsername != "carol" || commented.Body != "looks ok" {
		t.Fatalf("commented review = %+v err=%v", commented, err)
	}
	approved, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta())
	if err != nil || approved.Status != "approved" || approved.CommitSHA != featureHead2 {
		t.Fatalf("approved review = %+v err=%v", approved, err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "lgtm"}, apiMeta()); model.Code(err) != "invalid_review" {
		t.Fatalf("invalid review status code = %q", model.Code(err))
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved", CommitSHA: strings.Repeat("f", 40)}, apiMeta()); model.Code(err) != "invalid_commit" {
		t.Fatalf("missing review commit code = %q", model.Code(err))
	}
	// Advance main with a commit not present on the source branch; reviewing it fails.
	_ = commitBranchFile(t, fx, owner, repo.ID, "main", "main-new-file", "docs/main-new.txt", []byte("main-new\n"), "add")
	mainAhead := branchHead(t, fx, repo.ID, "main")
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved", CommitSHA: mainAhead}, apiMeta()); model.Code(err) != "invalid_review" {
		t.Fatalf("off-branch review commit code = %q", model.Code(err))
	}
	reviews, err := fx.service.ListPullRequestReviews(ctx, bob, repo.ID, pr.Number)
	if err != nil || len(reviews) != 2 || reviews[0].Status != "commented" || reviews[1].Status != "approved" {
		t.Fatalf("reviews = %+v err=%v", reviews, err)
	}
	var reviewAudit, approveAudit int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'pr.review_submitted' AND scope_id = ?`, repo.ID).Scan(&reviewAudit); err != nil || reviewAudit != 2 {
		t.Fatalf("pr.review_submitted count = %d err=%v, want 2", reviewAudit, err)
	}
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'pr.approved' AND scope_id = ?`, repo.ID).Scan(&approveAudit); err != nil || approveAudit != 1 {
		t.Fatalf("pr.approved count = %d err=%v, want 1", approveAudit, err)
	}

	// Close/reopen PR transitions and release permission.
	closed, err := fx.service.PatchWorkItem(ctx, alice, repo.ID, pr.Number, service.PatchWorkItemInput{State: stringPtr("closed")}, apiMeta())
	if err != nil || closed.State != "closed" || closed.ClosedAt == nil {
		t.Fatalf("close PR = %+v err=%v", closed, err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "invalid_work_item_state" {
		t.Fatalf("release closed PR code = %q", model.Code(err))
	}
	reopened, err := fx.service.ReopenWorkItem(ctx, alice, repo.ID, pr.Number, apiMeta())
	if err != nil || reopened.State != "open" || reopened.ClosedAt != nil {
		t.Fatalf("reopen PR = %+v err=%v", reopened, err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, carol, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("carol release without checkin code = %q, want forbidden", model.Code(err))
	}

	// Disjoint changes merge cleanly; source branch cleanup and PR release state.
	released, err := fx.service.ReleasePullRequest(ctx, alice, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil {
		t.Fatalf("ReleasePullRequest: %v", err)
	}
	if released.State != "released" || released.ClosedAt == nil || released.HeadSHA != featureHead2 || len(released.Reviews) != 2 {
		t.Fatalf("released PR = %+v", released)
	}
	if _, err := fx.service.GetBranch(ctx, owner, repo.ID, "feature"); model.Code(err) != "branch_not_found" {
		t.Fatalf("source branch not cleaned up: %q", model.Code(err))
	}
	mergedHead := branchHead(t, fx, repo.ID, "main")
	if mergedHead == mainAhead || mergedHead == featureHead2 {
		t.Fatalf("unexpected merged main head %q", mergedHead)
	}
	for _, path := range []string{"docs/feature.txt", "docs/feature2.txt", "docs/main-new.txt", "docs/a.txt"} {
		if _, ok := repoFileContent(t, fx, repo.ID, "main", path); !ok {
			t.Fatalf("merged main missing %s", path)
		}
	}
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)
	for _, ancestor := range []string{mainAhead, featureHead2} {
		isAncestor, err := gitstore.IsAncestor(ctx, repoDir, ancestor, mergedHead)
		if err != nil || !isAncestor {
			t.Fatalf("merge commit missing parent %q: ancestor=%v err=%v", ancestor, isAncestor, err)
		}
	}
	var mergedMetadata string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'pr.merged' AND scope_id = ?`, repo.ID).Scan(&mergedMetadata); err != nil {
		t.Fatalf("load pr.merged audit: %v", err)
	}
	if !strings.Contains(mergedMetadata, `"mergeCommitSha":"`+mergedHead+`"`) || !strings.Contains(mergedMetadata, `"mergeType":"three_way"`) ||
		!strings.Contains(mergedMetadata, `"state":"released"`) || !strings.Contains(mergedMetadata, `"sourceBranch":"feature"`) {
		t.Fatalf("unexpected pr.merged metadata: %s", mergedMetadata)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "invalid_work_item_state" {
		t.Fatalf("double release code = %q", model.Code(err))
	}

	// Normal repositories do not require an approved review to release.
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "quick", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch quick: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "quick", "quick-1", "docs/quick.txt", []byte("quick\n"), "add")
	quickPR, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Quick PR", SourceBranch: "quick", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest quick: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, quickPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("quick PR approval: %v", err)
	}
	quickReleased, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, quickPR.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil || quickReleased.State != "released" {
		t.Fatalf("quick PR release = %+v err=%v", quickReleased, err)
	}
}

func TestPullRequestHybridMergeTextBinaryConflictsAndResolution(t *testing.T) {
	fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	ctx := context.Background()
	binaryMain := binaryFixture(7)
	mainSeedFiles := map[string][]byte{
		"docs/shared.txt":   []byte("line1\nline2\nline3\n"),
		"docs/conflict.txt": []byte("base-1\nbase-2\nbase-3\n"),
		"docs/delete.txt":   []byte("delete me\n"),
		"parts/asm.FCStd":   binaryMain,
	}
	// Seed additional fixture files on main before branching.
	mainSeedCommit := seedFilesBatch(t, fx, owner, repo.ID, "seed-merge-main", mainSeedFiles)
	if mainSeedCommit == "" {
		t.Fatal("seed merge main failed")
	}
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch feature: %v", err)
	}
	// Diverge main: change shared line1, conflict line2, delete.txt, binary asm.
	_ = commitBranchFile(t, fx, owner, repo.ID, "main", "main-shared", "docs/shared.txt", []byte("main-line1\nline2\nline3\n"), "modify")
	_ = commitBranchFile(t, fx, owner, repo.ID, "main", "main-conflict", "docs/conflict.txt", []byte("base-1\nmain-2\nbase-3\n"), "modify")
	_ = commitBranchFile(t, fx, owner, repo.ID, "main", "main-delete", "docs/delete.txt", []byte("main-delete-content\n"), "modify")
	_ = commitBranchFile(t, fx, owner, repo.ID, "main", "main-binary", "parts/asm.FCStd", binaryFixture(8), "modify")
	mainHead := branchHead(t, fx, repo.ID, "main")
	// Diverge feature: change shared line3 and conflict line2, delete delete.txt, binary asm, add new binary.
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "feat-shared", "docs/shared.txt", []byte("line1\nline2\nfeature-line3\n"), "modify")
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "feat-conflict", "docs/conflict.txt", []byte("base-1\nfeature-2\nbase-3\n"), "modify")
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "feat-delete", "docs/delete.txt", nil, "delete")
	featureBinary := binaryFixture(9)
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "feat-binary", "parts/asm.FCStd", featureBinary, "modify")
	newBinary := binaryFixture(10)
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "feat-new-binary", "parts/new.FCStd", newBinary, "add")
	featureHead := branchHead(t, fx, repo.ID, "feature")

	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Hybrid merge PR", SourceBranch: "feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("hybrid PR approval: %v", err)
	}
	// Conflict without resolution leaves branches/PR untouched and reports deterministic conflicts.
	_, err = fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if model.Code(err) != "merge_conflict" {
		t.Fatalf("conflict release code = %q, want merge_conflict (err=%v)", model.Code(err), err)
	}
	var mergeErr *model.Error
	if !errorsAs(err, &mergeErr) {
		t.Fatalf("expected domain error, got %v", err)
	}
	rawConflicts, ok := mergeErr.Details["conflicts"]
	if !ok {
		t.Fatalf("missing conflicts details: %+v", mergeErr.Details)
	}
	conflicts, ok := rawConflicts.([]model.MergeConflict)
	if !ok || len(conflicts) != 3 {
		t.Fatalf("unexpected conflicts details: %#v", rawConflicts)
	}
	conflictByPath := map[string]model.MergeConflict{}
	for _, conflict := range conflicts {
		conflictByPath[conflict.Path] = conflict
	}
	if conflictByPath["docs/conflict.txt"].Reason != "both_modified_text" || conflictByPath["docs/conflict.txt"].Kind != "text" ||
		conflictByPath["docs/delete.txt"].Reason != "delete_modify" ||
		conflictByPath["parts/asm.FCStd"].Reason != "binary_conflict" || conflictByPath["parts/asm.FCStd"].Kind != "binary" {
		t.Fatalf("unexpected conflicts: %+v", conflicts)
	}
	if _, exists := conflictByPath["docs/shared.txt"]; exists {
		t.Fatalf("clean text merge must not conflict: %+v", conflicts)
	}
	if branchHead(t, fx, repo.ID, "main") != mainHead {
		t.Fatal("conflict release moved target branch")
	}
	if _, err := fx.service.GetBranch(ctx, owner, repo.ID, "feature"); err != nil {
		t.Fatalf("conflict release deleted source branch: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{Resolution: "both"}, apiMeta()); model.Code(err) != "invalid_resolution" {
		t.Fatalf("invalid resolution code = %q", model.Code(err))
	}

	// Explicit source resolution: conflicted paths take source; clean text merge and binary copy apply.
	released, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{Resolution: "source"}, apiMeta())
	if err != nil {
		t.Fatalf("ReleasePullRequest source resolution: %v", err)
	}
	if released.State != "released" {
		t.Fatalf("expected released PR: %+v", released)
	}
	if _, err := fx.service.GetBranch(ctx, owner, repo.ID, "feature"); model.Code(err) != "branch_not_found" {
		t.Fatalf("source branch not cleaned up: %q", model.Code(err))
	}
	mergedHead := branchHead(t, fx, repo.ID, "main")
	mergedShared, ok := repoFileContent(t, fx, repo.ID, "main", "docs/shared.txt")
	if !ok || string(mergedShared) != "main-line1\nline2\nfeature-line3\n" {
		t.Fatalf("clean 3-way merge content = %q ok=%v", string(mergedShared), ok)
	}
	mergedConflict, ok := repoFileContent(t, fx, repo.ID, "main", "docs/conflict.txt")
	if !ok || string(mergedConflict) != "base-1\nfeature-2\nbase-3\n" {
		t.Fatalf("source resolution conflict content = %q ok=%v", string(mergedConflict), ok)
	}
	if _, ok := repoFileContent(t, fx, repo.ID, "main", "docs/delete.txt"); ok {
		t.Fatal("source delete resolution should remove docs/delete.txt")
	}
	mergedAsm, ok := repoFileContent(t, fx, repo.ID, "main", "parts/asm.FCStd")
	if !ok || !bytes.Equal(mergedAsm, featureBinary) {
		t.Fatalf("binary source resolution content mismatch ok=%v len=%d", ok, len(mergedAsm))
	}
	mergedNewBinary, ok := repoFileContent(t, fx, repo.ID, "main", "parts/new.FCStd")
	if !ok || !bytes.Equal(mergedNewBinary, newBinary) {
		t.Fatalf("new binary copy content mismatch ok=%v len=%d", ok, len(mergedNewBinary))
	}
	if _, ok := repoFileContent(t, fx, repo.ID, "main", "docs/a.txt"); !ok {
		t.Fatal("main-only file was lost during merge")
	}
	repoDir := gitstore.BarePath(fx.gitRoot, repo.ID)
	for _, ancestor := range []string{mainHead, featureHead} {
		isAncestor, err := gitstore.IsAncestor(ctx, repoDir, ancestor, mergedHead)
		if err != nil || !isAncestor {
			t.Fatalf("merge commit missing ancestor %q: %v %v", ancestor, isAncestor, err)
		}
	}
	var mergedMeta string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'pr.merged' AND scope_id = ? ORDER BY id DESC LIMIT 1`, repo.ID).Scan(&mergedMeta); err != nil {
		t.Fatalf("load merge audit: %v", err)
	}
	if !strings.Contains(mergedMeta, `"conflictResolution":"source"`) || !strings.Contains(mergedMeta, `"mergeType":"three_way"`) ||
		!strings.Contains(mergedMeta, `"mergeCommitSha":"`+mergedHead+`"`) {
		t.Fatalf("unexpected merge audit: %s", mergedMeta)
	}
	// New binary object is referenced in lfs_objects after release.
	var lfsCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM lfs_objects WHERE repo_id = ? AND sha256 = ?`, repo.ID, digestBytes(newBinary)).Scan(&lfsCount); err != nil || lfsCount != 1 {
		t.Fatalf("merged binary lfs row count=%d err=%v", lfsCount, err)
	}

	// Clean three-way merge without conflicts and target-resolution on binary conflict.
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "clean", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch clean: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "main", "main-clean-shared", "docs/shared.txt", []byte("main2-line1\nline2\nfeature-line3\n"), "modify")
	_ = commitBranchFile(t, fx, owner, repo.ID, "clean", "clean-shared", "docs/shared.txt", []byte("main-line1\nline2\nclean-line3\n"), "modify")
	_ = commitBranchFile(t, fx, owner, repo.ID, "clean", "clean-binary", "parts/asm.FCStd", binaryFixture(11), "modify")
	cleanPR, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "Clean PR", SourceBranch: "clean", TargetBranch: "main"}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest clean: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, cleanPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("clean PR approval: %v", err)
	}
	cleanReleased, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, cleanPR.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil || cleanReleased.State != "released" {
		t.Fatalf("clean PR release = %+v err=%v", cleanReleased, err)
	}
	cleanMerged, ok := repoFileContent(t, fx, repo.ID, "main", "docs/shared.txt")
	if !ok || string(cleanMerged) != "main2-line1\nline2\nclean-line3\n" {
		t.Fatalf("clean merge content = %q ok=%v", string(cleanMerged), ok)
	}
	cleanBinary, ok := repoFileContent(t, fx, repo.ID, "main", "parts/asm.FCStd")
	if !ok || !bytes.Equal(cleanBinary, binaryFixture(11)) {
		t.Fatalf("clean binary copy mismatch ok=%v len=%d", ok, len(cleanBinary))
	}
	// Target resolution on divergent binary conflict.
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "binary-conflict", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch binary-conflict: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "main", "main-binary-diverge", "parts/asm.FCStd", binaryFixture(12), "modify")
	_ = commitBranchFile(t, fx, owner, repo.ID, "binary-conflict", "branch-binary-diverge", "parts/asm.FCStd", binaryFixture(13), "modify")
	bcPR, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "Binary conflict PR", SourceBranch: "binary-conflict", TargetBranch: "main"}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest binary conflict: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, bcPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("binary conflict PR approval: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, bcPR.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "merge_conflict" {
		t.Fatalf("binary conflict code = %q", model.Code(err))
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, bcPR.Number, service.ReleasePullRequestInput{Resolution: "target"}, apiMeta()); err != nil {
		t.Fatalf("binary target resolution release: %v", err)
	}
	targetBinary, ok := repoFileContent(t, fx, repo.ID, "main", "parts/asm.FCStd")
	if !ok || !bytes.Equal(targetBinary, binaryFixture(12)) {
		t.Fatalf("target resolution binary mismatch ok=%v", ok)
	}
}

func TestPullRequestConfigRepoGatingReviewsAndPolicyRecompile(t *testing.T) {
	fx, owner, alice, bob, carol, dave, project, repo, _ := prFixture(t)
	ctx := context.Background()
	_ = repo
	configRepoID := project.ConfigRepoID
	initialCompiled, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy initial: %v", err)
	}
	// Direct default-branch config check-in is rejected after bootstrap.
	if _, err := fx.service.Checkin(ctx, owner, configRepoID, service.CheckinInput{
		BaseCommitSHA: initialCompiled.ConfigCommitSHA, IdempotencyKey: "config-direct",
		Changes: []model.CheckinChange{{Path: "policies/lock.yaml", Action: "modify", SHA256: digestBytes([]byte("x"))}},
	}, apiMeta()); model.Code(err) != "config_repo_pr_required" {
		t.Fatalf("direct config checkin code = %q, want config_repo_pr_required", model.Code(err))
	}
	// Non-policy-admin members cannot create config branches or PRs.
	if _, err := fx.service.CreateBranch(ctx, alice, configRepoID, service.CreateBranchInput{Name: "alice-cfg"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice config branch code = %q", model.Code(err))
	}
	if _, err := fx.service.CreatePullRequest(ctx, alice, configRepoID, service.CreatePullRequestInput{
		Title: "x", SourceBranch: "alice-cfg", TargetBranch: "main",
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice config PR code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateBranch(ctx, owner, configRepoID, service.CreateBranchInput{Name: "cfg-ok", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("owner config branch: %v", err)
	}
	defaultFiles, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("default template files: %v", err)
	}
	validLock := strings.Replace(string(defaultFiles["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
	if validLock == string(defaultFiles["policies/lock.yaml"]) {
		t.Fatal("failed to change lock policy lease")
	}
	cfgCommit := commitBranchFile(t, fx, owner, configRepoID, "cfg-ok", "cfg-ok-commit", "policies/lock.yaml", []byte(validLock), "modify")
	// Branch commit alone does not change active compiled policy.
	beforeRelease, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil || beforeRelease.ConfigCommitSHA != initialCompiled.ConfigCommitSHA {
		t.Fatalf("branch commit changed compiled policy: %+v err=%v", beforeRelease, err)
	}
	// Config PR target must be the default branch.
	if _, err := fx.service.CreateBranch(ctx, owner, configRepoID, service.CreateBranchInput{Name: "cfg-target", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch cfg-target: %v", err)
	}
	if _, err := fx.service.CreatePullRequest(ctx, owner, configRepoID, service.CreatePullRequestInput{
		Title: "bad target", SourceBranch: "cfg-ok", TargetBranch: "cfg-target",
	}, apiMeta()); model.Code(err) != "invalid_pull_request" {
		t.Fatalf("config non-default target code = %q", model.Code(err))
	}
	pr, err := fx.service.CreatePullRequest(ctx, owner, configRepoID, service.CreatePullRequestInput{
		Title: "Config policy update", SourceBranch: "cfg-ok", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest config: %v", err)
	}
	// Reviews on config PR require policy:admin in addition to repo:approve.
	if _, err := fx.service.AddPullRequestReview(ctx, carol, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("carol config review code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.AddPullRequestReview(ctx, alice, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice config review code = %q, want forbidden", model.Code(err))
	}
	// Release without approved review is rejected for config PRs.
	if _, err := fx.service.ReleasePullRequest(ctx, owner, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
		t.Fatalf("config release without approval code = %q, want approval_required", model.Code(err))
	}
	if _, err := fx.service.ReleasePullRequest(ctx, carol, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("carol config release code = %q, want forbidden", model.Code(err))
	}
	commented, err := fx.service.AddPullRequestReview(ctx, owner, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "commented"}, apiMeta())
	if err != nil || commented.Status != "commented" {
		t.Fatalf("owner config commented review = %+v err=%v", commented, err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
		t.Fatalf("config release with commented-only review code = %q", model.Code(err))
	}
	if _, err := fx.service.AddPullRequestReview(ctx, owner, configRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("owner config approved review: %v", err)
	}
	released, err := fx.service.ReleasePullRequest(ctx, owner, configRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil || released.State != "released" {
		t.Fatalf("config PR release = %+v err=%v", released, err)
	}
	if _, err := fx.service.GetBranch(ctx, owner, configRepoID, "cfg-ok"); model.Code(err) != "branch_not_found" {
		t.Fatalf("config source branch not cleaned up: %q", model.Code(err))
	}
	configMain := branchHead(t, fx, configRepoID, "main")
	if configMain != cfgCommit {
		t.Fatalf("config main head = %q, want fast-forward %q", configMain, cfgCommit)
	}
	compiled, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy after release: %v", err)
	}
	if compiled.ConfigCommitSHA != configMain || !strings.Contains(string(compiled.PolicyBlob), `"lease_hours":12`) {
		t.Fatalf("compiled policy not recompiled: %s", string(compiled.PolicyBlob))
	}
	loadedProject, err := fx.service.GetProject(ctx, owner, project.Slug)
	if err != nil || loadedProject.DegradedPolicy {
		t.Fatalf("project should be healthy after valid config PR: %+v err=%v", loadedProject, err)
	}

	// Invalid config PR merges Git change but preserves last working policy and marks degraded.
	if _, err := fx.service.CreateBranch(ctx, owner, configRepoID, service.CreateBranchInput{Name: "cfg-invalid", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch cfg-invalid: %v", err)
	}
	invalidLock := strings.Replace(validLock, "lease_hours: 12", "lease_hours: 0", 1)
	invalidCommit := commitBranchFile(t, fx, owner, configRepoID, "cfg-invalid", "cfg-invalid-commit", "policies/lock.yaml", []byte(invalidLock), "modify")
	invalidPR, err := fx.service.CreatePullRequest(ctx, owner, configRepoID, service.CreatePullRequestInput{
		Title: "Invalid config", SourceBranch: "cfg-invalid", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest invalid config: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, owner, configRepoID, invalidPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("invalid config review: %v", err)
	}
	invalidReleased, err := fx.service.ReleasePullRequest(ctx, owner, configRepoID, invalidPR.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil || invalidReleased.State != "released" {
		t.Fatalf("invalid config PR should release with degraded policy: %+v err=%v", invalidReleased, err)
	}
	mainAfterInvalid := branchHead(t, fx, configRepoID, "main")
	if mainAfterInvalid != invalidCommit {
		t.Fatalf("config main head after invalid = %q, want %q", mainAfterInvalid, invalidCommit)
	}
	degradedProject, err := fx.service.GetProject(ctx, owner, project.Slug)
	if err != nil || !degradedProject.DegradedPolicy {
		t.Fatalf("project must be degraded after invalid config PR: %+v err=%v", degradedProject, err)
	}
	kept, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil || kept.ConfigCommitSHA != configMain || !bytes.Equal(kept.PolicyBlob, compiled.PolicyBlob) {
		t.Fatalf("last working policy must remain active after invalid config PR: %+v err=%v", kept, err)
	}
	var failureAudit string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'policy_compile_failed' AND scope_id = ? ORDER BY id DESC LIMIT 1`, project.ID,
	).Scan(&failureAudit); err != nil {
		t.Fatalf("load config failure audit: %v", err)
	}
	if !strings.Contains(failureAudit, `"configCommitSha":"`+invalidCommit+`"`) || !strings.Contains(failureAudit, `"lease_hours"`) {
		t.Fatalf("unexpected config failure audit: %s", failureAudit)
	}
	// Bob (product-team) can read config? repo member read; dave outsider cannot list PRs.
	if _, err := fx.service.ListPullRequests(ctx, bob, configRepoID, ""); err != nil {
		t.Fatalf("bob list config PRs: %v", err)
	}
	if _, err := fx.service.ListPullRequests(ctx, dave, configRepoID, ""); model.Code(err) != "forbidden" {
		t.Fatalf("dave config PR list code = %q", model.Code(err))
	}
}
