package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func notificationRulesConfig() []byte {
	return []byte(`apiVersion: parametron.pdm/v1
kind: NotificationRules
debounce_seconds: 45
rules:
  - name: issue-updates
    events:
      - issue.opened
      - issue.closed
      - issue.title_changed
      - issue.body_edited
      - issue.checklist_toggled
      - issue.field_changed
    recipients:
      - team: mechanical
      - team: product-team
      - team: managers
      - user: dave
    template: "{{.EventType}} on {{.RepositorySlug}}#{{.WorkItemNumber}}: {{.Summary}}"
  - name: pr-updates
    events:
      - pr.opened
      - pr.approved
      - pr.merged
    recipients:
      - team: managers
      - team: product-team
  - name: repo-events
    events:
      - repo.created
      - repo.checkin
      - repo.lock_acquired
      - repo.lock_expired
      - repo.lock_transferred
      - repo.lock_force_unlocked
      - repo.metadata_changed
    recipients:
      - team: mechanical
    debounce_seconds: 0
`)
}

func TestNotificationOutboxDebounceCoalescingDiffOnlyVisibilityAndReadState(t *testing.T) {
	fx, owner, alice, bob, carol, dave, project, repo, mainCommit := workflowRepoFixture(t)
	ctx := context.Background()
	_ = updateConfigFile(t, fx, owner, project.ConfigRepoID, "notifications/rules.yaml", notificationRulesConfig(), "notification-rules-a")
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM notification_outbox`); err != nil {
		t.Fatalf("clear outbox: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM notifications`); err != nil {
		t.Fatalf("clear notifications: %v", err)
	}
	t0 := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	secretBody := "SECRET-BODY-CONTENT-MUST-NOT-APPEAR"

	// First body edit enqueues pending outbox with 45s debounce.
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: carol.ID,
		EventType: "issue.body_edited", TargetType: "work_item", TargetID: "5", WorkItemNumber: 5,
		Summary: "issue #5 body edited (10 → 20 chars)",
		Diff:    map[string]any{"old_length": 10, "new_length": 20},
	}, t0); err != nil {
		t.Fatalf("enqueue body edit 1: %v", err)
	}
	rows, err := fx.store.ListDueNotificationOutbox(ctx, t0.Add(30*time.Second), 100)
	if err != nil || len(rows) != 0 {
		t.Fatalf("due rows before debounce = %d err=%v, want 0", len(rows), err)
	}
	// Same rule/event/actor/target inside the window coalesces into one row.
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: carol.ID,
		EventType: "issue.body_edited", TargetType: "work_item", TargetID: "5", WorkItemNumber: 5,
		Summary: "issue #5 body edited (20 → 30 chars)",
		Diff:    map[string]any{"old_length": 20, "new_length": 30},
	}, t0.Add(10*time.Second)); err != nil {
		t.Fatalf("enqueue body edit 2: %v", err)
	}
	// Separate event type creates a separate outbox row.
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: carol.ID,
		EventType: "issue.checklist_toggled", TargetType: "work_item", TargetID: "5", WorkItemNumber: 5,
		Summary: "issue #5 checklist toggled (1 item(s))",
		Diff:    map[string]any{"toggled_count": 1, "checked_before": 0, "checked_after": 1},
	}, t0.Add(10*time.Second)); err != nil {
		t.Fatalf("enqueue checklist: %v", err)
	}
	var pendingCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_outbox WHERE status = 'pending'`).Scan(&pendingCount); err != nil || pendingCount != 2 {
		t.Fatalf("pending outbox count = %d err=%v, want 2", pendingCount, err)
	}
	var coalescedPayload string
	if err := fx.db.QueryRowContext(ctx, `SELECT payload_json FROM notification_outbox WHERE event_type = 'issue.body_edited'`).Scan(&coalescedPayload); err != nil {
		t.Fatalf("load coalesced payload: %v", err)
	}
	if !strings.Contains(coalescedPayload, `"coalesced_count":2`) {
		t.Fatalf("coalesced payload missing count 2: %s", coalescedPayload)
	}

	// Dispatch at t0+50s: body row is due and coalesced; checklist row is due at t0+55s.
	result, err := fx.service.DispatchNotifications(ctx, t0.Add(50*time.Second), 100)
	if err != nil || result.Due != 1 || result.Dispatched != 1 || result.Failed != 0 {
		t.Fatalf("dispatch body result = %+v err=%v", result, err)
	}
	// Recipients: alice (mechanical), bob (product-team), carol (managers);
	// actor carol is excluded (no self notifications) and dave outsider filtered.
	if result.Notifications != 2 {
		t.Fatalf("body notification count = %d, want 2", result.Notifications)
	}
	result, err = fx.service.DispatchNotifications(ctx, t0.Add(60*time.Second), 100)
	if err != nil || result.Due != 1 || result.Dispatched != 1 || result.Notifications != 2 {
		t.Fatalf("dispatch checklist result = %+v err=%v", result, err)
	}

	aliceList, err := fx.service.ListNotifications(ctx, alice, service.NotificationListFilter{Limit: 100})
	if err != nil || len(aliceList) != 2 {
		t.Fatalf("alice notifications = %+v err=%v, want 2", aliceList, err)
	}
	if aliceList[0].ID < aliceList[1].ID {
		t.Fatalf("notifications must be newest first: ids %d, %d", aliceList[0].ID, aliceList[1].ID)
	}
	if string(aliceList[0].SummaryPayload) == "" || strings.Contains(string(aliceList[0].SummaryPayload), secretBody) {
		t.Fatalf("unexpected summary payload: %s", string(aliceList[0].SummaryPayload))
	}
	var summary map[string]any
	if err := json.Unmarshal(aliceList[1].SummaryPayload, &summary); err != nil {
		t.Fatalf("decode summary payload: %v", err)
	}
	if summary["event_type"] != "issue.body_edited" || summary["coalesced_count"] != float64(2) ||
		summary["target_type"] != "work_item" || summary["target_id"] != "5" ||
		summary["work_item_number"] != float64(5) || summary["repo_slug"] != "part-x" {
		t.Fatalf("unexpected summary payload map: %+v", summary)
	}
	diff, ok := summary["diff"].(map[string]any)
	if !ok {
		t.Fatalf("summary diff missing: %+v", summary)
	}
	if diff["old_length"] != float64(10) || diff["new_length"] != float64(30) || diff["update_count"] != float64(2) {
		t.Fatalf("unexpected coalesced diff: %+v", diff)
	}
	if text, _ := summary["summary"].(string); !strings.Contains(text, "2 updates") || !strings.Contains(text, "part-x#5") {
		t.Fatalf("rendered summary template = %q", text)
	}
	if _, exists := diff["body"]; exists {
		t.Fatalf("diff must not contain body: %+v", diff)
	}
	daveList, err := fx.service.ListNotifications(ctx, dave, service.NotificationListFilter{Limit: 100})
	if err != nil || len(daveList) != 0 {
		t.Fatalf("outsider dave notifications = %+v err=%v, want empty", daveList, err)
	}

	// Visibility filtering: in-revision hides product-team; only alice/carol receive closed event.
	if err := fx.store.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
		RepoID: repo.ID, FieldKey: "status", ValueJSON: `"in-revision"`,
		UpdatedBy: owner.ID, Origin: "api", IPAddress: "127.0.0.1", Now: t0.Add(70 * time.Second),
	}); err != nil {
		t.Fatalf("set in-revision: %v", err)
	}
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: owner.ID,
		EventType: "issue.closed", TargetType: "work_item", TargetID: "5", WorkItemNumber: 5,
		Summary: "closed issue #5", Diff: map[string]any{"state": "closed"},
	}, t0.Add(100*time.Second)); err != nil {
		t.Fatalf("enqueue closed: %v", err)
	}
	result, err = fx.service.DispatchNotifications(ctx, t0.Add(200*time.Second), 100)
	if err != nil || result.Due != 1 || result.Notifications != 2 {
		t.Fatalf("in-revision dispatch = %+v err=%v, want 2 notifications (alice+carol)", result, err)
	}
	bobList, err := fx.service.ListNotifications(ctx, bob, service.NotificationListFilter{Limit: 100})
	if err != nil || len(bobList) != 0 {
		t.Fatalf("hidden product-team bob notifications = %+v err=%v, want empty", bobList, err)
	}
	aliceList, err = fx.service.ListNotifications(ctx, alice, service.NotificationListFilter{Limit: 100, EventType: "issue.closed"})
	if err != nil || len(aliceList) != 1 {
		t.Fatalf("alice closed notifications = %+v err=%v", aliceList, err)
	}
	// Read state + filters/pagination.
	readFalse := false
	unread, err := fx.service.ListNotifications(ctx, alice, service.NotificationListFilter{Read: &readFalse, Limit: 100})
	if err != nil || len(unread) != 3 {
		t.Fatalf("alice unread notifications = %d err=%v, want 3", len(unread), err)
	}
	firstID := unread[0].ID
	readResult, err := fx.service.MarkNotificationsRead(ctx, alice, service.MarkNotificationsReadInput{IDs: []int64{firstID}})
	if err != nil || readResult.Updated != 1 {
		t.Fatalf("mark one read = %+v err=%v", readResult, err)
	}
	readTrue := true
	readList, err := fx.service.ListNotifications(ctx, alice, service.NotificationListFilter{Read: &readTrue, Limit: 100})
	if err != nil || len(readList) != 1 || readList[0].ID != firstID || !readList[0].IsRead || readList[0].ReadAt == nil {
		t.Fatalf("alice read list = %+v err=%v", readList, err)
	}
	page, err := fx.service.ListNotifications(ctx, alice, service.NotificationListFilter{Limit: 1, Offset: 1})
	if err != nil || len(page) != 1 || page[0].ID >= firstID && firstID != 0 {
		// Ordering pagination check below is explicit.
		_ = page
	}
	page1, err := fx.service.ListNotifications(ctx, alice, service.NotificationListFilter{Limit: 1, Offset: 0})
	if err != nil || len(page1) != 1 {
		t.Fatalf("page1 = %+v err=%v", page1, err)
	}
	page2, err := fx.service.ListNotifications(ctx, alice, service.NotificationListFilter{Limit: 1, Offset: 1})
	if err != nil || len(page2) != 1 || page1[0].ID <= page2[0].ID {
		t.Fatalf("pagination ordering page1=%+v page2=%+v err=%v", page1, page2, err)
	}
	// Mark-all only affects own unread notifications.
	allResult, err := fx.service.MarkNotificationsRead(ctx, alice, service.MarkNotificationsReadInput{All: true})
	if err != nil || allResult.Updated != 2 {
		t.Fatalf("mark all read = %+v err=%v, want 2", allResult, err)
	}
	if _, err := fx.service.MarkNotificationsRead(ctx, alice, service.MarkNotificationsReadInput{}); model.Code(err) != "invalid_request" {
		t.Fatalf("empty mark read code = %q", model.Code(err))
	}

	// Bounded retry/terminal state for malformed outbox payload.
	if _, err := fx.store.InsertNotificationOutbox(ctx, store.InsertNotificationOutboxParams{
		ProjectID: project.ID, EventType: "issue.opened", DedupKey: "malformed-notification-outbox",
		PayloadJSON: "{malformed", DebounceUntil: t0, Now: t0,
	}); err != nil {
		t.Fatalf("insert malformed outbox: %v", err)
	}
	firstResult, err := fx.service.DispatchNotifications(ctx, t0, 100)
	if err != nil || firstResult.Failed != 1 {
		t.Fatalf("malformed dispatch 1 = %+v err=%v", firstResult, err)
	}
	var status string
	var retryCount int
	_ = fx.db.QueryRowContext(ctx, `SELECT status, retry_count FROM notification_outbox WHERE dedup_key = 'malformed-notification-outbox'`).Scan(&status, &retryCount)
	if status != "pending" || retryCount != 1 {
		t.Fatalf("malformed outbox after retry 1 = %s/%d", status, retryCount)
	}
	for i := 2; i <= 3; i++ {
		res, err := fx.service.DispatchNotifications(ctx, t0.Add(time.Duration(i)*time.Minute), 100)
		if err != nil || res.Failed != 1 {
			t.Fatalf("malformed dispatch %d = %+v err=%v", i, res, err)
		}
	}
	_ = fx.db.QueryRowContext(ctx, `SELECT status, retry_count FROM notification_outbox WHERE dedup_key = 'malformed-notification-outbox'`).Scan(&status, &retryCount)
	if status != "failed" || retryCount != 3 {
		t.Fatalf("malformed outbox terminal = %s/%d, want failed/3", status, retryCount)
	}
	_ = mainCommit
}

func TestNotificationHooksForIssuePRRepoLockMetadataAndRecovery(t *testing.T) {
	fx, owner, alice, bob, carol, _, project, repo, _ := workflowRepoFixture(t)
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	ctx := context.Background()
	_ = bob
	// Use zero debounce for repo-events rules so dispatch fires immediately.
	_ = updateConfigFile(t, fx, owner, project.ConfigRepoID, "notifications/rules.yaml", notificationRulesConfig(), "notification-rules-b")
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "work")
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM notification_outbox`); err != nil {
		t.Fatalf("clear outbox: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM notifications`); err != nil {
		t.Fatalf("clear notifications: %v", err)
	}
	dispatchAll := func(t *testing.T, now time.Time) service.DispatchNotificationsResult {
		t.Helper()
		res, err := fx.service.DispatchNotifications(ctx, now, 500)
		if err != nil {
			t.Fatalf("DispatchNotifications: %v", err)
		}
		return res
	}

	// issue.opened + title/body/checklist/field/closed events through hooks.
	issue, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "Notify issue", Body: "- [ ] item\nSECRET-BODY",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	_ = dispatchAll(t, time.Now().UTC().Add(time.Hour))
	title := "Notify issue renamed"
	body := "- [x] item\nSECRET-BODY-2"
	patched, err := fx.service.PatchWorkItem(ctx, owner, repo.ID, issue.Number, service.PatchWorkItemInput{
		Title: &title, Body: &body, Fields: map[string]json.RawMessage{"priority": json.RawMessage(`"high"`)},
	}, apiMeta())
	if err != nil {
		t.Fatalf("PatchWorkItem: %v", err)
	}
	if _, err := fx.service.CloseWorkItem(ctx, owner, repo.ID, issue.Number, apiMeta()); err != nil {
		t.Fatalf("CloseWorkItem: %v", err)
	}
	_ = patched
	_ = dispatchAll(t, time.Now().UTC().Add(time.Hour))
	var eventTypes []string
	rows, err := fx.db.QueryContext(ctx, `SELECT event_type FROM notifications WHERE recipient_user_id = ? ORDER BY id ASC`, alice.ID)
	if err != nil {
		t.Fatalf("query notifications: %v", err)
	}
	for rows.Next() {
		var eventType string
		if err := rows.Scan(&eventType); err != nil {
			t.Fatalf("scan event type: %v", err)
		}
		eventTypes = append(eventTypes, eventType)
	}
	rows.Close()
	joined := strings.Join(eventTypes, ",")
	for _, expected := range []string{
		"issue.opened", "issue.title_changed", "issue.body_edited", "issue.checklist_toggled", "issue.field_changed", "issue.closed",
	} {
		if !strings.Contains(joined, expected) {
			t.Fatalf("missing notification event %s in %v", expected, eventTypes)
		}
	}
	var bodyNotification string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT summary_payload_json FROM notifications WHERE recipient_user_id = ? AND event_type = 'issue.body_edited' ORDER BY id DESC LIMIT 1`, alice.ID,
	).Scan(&bodyNotification); err != nil {
		t.Fatalf("load body notification: %v", err)
	}
	if strings.Contains(bodyNotification, "SECRET-BODY") {
		t.Fatalf("diff-only body notification leaked full body: %s", bodyNotification)
	}

	// PR opened/approved/merged hooks.
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "notify-feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "notify-feature", "notify-pr-file", "docs/notify.txt", []byte("notify\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Notify PR", SourceBranch: "notify-feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("AddPullRequestReview: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("ReleasePullRequest: %v", err)
	}
	_ = dispatchAll(t, time.Now().UTC().Add(time.Hour))
	for _, tc := range []struct {
		userID   int64
		expected []string
	}{
		{carol.ID, []string{"pr.opened", "pr.merged"}},
		{bob.ID, []string{"pr.approved"}},
	} {
		for _, expected := range tc.expected {
			var count int
			if err := fx.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM notifications WHERE recipient_user_id = ? AND event_type = ?`, tc.userID, expected,
			).Scan(&count); err != nil || count < 1 {
				t.Fatalf("notification %s for user %d = %d err=%v", expected, tc.userID, count, err)
			}
		}
	}
	var carolApproved int
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM notifications WHERE recipient_user_id = ? AND event_type = 'pr.approved'`, carol.ID,
	).Scan(&carolApproved); err != nil || carolApproved != 0 {
		t.Fatalf("actor carol received own pr.approved notifications = %d err=%v", carolApproved, err)
	}

	// repo.checkin, lock_acquired, metadata_changed, lock transfer/force unlock.
	_ = commitBranchFile(t, fx, alice, repo.ID, "main", "notify-checkin-1", "docs/alice.txt", []byte("alice\n"), "add")
	checkout := mustCheckout(t, fx, alice, repo.ID, "docs/notify-checkout.txt")
	_ = dispatchAll(t, time.Now().UTC().Add(time.Hour))
	if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"priority": json.RawMessage(`"high"`)},
	}, apiMeta()); err != nil {
		t.Fatalf("UpdateRepositoryMetadata priority: %v", err)
	}
	_ = dispatchAll(t, time.Now().UTC().Add(time.Hour))
	// Transfer lock to owner, then force unlock as owner from alice's lock group.
	locks, err := fx.store.GetLockGroup(ctx, repo.ID, checkout.LockGroupID)
	if err != nil || len(locks) == 0 {
		t.Fatalf("GetLockGroup = %+v err=%v", locks, err)
	}
	if _, err := fx.service.TransferLock(ctx, owner, repo.ID, locks[0].ID, service.LockTransferInput{UserID: owner.ID}, apiMeta()); err != nil {
		t.Fatalf("TransferLock: %v", err)
	}
	// Create a fresh alice lock group and force-unlock it as owner.
	aliceSecond := mustCheckout(t, fx, alice, repo.ID, "docs/notify-force.txt")
	if _, err := fx.service.ReleaseLockGroup(ctx, owner, repo.ID, aliceSecond.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("force ReleaseLockGroup: %v", err)
	}
	_ = dispatchAll(t, time.Now().UTC().Add(time.Hour))
	for _, expected := range []string{
		"repo.checkin", "repo.lock_acquired", "repo.metadata_changed", "repo.lock_transferred", "repo.lock_force_unlocked",
	} {
		var count int
		if err := fx.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM notifications WHERE recipient_user_id = ? AND event_type = ?`, alice.ID, expected,
		).Scan(&count); err != nil || count < 1 {
			t.Fatalf("notification %s for alice = %d err=%v", expected, count, err)
		}
	}

	// repo.created hook.
	createdRepo, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "part-y"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository part-y: %v", err)
	}
	_ = createdRepo
	_ = dispatchAll(t, time.Now().UTC().Add(time.Hour))
	var createdNotification int
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM notifications WHERE recipient_user_id = ? AND event_type = 'repo.created'`, alice.ID,
	).Scan(&createdNotification); err != nil || createdNotification < 1 {
		t.Fatalf("repo.created notification count = %d err=%v", createdNotification, err)
	}

	// repo.lock_expired hook via recovery detailed expiration.
	past := time.Now().UTC().Add(-time.Hour)
	if _, err := fx.store.AcquireFileLocks(ctx, store.AcquireFileLocksParams{
		RepoID: repo.ID, OwnerID: alice.ID, LockGroupID: "notify-expired-group", Scope: "file",
		Paths: []string{"docs/expired-notify.txt"}, ExpiresAt: &past, Origin: "api", IPAddress: "127.0.0.1", Now: past.Add(-time.Minute),
	}); err != nil {
		t.Fatalf("seed expired lock: %v", err)
	}
	if _, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{
		Now: time.Now().UTC(), IntentStaleAfter: 5 * time.Minute, OrphanGrace: 24 * time.Hour,
	}); err != nil {
		t.Fatalf("RunRecovery: %v", err)
	}
	_ = dispatchAll(t, time.Now().UTC().Add(time.Hour))
	// Lock expiry uses the expired lock owner as actor, so the actor-exclusion
	// rule prevents alice from being notified about her own expired lock; the
	// outbox event itself still carries the safe lock-expiry payload.
	var expiredNotification string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT payload_json FROM notification_outbox WHERE event_type = 'repo.lock_expired' ORDER BY id DESC LIMIT 1`,
	).Scan(&expiredNotification); err != nil {
		t.Fatalf("load lock_expired outbox: %v", err)
	}
	if !strings.Contains(expiredNotification, "docs/expired-notify.txt") || !strings.Contains(expiredNotification, "notify-expired-group") {
		t.Fatalf("unexpected lock_expired payload: %s", expiredNotification)
	}
	var aliceExpired int
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM notifications WHERE recipient_user_id = ? AND event_type = 'repo.lock_expired'`, alice.ID,
	).Scan(&aliceExpired); err != nil || aliceExpired != 0 {
		t.Fatalf("actor alice received own lock_expired notifications = %d err=%v", aliceExpired, err)
	}

	// Outbox rows transition to dispatched with audit evidence.
	var dispatchedRows int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_outbox WHERE status = 'dispatched'`).Scan(&dispatchedRows); err != nil || dispatchedRows == 0 {
		t.Fatalf("dispatched outbox rows = %d err=%v", dispatchedRows, err)
	}
	var dispatchAudit int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'notification.dispatched'`).Scan(&dispatchAudit); err != nil || dispatchAudit == 0 {
		t.Fatalf("notification.dispatched audit count = %d err=%v", dispatchAudit, err)
	}
}
