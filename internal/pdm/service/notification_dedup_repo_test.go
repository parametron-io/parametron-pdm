package service_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/service"
)

func TestNotificationOutboxDedupKeyIsRepositoryScoped(t *testing.T) {
	fx, owner, _, _, _, _, _, repoA, _ := prFixture(t)
	ctx := context.Background()
	repoB, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "notif-repo-b"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM notification_outbox`); err != nil {
		t.Fatalf("clear outbox: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM notifications`); err != nil {
		t.Fatalf("clear notifications: %v", err)
	}
	t0 := time.Now().UTC()
	event := func(repoID int64, summary string) service.NotificationEvent {
		return service.NotificationEvent{
			ProjectID: repoA.ProjectID, RepoID: repoID, ActorID: owner.ID,
			EventType: "issue.opened", TargetType: "work_item", TargetID: "1", WorkItemNumber: 1,
			Summary: summary, Diff: map[string]any{"issue_type": "defect"},
		}
	}
	if err := fx.service.EnqueueNotificationEvent(ctx, event(repoA.ID, "edit-a-1"), t0); err != nil {
		t.Fatalf("enqueue A1: %v", err)
	}
	if err := fx.service.EnqueueNotificationEvent(ctx, event(repoA.ID, "edit-a-2"), t0.Add(10*time.Second)); err != nil {
		t.Fatalf("enqueue A2: %v", err)
	}
	if err := fx.service.EnqueueNotificationEvent(ctx, event(repoB.ID, "edit-b-1"), t0.Add(10*time.Second)); err != nil {
		t.Fatalf("enqueue B1: %v", err)
	}
	rows, err := fx.db.QueryContext(ctx, `SELECT dedup_key, payload_json FROM notification_outbox WHERE event_type = 'issue.opened' ORDER BY id`)
	if err != nil {
		t.Fatalf("query outbox: %v", err)
	}
	defer rows.Close()
	keys := make([]string, 0)
	coalescedByKey := map[string]int{}
	for rows.Next() {
		var key, payload string
		if err := rows.Scan(&key, &payload); err != nil {
			t.Fatalf("scan outbox: %v", err)
		}
		if !strings.Contains(key, fmt.Sprintf(":repo:%d:", repoA.ID)) && !strings.Contains(key, fmt.Sprintf(":repo:%d:", repoB.ID)) {
			t.Fatalf("dedup key missing repo id: %s", key)
		}
		keys = append(keys, key)
		var parsed struct {
			CoalescedCount int `json:"coalesced_count"`
		}
		if err := json.Unmarshal([]byte(payload), &parsed); err != nil {
			t.Fatalf("decode payload: %v", err)
		}
		coalescedByKey[key] = parsed.CoalescedCount
	}
	if len(keys) != 2 {
		t.Fatalf("outbox keys = %v, want 2 repo-scoped rows", keys)
	}
	var repoAKey string
	for _, key := range keys {
		if strings.Contains(key, fmt.Sprintf(":repo:%d:", repoA.ID)) {
			repoAKey = key
		}
	}
	if repoAKey == "" || coalescedByKey[repoAKey] != 2 {
		t.Fatalf("same-repo events did not coalesce: keys=%v counts=%v", keys, coalescedByKey)
	}
}

func TestTwoReposSamePRAndIssueNumberWithinDebounceBothNotify(t *testing.T) {
	t.Run("same PR number in two repos", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repoA, _ := prFixture(t)
		ctx := context.Background()
		repoB, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "same-pr-b"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateRepository: %v", err)
		}
		_ = seedFilesBatch(t, fx, owner, repoB.ID, "seed-same-pr-b", map[string][]byte{"docs/a.txt": []byte("alpha\n")})
		prA := openFeaturePR(t, fx, owner, repoA.ID, "same-pr-a", "same-pr-a-1", "docs/same-pr-a.txt", []byte("a\n"))
		prB := openFeaturePR(t, fx, owner, repoB.ID, "same-pr-b", "same-pr-b-1", "docs/same-pr-b.txt", []byte("b\n"))
		if prA.Number != 1 || prB.Number != 1 {
			t.Fatalf("PR numbers = %d/%d, want 1/1", prA.Number, prB.Number)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repoA.ID, prA.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve A: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repoB.ID, prB.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve B: %v", err)
		}
		if _, err := fx.db.ExecContext(ctx, `DELETE FROM notification_outbox`); err != nil {
			t.Fatalf("clear outbox: %v", err)
		}
		if _, err := fx.db.ExecContext(ctx, `DELETE FROM notifications`); err != nil {
			t.Fatalf("clear notifications: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repoA.ID, prA.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release A: %v", err)
		}
		if _, err := fx.service.ReleasePullRequest(ctx, owner, repoB.ID, prB.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
			t.Fatalf("release B: %v", err)
		}
		rows, err := fx.db.QueryContext(ctx, `SELECT dedup_key, payload_json FROM notification_outbox WHERE event_type = 'pr.merged' ORDER BY id`)
		if err != nil {
			t.Fatalf("query pr.merged outbox: %v", err)
		}
		count := 0
		for rows.Next() {
			var key, payload string
			if err := rows.Scan(&key, &payload); err != nil {
				t.Fatalf("scan outbox: %v", err)
			}
			count++
			var parsed struct {
				RepoID   int64  `json:"repo_id"`
				TargetID string `json:"target_id"`
			}
			if err := json.Unmarshal([]byte(payload), &parsed); err != nil || parsed.TargetID != "1" || parsed.RepoID != repoA.ID && parsed.RepoID != repoB.ID {
				t.Fatalf("unexpected pr.merged payload key=%s payload=%s err=%v", key, payload, err)
			}
			if !strings.Contains(key, fmt.Sprintf(":repo:%d:", parsed.RepoID)) {
				t.Fatalf("pr.merged dedup key %s missing repo %d", key, parsed.RepoID)
			}
		}
		rows.Close()
		if count != 2 {
			t.Fatalf("pr.merged outbox rows = %d, want 2", count)
		}
		if _, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(2*time.Minute), 100); err != nil {
			t.Fatalf("dispatch: %v", err)
		}
		for _, repoID := range []int64{repoA.ID, repoB.ID} {
			var notificationCount int
			if err := fx.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM notifications WHERE repo_id = ? AND event_type = 'pr.merged' AND target_type = 'work_item' AND target_id = '1'`,
				repoID,
			).Scan(&notificationCount); err != nil || notificationCount == 0 {
				t.Fatalf("repo %d pr.merged notifications=%d err=%v, want >0", repoID, notificationCount, err)
			}
		}
	})

	t.Run("same issue number in two repos", func(t *testing.T) {
		fx, owner, _, _, _, _, _, repoA, _ := prFixture(t)
		ctx := context.Background()
		repoB, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "same-issue-b"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateRepository: %v", err)
		}
		_ = seedFilesBatch(t, fx, owner, repoB.ID, "seed-same-issue-b", map[string][]byte{"docs/a.txt": []byte("alpha\n")})
		if _, err := fx.db.ExecContext(ctx, `DELETE FROM notification_outbox`); err != nil {
			t.Fatalf("clear outbox: %v", err)
		}
		if _, err := fx.db.ExecContext(ctx, `DELETE FROM notifications`); err != nil {
			t.Fatalf("clear notifications: %v", err)
		}
		issueA, err := fx.service.CreateIssue(ctx, owner, repoA.ID, service.CreateIssueInput{IssueType: "defect", Title: "A issue"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateIssue A: %v", err)
		}
		issueB, err := fx.service.CreateIssue(ctx, owner, repoB.ID, service.CreateIssueInput{IssueType: "defect", Title: "B issue"}, apiMeta())
		if err != nil {
			t.Fatalf("CreateIssue B: %v", err)
		}
		if issueA.Number != 1 || issueB.Number != 1 {
			t.Fatalf("issue numbers = %d/%d, want 1/1", issueA.Number, issueB.Number)
		}
		rows, err := fx.db.QueryContext(ctx, `SELECT dedup_key, payload_json FROM notification_outbox WHERE event_type = 'issue.opened' ORDER BY id`)
		if err != nil {
			t.Fatalf("query issue.opened outbox: %v", err)
		}
		count := 0
		for rows.Next() {
			var key, payload string
			if err := rows.Scan(&key, &payload); err != nil {
				t.Fatalf("scan outbox: %v", err)
			}
			count++
			var parsed struct {
				RepoID   int64  `json:"repo_id"`
				TargetID string `json:"target_id"`
			}
			if err := json.Unmarshal([]byte(payload), &parsed); err != nil || parsed.TargetID != "1" || parsed.RepoID != repoA.ID && parsed.RepoID != repoB.ID {
				t.Fatalf("unexpected issue.opened payload key=%s payload=%s err=%v", key, payload, err)
			}
			if !strings.Contains(key, fmt.Sprintf(":repo:%d:", parsed.RepoID)) {
				t.Fatalf("issue.opened dedup key %s missing repo %d", key, parsed.RepoID)
			}
		}
		rows.Close()
		if count != 2 {
			t.Fatalf("issue.opened outbox rows = %d, want 2", count)
		}
		if _, err := fx.service.DispatchNotifications(ctx, time.Now().UTC().Add(2*time.Minute), 100); err != nil {
			t.Fatalf("dispatch issues: %v", err)
		}
		for _, repoID := range []int64{repoA.ID, repoB.ID} {
			var notificationCount int
			if err := fx.db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM notifications WHERE repo_id = ? AND event_type = 'issue.opened' AND target_type = 'work_item' AND target_id = '1'`,
				repoID,
			).Scan(&notificationCount); err != nil || notificationCount == 0 {
				t.Fatalf("repo %d issue.opened notifications=%d err=%v, want >0", repoID, notificationCount, err)
			}
		}
	})
}

func TestLegacyPendingOutboxKeyDeliversNormally(t *testing.T) {
	fx, _, _, _, carol, _, project, repo, _ := prFixture(t)
	ctx := context.Background()
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM notification_outbox`); err != nil {
		t.Fatalf("clear outbox: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM notifications`); err != nil {
		t.Fatalf("clear notifications: %v", err)
	}
	t0 := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	if err := fx.service.EnqueueNotificationEvent(ctx, service.NotificationEvent{
		ProjectID: project.ID, RepoID: repo.ID, ActorID: carol.ID,
		EventType: "issue.opened", TargetType: "work_item", TargetID: "1", WorkItemNumber: 1,
		Summary: "opened", Diff: map[string]any{"issue_type": "defect"},
	}, t0); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	var id int64
	var newKey string
	if err := fx.db.QueryRowContext(ctx, `SELECT id, dedup_key FROM notification_outbox WHERE event_type = 'issue.opened'`).Scan(&id, &newKey); err != nil {
		t.Fatalf("load outbox row: %v", err)
	}
	legacyKey := strings.Replace(newKey, fmt.Sprintf(":repo:%d", repo.ID), "", 1)
	if legacyKey == newKey {
		t.Fatalf("new key %q did not include repo segment", newKey)
	}
	if _, err := fx.db.ExecContext(ctx, `UPDATE notification_outbox SET dedup_key = ? WHERE id = ?`, legacyKey, id); err != nil {
		t.Fatalf("rewrite to legacy key: %v", err)
	}
	result, err := fx.service.DispatchNotifications(ctx, t0.Add(60*time.Second), 100)
	if err != nil || result.Dispatched != 1 || result.Notifications == 0 {
		t.Fatalf("dispatch legacy pending row = %+v err=%v", result, err)
	}
	var status, storedKey string
	if err := fx.db.QueryRowContext(ctx, `SELECT status, dedup_key FROM notification_outbox WHERE id = ?`, id).Scan(&status, &storedKey); err != nil || status != "dispatched" || storedKey != legacyKey {
		t.Fatalf("legacy outbox row status=%q key=%q err=%v", status, storedKey, err)
	}
}
