package service_test

import (
	"context"
	"strings"
	"testing"
	"time"

	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func dynamicNotificationRulesConfig() []byte {
	return []byte(`apiVersion: parametron.pdm/v1
kind: NotificationRules
debounce_seconds: 0
rules:
  - name: pr-author-updates
    events:
      - pr.changes_requested
      - pr.review_requested
      - pr.approved
      - pr.merged
    recipients:
      - role: pr_author
  - name: pr-reviewer-updates
    events:
      - pr.changes_requested
      - pr.review_requested
      - pr.approved
      - pr.merged
    recipients:
      - role: reviewers
  - name: actor-static
    events:
      - issue.opened
    recipients:
      - user: alice
      - team: managers
`)
}

func TestDynamicPRRecipientRolesActorExclusionAndFourPRNotifications(t *testing.T) {
	fx, owner, alice, bob, carol, dave, project, repo, _ := prFixture(t)
	ctx := context.Background()
	defaultFiles, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	teamsYAML := string(defaultFiles["rbac/teams.yaml"]) +
		"  - slug: participating-reviewers\n    name: Participating Reviewers\n    description: Reviewers participating in PRs\n    role: manager\n"
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "rbac/teams.yaml", []byte(teamsYAML), "dynamic-roles-team")
	assignTeamMembers(t, fx, owner, "work", "participating-reviewers", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "notifications/rules.yaml", dynamicNotificationRulesConfig(), "dynamic-roles-rules")

	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "notify-roles", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "notify-roles", "notify-roles-seed", "docs/notify-roles.txt", []byte("v1\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, alice, repo.ID, service.CreatePullRequestInput{
		Title: "Notify roles PR", SourceBranch: "notify-roles", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	// Bob participates as a reviewer even though he is not in the configured
	// approval team (managers -> carol).
	if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{
		Status: "commented", Body: "looking at this",
	}, apiMeta()); err != nil {
		t.Fatalf("bob comment: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM notification_outbox`); err != nil {
		t.Fatalf("clear outbox: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM notifications`); err != nil {
		t.Fatalf("clear notifications: %v", err)
	}
	t0 := time.Now().UTC()
	dispatchAll := func(now time.Time) service.DispatchNotificationsResult {
		t.Helper()
		res, err := fx.service.DispatchNotifications(ctx, now, 500)
		if err != nil {
			t.Fatalf("DispatchNotifications: %v", err)
		}
		return res
	}
	countFor := func(userID int64, eventType string) int {
		t.Helper()
		var count int
		if err := fx.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM notifications WHERE recipient_user_id = ? AND event_type = ?`, userID, eventType,
		).Scan(&count); err != nil {
			t.Fatalf("query notification %s user %d: %v", eventType, userID, err)
		}
		return count
	}
	assertCount := func(label string, got, want int) {
		t.Helper()
		if got != want {
			t.Fatalf("%s = %d, want %d", label, got, want)
		}
	}

	// 1. changes_requested: author notified via pr_author, approval-team
	// reviewer notified via reviewers, actor bob excluded even though he is a
	// participating reviewer.
	if _, err := fx.service.AddPullRequestReview(ctx, bob, repo.ID, pr.Number, service.AddPullRequestReviewInput{
		Status: "changes_requested", Body: "please revise",
	}, apiMeta()); err != nil {
		t.Fatalf("bob changes_requested: %v", err)
	}
	dispatchAll(t0.Add(time.Hour))
	assertCount("alice changes_requested", countFor(alice.ID, "pr.changes_requested"), 1)
	assertCount("carol changes_requested", countFor(carol.ID, "pr.changes_requested"), 1)
	assertCount("bob own changes_requested excluded", countFor(bob.ID, "pr.changes_requested"), 0)

	// 2. review_requested (ask again): author alice is actor and excluded;
	// approval-team carol and participating reviewer bob are notified.
	_ = commitBranchFile(t, fx, owner, repo.ID, "notify-roles", "notify-roles-v2", "docs/notify-roles-2.txt", []byte("v2\n"), "add")
	if _, err := fx.service.RequestPullRequestReview(ctx, alice, repo.ID, pr.Number, apiMeta()); err != nil {
		t.Fatalf("RequestPullRequestReview: %v", err)
	}
	dispatchAll(t0.Add(2 * time.Hour))
	assertCount("alice own review_requested excluded", countFor(alice.ID, "pr.review_requested"), 0)
	assertCount("carol review_requested", countFor(carol.ID, "pr.review_requested"), 1)
	assertCount("bob review_requested", countFor(bob.ID, "pr.review_requested"), 1)

	// 3. approved: author alice notified; actor carol excluded for herself;
	// participating reviewer bob notified.
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{
		Status: "approved",
	}, apiMeta()); err != nil {
		t.Fatalf("carol approved: %v", err)
	}
	dispatchAll(t0.Add(3 * time.Hour))
	assertCount("alice approved", countFor(alice.ID, "pr.approved"), 1)
	assertCount("carol own approved excluded", countFor(carol.ID, "pr.approved"), 0)
	assertCount("bob approved", countFor(bob.ID, "pr.approved"), 1)

	// 4. merged: author alice and reviewers carol/bob notified; actor owner is
	// not a recipient anyway, and never notified.
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("ReleasePullRequest: %v", err)
	}
	dispatchAll(t0.Add(4 * time.Hour))
	assertCount("alice merged", countFor(alice.ID, "pr.merged"), 1)
	assertCount("carol merged", countFor(carol.ID, "pr.merged"), 1)
	assertCount("bob merged", countFor(bob.ID, "pr.merged"), 1)
	assertCount("dave outsider filtered", countFor(dave.ID, "pr.merged"), 0)

	// Explicit user/team recipients also never notify the event actor.
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: alice.ID,
		EventType: "issue.opened", TargetType: "work_item", TargetID: "99", WorkItemNumber: 99,
		Summary: "actor exclusion check",
	}, t0.Add(5*time.Hour)); err != nil {
		t.Fatalf("enqueue actor exclusion event: %v", err)
	}
	dispatchAll(t0.Add(6 * time.Hour))
	assertCount("alice own issue.opened excluded", countFor(alice.ID, "issue.opened"), 0)
	assertCount("carol issue.opened", countFor(carol.ID, "issue.opened"), 1)
}

func TestNotificationRecipientValidationThroughServicePolicyUpdate(t *testing.T) {
	fx, owner, _, _, _, _, _, _, _ := prFixture(t)
	ctx := context.Background()
	defaultFiles, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	// A valid dynamic role configuration is accepted by project policy validation.
	snapshot := make(map[string]string, len(defaultFiles))
	for path, content := range defaultFiles {
		snapshot[path] = string(content)
	}
	if result, err := fx.service.ValidateProjectPolicy(ctx, owner, "work", snapshot); err != nil {
		t.Fatalf("ValidateProjectPolicy valid roles: %v", err)
	} else if !result.Valid {
		t.Fatalf("valid dynamic roles rejected: %+v", result.Diagnostics)
	}
	invalid := strings.Replace(string(defaultFiles["notifications/rules.yaml"]), "- role: reviewers", "- role: owner_team", 1)
	snapshot["notifications/rules.yaml"] = invalid
	result, err := fx.service.ValidateProjectPolicy(ctx, owner, "work", snapshot)
	if err != nil {
		t.Fatalf("ValidateProjectPolicy invalid role: %v", err)
	}
	if result.Valid || len(result.Diagnostics) == 0 || result.Diagnostics[0].File != "notifications/rules.yaml" {
		t.Fatalf("invalid dynamic role accepted: %+v", result)
	}
}
