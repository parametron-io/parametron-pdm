package service_test

import (
	"context"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func TestRequestReviewDismissesOldChangesRequestedAndKeepsHistory(t *testing.T) {
	fx, owner, _, bob, carol, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID, bob.ID}})
	pr := openFeaturePR(t, fx, owner, repo.ID, "req-old", "req-old-owner", "docs/req-old-1.txt", []byte("old\n"))
	review, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested", Body: "old commit issue"}, apiMeta())
	if err != nil {
		t.Fatalf("carol changes_requested: %v", err)
	}
	// Also record an approval on the old head to verify ask_again stays effective.
	if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("bob old approval: %v", err)
	}
	newHead := commitBranchFile(t, fx, owner, repo.ID, "req-old", "req-old-owner-2", "docs/req-old-2.txt", []byte("new\n"), "add")
	result, err := fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta())
	if err != nil {
		t.Fatalf("RequestPullRequestReview: %v", err)
	}
	if result.DismissedCount != 1 || len(result.DismissedReviewIDs) != 1 || result.DismissedReviewIDs[0] != review.ID ||
		result.SourceHead != newHead || result.RequestedBy != owner.ID || result.PullRequestNumber != pr.Number {
		t.Fatalf("review request result = %+v", result)
	}
	if len(result.RemainingCurrentHeadReviewIDs) != 0 {
		t.Fatalf("unexpected remaining current-head reviews: %+v", result.RemainingCurrentHeadReviewIDs)
	}
	reviews, err := fx.service.ListPullRequestReviews(ctx, owner, repo.ID, pr.Number)
	if err != nil || len(reviews) != 2 || reviews[0].ID != review.ID || reviews[0].Status != "changes_requested" || reviews[0].CommitSHA != pr.HeadSHA {
		t.Fatalf("historical reviews changed: %+v err=%v", reviews, err)
	}
	var auditMeta string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'pr.review_requested' AND scope_id = ? ORDER BY id DESC LIMIT 1`, repo.ID,
	).Scan(&auditMeta); err != nil {
		t.Fatalf("load pr.review_requested audit: %v", err)
	}
	if !strings.Contains(auditMeta, `"sourceHead":"`+newHead+`"`) || !strings.Contains(auditMeta, `"dismissedCount":1`) {
		t.Fatalf("unexpected review request audit: %s", auditMeta)
	}
	// The old changes-requested blocker is cleared, but the old approval is still
	// stale under ask_again=true; approval requirements remain unchanged.
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
		t.Fatalf("release after request review code = %q, want approval_required", model.Code(err))
	}
	if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("bob new approval: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release after current head approval: %v", err)
	}
}

func TestRequestReviewRequiresNewCommitAndOnlyClearsOldRequests(t *testing.T) {
	fx, owner, _, bob, carol, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID, bob.ID}})
	pr := openFeaturePR(t, fx, owner, repo.ID, "req-current", "req-current-owner", "docs/req-current-1.txt", []byte("one\n"))
	carolOld, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta())
	if err != nil {
		t.Fatalf("carol changes_requested: %v", err)
	}
	_, err = fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta())
	if model.Code(err) != "new_commit_required" {
		t.Fatalf("request without new commit code = %q, want new_commit_required", model.Code(err))
	}
	var domainErr *model.Error
	if !errorsAs(err, &domainErr) || domainErr.Details["sourceHead"] != pr.HeadSHA {
		t.Fatalf("new_commit_required details = %+v", domainErr)
	}
	var requestCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_item_review_requests WHERE work_item_id = ?`, pr.ID).Scan(&requestCount); err != nil || requestCount != 0 {
		t.Fatalf("rejected request created %d request rows err=%v", requestCount, err)
	}
	newHead := commitBranchFile(t, fx, owner, repo.ID, "req-current", "req-current-owner-2", "docs/req-current-2.txt", []byte("two\n"), "add")
	bobCurrent, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta())
	if err != nil {
		t.Fatalf("bob current changes_requested: %v", err)
	}
	result, err := fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta())
	if err != nil {
		t.Fatalf("mixed request review: %v", err)
	}
	if result.SourceHead != newHead || result.DismissedCount != 1 || result.DismissedReviewIDs[0] != carolOld.ID ||
		len(result.RemainingCurrentHeadReviewIDs) != 1 || result.RemainingCurrentHeadReviewIDs[0] != bobCurrent.ID {
		t.Fatalf("mixed request result = %+v", result)
	}
	_, err = fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if model.Code(err) != "changes_requested_blocked" {
		t.Fatalf("release with current-head blocker code = %q, want changes_requested_blocked", model.Code(err))
	}
	if !errorsAs(err, &domainErr) {
		t.Fatalf("expected domain error")
	}
	blockers, _ := domainErr.Details["blockers"].([]map[string]any)
	if len(blockers) != 1 || blockers[0]["reviewerId"] != bob.ID {
		t.Fatalf("remaining blockers = %#v", domainErr.Details["blockers"])
	}
	// A new changes_requested after the request-review call blocks again. With
	// an existing request for the same head and no new dismissable old review,
	// the call returns the existing marker without creating another row.
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
		t.Fatalf("carol new changes_requested: %v", err)
	}
	repeated, err := fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta())
	if err != nil || repeated.ID != result.ID {
		t.Fatalf("repeated same-head request = %+v err=%v, want existing id %d", repeated, err, result.ID)
	}
	var repeatedCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_item_review_requests WHERE work_item_id = ?`, pr.ID).Scan(&repeatedCount); err != nil || repeatedCount != 1 {
		t.Fatalf("repeated same-head request count=%d err=%v, want 1", repeatedCount, err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "changes_requested_blocked" {
		t.Fatalf("release after new changes_requested code = %q, want changes_requested_blocked", model.Code(err))
	}
}

func TestRequestReviewAuthorizationStateAndAccess(t *testing.T) {
	t.Run("non-author forbidden", func(t *testing.T) {
		fx, owner, alice, bob, _, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "req-auth", "req-auth-owner", "docs/req-auth.txt", []byte("auth\n"))
		if _, err := fx.service.RequestPullRequestReview(ctx, bob, repo.ID, pr.Number, apiMeta()); model.Code(err) != "forbidden" {
			t.Fatalf("non-author request code = %q, want forbidden", model.Code(err))
		}
		_ = alice
	})

	t.Run("closed PR invalid state", func(t *testing.T) {
		fx, owner, _, _, _, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "req-closed", "req-closed-owner", "docs/req-closed.txt", []byte("closed\n"))
		closed := "closed"
		if _, err := fx.service.PatchWorkItem(ctx, owner, repo.ID, pr.Number, service.PatchWorkItemInput{State: &closed}, apiMeta()); err != nil {
			t.Fatalf("close PR: %v", err)
		}
		if _, err := fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta()); model.Code(err) != "invalid_work_item_state" {
			t.Fatalf("closed PR request code = %q, want invalid_work_item_state", model.Code(err))
		}
	})

	t.Run("lost repo access forbidden", func(t *testing.T) {
		fx, owner, alice, _, _, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "alice-branch", StartPoint: "main"}, apiMeta()); err != nil {
			t.Fatalf("CreateBranch: %v", err)
		}
		_ = commitBranchFile(t, fx, alice, repo.ID, "alice-branch", "alice-branch-1", "docs/alice-branch.txt", []byte("alice\n"), "add")
		pr, err := fx.service.CreatePullRequest(ctx, alice, repo.ID, service.CreatePullRequestInput{
			Title: "Alice PR", SourceBranch: "alice-branch", TargetBranch: "main",
		}, apiMeta())
		if err != nil {
			t.Fatalf("CreatePullRequest alice: %v", err)
		}
		assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{})
		if _, err := fx.service.RequestPullRequestReview(ctx, alice, repo.ID, pr.Number, apiMeta()); model.Code(err) != "forbidden" {
			t.Fatalf("author without repo access request code = %q, want forbidden", model.Code(err))
		}
	})

	t.Run("disabled author forbidden", func(t *testing.T) {
		fx, owner, _, _, _, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "req-disabled", "req-disabled-owner", "docs/req-disabled.txt", []byte("disabled\n"))
		if _, err := fx.service.SetUserDisabled(ctx, fx.user, owner.ID, true, apiMeta()); err != nil {
			t.Fatalf("SetUserDisabled owner: %v", err)
		}
		if _, err := fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta()); model.Code(err) != "forbidden" {
			t.Fatalf("disabled author request code = %q, want forbidden", model.Code(err))
		}
	})
}

func TestRequestReviewRequiresWorkItemsWriteAndIdempotentSameHead(t *testing.T) {
	t.Run("archived repo rejected without request record", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "req-archived", "req-archived-owner", "docs/req-archived.txt", []byte("archived\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("carol changes_requested: %v", err)
		}
		_ = commitBranchFile(t, fx, owner, repo.ID, "req-archived", "req-archived-owner-2", "docs/req-archived-2.txt", []byte("new\n"), "add")
		if _, err := fx.service.ArchiveRepository(ctx, owner, "work", "part-x", apiMeta()); err != nil {
			t.Fatalf("ArchiveRepository: %v", err)
		}
		if _, err := fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta()); model.Code(err) != "repository_archived" {
			t.Fatalf("archived repo request code = %q, want repository_archived", model.Code(err))
		}
		var requests, audits int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_item_review_requests WHERE work_item_id = ?`, pr.ID).Scan(&requests); err != nil || requests != 0 {
			t.Fatalf("archived repo request rows=%d err=%v, want 0", requests, err)
		}
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'pr.review_requested' AND scope_id = ?`, repo.ID).Scan(&audits); err != nil || audits != 0 {
			t.Fatalf("archived repo request audits=%d err=%v, want 0", audits, err)
		}
	})

	t.Run("read-only role owner cannot clear blocker", func(t *testing.T) {
		fx, owner, alice, _, carol, _, project, repo, _ := prFixture(t)
		ctx := context.Background()
		if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "alice-readonly", StartPoint: "main"}, apiMeta()); err != nil {
			t.Fatalf("CreateBranch: %v", err)
		}
		_ = commitBranchFile(t, fx, alice, repo.ID, "alice-readonly", "alice-readonly-1", "docs/ar-1.txt", []byte("one\n"), "add")
		pr, err := fx.service.CreatePullRequest(ctx, alice, repo.ID, service.CreatePullRequestInput{
			Title: "Alice PR", SourceBranch: "alice-readonly", TargetBranch: "main",
		}, apiMeta())
		if err != nil {
			t.Fatalf("CreatePullRequest alice: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("carol changes_requested: %v", err)
		}
		_ = commitBranchFile(t, fx, alice, repo.ID, "alice-readonly", "alice-readonly-2", "docs/ar-2.txt", []byte("two\n"), "add")
		files, _ := policypkg.DefaultTemplateFiles()
		roles := string(files["rbac/roles.yaml"])
		updated := strings.Replace(roles,
			"  mechanical:\n    permissions:\n      - repo:read\n      - repo:checkout\n      - repo:checkin\n      - work-items:read\n      - work-items:write\n",
			"  mechanical:\n    permissions:\n      - repo:read\n      - repo:checkout\n      - repo:checkin\n      - work-items:read\n", 1)
		if updated == roles {
			t.Fatal("failed to remove mechanical work-items:write")
		}
		updateConfigFile(t, fx, owner, project.ConfigRepoID, "rbac/roles.yaml", []byte(updated), "mechanical-read-only")
		if _, err := fx.service.RequestPullRequestReview(ctx, alice, repo.ID, pr.Number, apiMeta()); model.Code(err) != "forbidden" {
			t.Fatalf("read-only author request code = %q, want forbidden", model.Code(err))
		}
		var requests int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_item_review_requests WHERE work_item_id = ?`, pr.ID).Scan(&requests); err != nil || requests != 0 {
			t.Fatalf("read-only request rows=%d err=%v, want 0", requests, err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "changes_requested_blocked" {
			t.Fatalf("release after denied request code = %q, want changes_requested_blocked", model.Code(err))
		}
	})

	t.Run("same head returns existing marker and new head creates new record", func(t *testing.T) {
		fx, owner, _, bob, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID, bob.ID}})
		pr := openFeaturePR(t, fx, owner, repo.ID, "req-idem", "req-idem-owner", "docs/ri-1.txt", []byte("one\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("carol changes_requested: %v", err)
		}
		head2 := commitBranchFile(t, fx, owner, repo.ID, "req-idem", "req-idem-owner-2", "docs/ri-2.txt", []byte("two\n"), "add")
		first, err := fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta())
		if err != nil || first.DismissedCount != 1 {
			t.Fatalf("first request = %+v err=%v", first, err)
		}
		second, err := fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta())
		if err != nil || second.ID != first.ID || second.DismissedCount != 1 || second.SourceHead != head2 {
			t.Fatalf("second same-head request = %+v err=%v, want existing %+v", second, err, first)
		}
		var requestRows, auditRows int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_item_review_requests WHERE work_item_id = ?`, pr.ID).Scan(&requestRows); err != nil || requestRows != 1 {
			t.Fatalf("same-head request rows=%d err=%v, want 1", requestRows, err)
		}
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'pr.review_requested' AND scope_id = ?`, repo.ID).Scan(&auditRows); err != nil || auditRows != 1 {
			t.Fatalf("same-head request audits=%d err=%v, want 1", auditRows, err)
		}
		// New commit creates a new marker even with no dismissals.
		head3 := commitBranchFile(t, fx, owner, repo.ID, "req-idem", "req-idem-owner-3", "docs/ri-3.txt", []byte("three\n"), "add")
		third, err := fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta())
		if err != nil || third.ID == first.ID || third.SourceHead != head3 || third.DismissedCount != 0 {
			t.Fatalf("new-head request = %+v err=%v", third, err)
		}
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_item_review_requests WHERE work_item_id = ?`, pr.ID).Scan(&requestRows); err != nil || requestRows != 2 {
			t.Fatalf("new-head request rows=%d err=%v, want 2", requestRows, err)
		}
		// A newly appearing old-commit changes_requested on the same head creates
		// another marker; a follow-up same-head call reuses it.
		if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested", CommitSHA: pr.HeadSHA}, apiMeta()); err != nil {
			t.Fatalf("bob old commit changes_requested: %v", err)
		}
		fourth, err := fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta())
		if err != nil || fourth.ID == third.ID || fourth.DismissedCount != 1 || fourth.SourceHead != head3 {
			t.Fatalf("new dismissable request = %+v err=%v", fourth, err)
		}
		fifth, err := fx.service.RequestPullRequestReview(ctx, owner, repo.ID, pr.Number, apiMeta())
		if err != nil || fifth.ID != fourth.ID {
			t.Fatalf("repeat after new dismissal = %+v err=%v, want existing id %d", fifth, err, fourth.ID)
		}
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM work_item_review_requests WHERE work_item_id = ?`, pr.ID).Scan(&requestRows); err != nil || requestRows != 3 {
			t.Fatalf("final request rows=%d err=%v, want 3", requestRows, err)
		}
	})
}

func TestRequestReviewConfigRepoAndPolicyAdminRequirement(t *testing.T) {
	t.Run("config repo clears old changes_requested", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		bob := rbacUser(t, fx, "bob")
		project := ownedProject(t, fx, owner, "reqcfg", "private")
		enablePolicyAdminManagersTeam(t, fx, owner, project)
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
		ctx := context.Background()
		files, _ := policypkg.DefaultTemplateFiles()
		lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		lock48 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 48", 1)
		pr, branch := createConfigPullRequest(t, fx, owner, project, "req-cfg", "req-cfg-1", lock12)
		oldReview, err := fx.service.AddPullRequestReview(ctx, bob, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta())
		if err != nil {
			t.Fatalf("bob config changes_requested: %v", err)
		}
		newHead := commitBranchFile(t, fx, owner, project.ConfigRepoID, branch, "req-cfg-owner-2", "policies/lock.yaml", []byte(lock48), "modify")
		result, err := fx.service.RequestPullRequestReview(ctx, owner, project.ConfigRepoID, pr.Number, apiMeta())
		if err != nil {
			t.Fatalf("config RequestPullRequestReview: %v", err)
		}
		if result.DismissedCount != 1 || result.DismissedReviewIDs[0] != oldReview.ID || result.SourceHead != newHead {
			t.Fatalf("config request result = %+v", result)
		}
		// Approval rule is unchanged: config PR still needs current-head policy-admin approval.
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
			t.Fatalf("config release after request review code = %q, want approval_required", model.Code(err))
		}
		if _, err := fx.service.AddPullRequestReview(ctx, bob, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("bob config approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("config release after approval: %v", err)
		}
	})

	t.Run("config requester losing policy admin no longer blocks", func(t *testing.T) {
		fx := newFixture(t)
		owner := rbacUser(t, fx, "owner")
		bob := rbacUser(t, fx, "bob")
		project := ownedProject(t, fx, owner, "reqcfgpa", "private")
		ctx := context.Background()
		files, _ := policypkg.DefaultTemplateFiles()
		teams := string(files["rbac/teams.yaml"])
		teams = strings.Replace(teams, "    role: manager\n", "    role: policy_admin\n", 1)
		if !strings.Contains(teams, "role: policy_admin") {
			t.Fatal("failed to map managers team to policy_admin")
		}
		teams += "  - slug: reviewers\n    name: Reviewers\n    description: Other approvers\n    role: manager\n"
		updateConfigFile(t, fx, owner, project.ConfigRepoID, "rbac/teams.yaml", []byte(teams), "req-cfg-reviewers-team")
		assignTeamMembers(t, fx, owner, project.Slug, "reviewers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
		lock12 := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 12", 1)
		pr, _ := createConfigPullRequest(t, fx, owner, project, "req-cfg-pa", "req-cfg-pa", lock12)
		if _, err := fx.service.AddPullRequestReview(ctx, bob, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "changes_requested"}, apiMeta()); err != nil {
			t.Fatalf("bob config changes_requested: %v", err)
		}
		// Bob loses policy:admin (leaves managers) but keeps repo:approve (reviewers role manager).
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{})
		if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("sole policy admin self approval: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("config release should ignore requester without policy:admin: %v", err)
		}
	})
}
