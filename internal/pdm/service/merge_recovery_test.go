package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func installCrashAt(t *testing.T, fx fixture, stage string) {
	t.Helper()
	service.SetMergeCrashHookForTest(fx.service, func(got string) error {
		if got == stage {
			return errors.New("simulated crash at " + stage)
		}
		return nil
	})
	t.Cleanup(func() { service.SetMergeCrashHookForTest(fx.service, nil) })
}

func releasePullRequestExpectingCrash(t *testing.T, fx fixture, actor model.User, repoID int64, number int) {
	t.Helper()
	_, err := fx.service.ReleasePullRequest(context.Background(), actor, repoID, number, service.ReleasePullRequestInput{}, apiMeta())
	if err == nil || !strings.Contains(err.Error(), "simulated crash") {
		t.Fatalf("release crash error = %v", err)
	}
}

func pendingMergeIntent(t *testing.T, fx fixture) model.MergeIntent {
	t.Helper()
	intents, err := fx.store.ListPendingMergeIntents(context.Background())
	if err != nil || len(intents) != 1 {
		t.Fatalf("pending merge intents = %+v err=%v", intents, err)
	}
	return intents[0]
}

func countOutboxEvent(t *testing.T, fx fixture, eventType string) int {
	t.Helper()
	var count int
	if err := fx.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM notification_outbox WHERE event_type = ?`, eventType).Scan(&count); err != nil {
		t.Fatalf("count outbox %s: %v", eventType, err)
	}
	return count
}

func countNotificationsEvent(t *testing.T, fx fixture, eventType string) int {
	t.Helper()
	var count int
	if err := fx.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM notifications WHERE event_type = ?`, eventType).Scan(&count); err != nil {
		t.Fatalf("count notifications %s: %v", eventType, err)
	}
	return count
}

func runMergeRecovery(t *testing.T, fx fixture, now time.Time, orphanGrace time.Duration) service.RecoveryResult {
	t.Helper()
	result, err := fx.service.RunRecovery(context.Background(), service.RecoveryOptions{
		Now: now, IntentStaleAfter: time.Hour, OrphanGrace: orphanGrace,
	})
	if err != nil {
		t.Fatalf("RunRecovery: %v", err)
	}
	return result
}

func TestMergeRecoveryFastForwardAtRefUpdateAndSourceDeleteCuts(t *testing.T) {
	for _, stage := range []string{"after_ref_update", "after_source_delete"} {
		t.Run(stage, func(t *testing.T) {
			fx, owner, alice, _, carol, _, _, repo, _ := prFixture(t)
			ctx := context.Background()
			pr := openFeaturePR(t, fx, owner, repo.ID, "feature-"+stage, "key-"+stage, "docs/"+stage+".txt", []byte("feature\n"))
			if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
				t.Fatalf("approve PR: %v", err)
			}
			installCrashAt(t, fx, stage)
			beforeCrash := time.Now().UTC()
			releasePullRequestExpectingCrash(t, fx, owner, repo.ID, pr.Number)
			service.SetMergeCrashHookForTest(fx.service, nil)
			intent := pendingMergeIntent(t, fx)
			if intent.MergeType != "fast_forward" || intent.Status != "prepared" || intent.ActorID != owner.ID {
				t.Fatalf("unexpected merge intent: %+v", intent)
			}
			prAfterCrash, err := fx.store.GetWorkItemByNumber(ctx, repo.ID, pr.Number)
			if err != nil || prAfterCrash.State != "open" {
				t.Fatalf("PR after crash = %+v err=%v, want open", prAfterCrash, err)
			}
			if head := branchHead(t, fx, repo.ID, "main"); head != intent.SourceHeadSHA {
				t.Fatalf("target head after crash = %s want %s", head, intent.SourceHeadSHA)
			}
			_, sourceExists, err := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), "feature-"+stage)
			if err != nil {
				t.Fatalf("read source branch after crash: %v", err)
			}
			if stage == "after_ref_update" && !sourceExists {
				t.Fatal("source branch should still exist at after_ref_update cut")
			}
			if stage == "after_source_delete" && sourceExists {
				t.Fatal("source branch should be deleted at after_source_delete cut")
			}

			// Pending merge blocks retry, source check-in, and source delete.
			if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "merge_in_progress" {
				t.Fatalf("retry release code = %q, want merge_in_progress", model.Code(err))
			}
			if stage == "after_ref_update" {
				digest := uploadObject(t, fx, []byte("blocked\n"))
				head := branchHead(t, fx, repo.ID, "feature-"+stage)
				_, err := fx.service.Checkin(ctx, owner, repo.ID, service.CheckinInput{
					Branch: "feature-" + stage, BaseCommitSHA: head, IdempotencyKey: "blocked-" + stage,
					Changes: []model.CheckinChange{{Path: "docs/blocked.txt", Action: "add", SHA256: digest}},
				}, apiMeta())
				if model.Code(err) != "merge_in_progress" {
					t.Fatalf("check-in on pending merge branch code = %q, want merge_in_progress", model.Code(err))
				}
				if _, err := fx.service.DeleteBranch(ctx, owner, repo.ID, "feature-"+stage, apiMeta()); model.Code(err) != "merge_in_progress" {
					t.Fatalf("delete branch on pending merge code = %q, want merge_in_progress", model.Code(err))
				}
				mergeability := requestMergeability(t, fx, owner, repo.ID, pr.Number)
				if blockerByCode(mergeability, "merge_in_progress") == nil {
					t.Fatalf("pending merge mergeability = %+v", mergeability)
				}
			}

			recoveryNow := beforeCrash.Add(time.Hour)
			result := runMergeRecovery(t, fx, recoveryNow, time.Hour)
			if result.MergesRecovered != 1 {
				t.Fatalf("recovery result = %+v, want 1 recovered merge", result)
			}
			released, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
			if err != nil || released.State != "released" {
				t.Fatalf("released PR after recovery = %+v err=%v", released, err)
			}
			if released.ClosedAt == nil || *released.ClosedAt != intent.MergedAt {
				t.Fatalf("closed_at = %v want original merged_at %s", released.ClosedAt, intent.MergedAt)
			}
			if _, exists, _ := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), "feature-"+stage); exists {
				t.Fatal("source branch still exists after recovery")
			}
			if head := branchHead(t, fx, repo.ID, "main"); head != intent.SourceHeadSHA {
				t.Fatalf("main after recovery = %s want %s", head, intent.SourceHeadSHA)
			}
			var metadata string
			if err := fx.db.QueryRowContext(ctx,
				`SELECT metadata_json FROM audit_events WHERE action = 'pr.merged' AND scope_id = ? ORDER BY id DESC LIMIT 1`, repo.ID,
			).Scan(&metadata); err != nil {
				t.Fatalf("load pr.merged audit: %v", err)
			}
			var parsed map[string]any
			_ = json.Unmarshal([]byte(metadata), &parsed)
			if parsed["mergeType"] != "fast_forward" || parsed["recovered"] != true || parsed["mergeCommitSha"] != intent.MergeCommitSHA {
				t.Fatalf("pr.merged audit metadata = %+v", parsed)
			}
			auditCount := countAuditAction(t, fx, "pr.merged")
			outboxCount := countOutboxEvent(t, fx, "pr.merged")
			notificationCount := countNotificationsEvent(t, fx, "pr.merged")
			second := runMergeRecovery(t, fx, recoveryNow.Add(time.Hour), time.Hour)
			if second.MergesRecovered != 0 || second.MergesCancelled != 0 {
				t.Fatalf("second recovery = %+v, want no merge work", second)
			}
			if countAuditAction(t, fx, "pr.merged") != auditCount || countOutboxEvent(t, fx, "pr.merged") != outboxCount || countNotificationsEvent(t, fx, "pr.merged") != notificationCount {
				t.Fatal("second recovery created duplicate audit or notification")
			}
			_ = alice
		})
	}
}

func TestMergeRecoveryRefNeverUpdatedCancelsAndUnblocks(t *testing.T) {
	fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
	ctx := context.Background()
	pr := openFeaturePR(t, fx, owner, repo.ID, "cancel-feature", "cancel-1", "docs/cancel.txt", []byte("c\n"))
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve: %v", err)
	}
	installCrashAt(t, fx, "after_intent_created")
	releasePullRequestExpectingCrash(t, fx, owner, repo.ID, pr.Number)
	service.SetMergeCrashHookForTest(fx.service, nil)
	intent := pendingMergeIntent(t, fx)
	targetBefore := branchHead(t, fx, repo.ID, "main")
	if targetBefore != intent.TargetHeadSHA {
		t.Fatalf("target changed after intent-only crash: %s vs %s", targetBefore, intent.TargetHeadSHA)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "merge_in_progress" {
		t.Fatalf("retry release code = %q, want merge_in_progress", model.Code(err))
	}
	result := runMergeRecovery(t, fx, time.Now().UTC().Add(time.Hour), time.Hour)
	if result.MergesCancelled != 1 || result.MergesRecovered != 0 {
		t.Fatalf("recovery result = %+v, want 1 cancelled", result)
	}
	cancelled, err := fx.store.GetMergeIntentByID(ctx, intent.ID)
	if err != nil || cancelled.Status != "cancelled" {
		t.Fatalf("cancelled intent = %+v err=%v", cancelled, err)
	}
	prAfter, err := fx.store.GetWorkItemByNumber(ctx, repo.ID, pr.Number)
	if err != nil || prAfter.State != "open" {
		t.Fatalf("PR after cancelled merge recovery = %+v err=%v, want open", prAfter, err)
	}
	if head := branchHead(t, fx, repo.ID, "main"); head != targetBefore {
		t.Fatalf("target moved on cancelled recovery: %s want %s", head, targetBefore)
	}
	if _, exists, _ := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), "cancel-feature"); !exists {
		t.Fatal("source branch deleted on cancelled recovery")
	}
	if countAuditAction(t, fx, "pr.merged") != 0 || countOutboxEvent(t, fx, "pr.merged") != 0 {
		t.Fatal("cancelled merge recovery wrote merge audit or notification")
	}
	// After cancel the PR can be released normally.
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release after cancelled recovery: %v", err)
	}
}

func TestMergeRecoveryFinalizesConfigPolicyMetadataWorkflowAndNotificationCuts(t *testing.T) {
	t.Run("config repo crash before policy compile preserves sole admin actor and time", func(t *testing.T) {
		fx, owner, _, _, _, _, project, _, _ := prFixture(t)
		ctx := context.Background()
		files, _ := policypkg.DefaultTemplateFiles()
		lockPolicy := strings.Replace(string(files["policies/lock.yaml"]), "lease_hours: 24", "lease_hours: 11", 1)
		pr, _ := createConfigPullRequest(t, fx, owner, project, "cfg-recovery", "cfg-recovery-1", lockPolicy)
		if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("owner sole approval: %v", err)
		}
		installCrashAt(t, fx, "after_pr_release")
		releasePullRequestExpectingCrash(t, fx, owner, project.ConfigRepoID, pr.Number)
		service.SetMergeCrashHookForTest(fx.service, nil)
		intent := pendingMergeIntent(t, fx)
		prAfterCrash, err := fx.store.GetWorkItemByNumber(ctx, project.ConfigRepoID, pr.Number)
		if err != nil || prAfterCrash.State != "released" {
			t.Fatalf("config PR after crash = %+v err=%v, want released", prAfterCrash, err)
		}
		compiledBefore, err := fx.store.GetCompiledPolicy(ctx, project.ID)
		if err != nil {
			t.Fatalf("compiled policy before recovery: %v", err)
		}
		if compiledBefore.ConfigCommitSHA == intent.MergeCommitSHA {
			t.Fatal("config policy was compiled before recovery cut")
		}
		// Approval rules are not re-evaluated during recovery: remove the only
		// other policy admin / team membership first.
		assignTeamMembers(t, fx, owner, project.Slug, "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{}})
		result := runMergeRecovery(t, fx, time.Now().UTC().Add(time.Hour), time.Hour)
		if result.MergesRecovered != 1 {
			t.Fatalf("config recovery result = %+v", result)
		}
		compiledAfter, err := fx.store.GetCompiledPolicy(ctx, project.ID)
		if err != nil || compiledAfter.ConfigCommitSHA != intent.MergeCommitSHA {
			t.Fatalf("compiled policy after recovery = %+v err=%v, want commit %s", compiledAfter, err, intent.MergeCommitSHA)
		}
		var metadata string
		if err := fx.db.QueryRowContext(ctx,
			`SELECT metadata_json FROM audit_events WHERE action = 'pr.merged' AND scope_id = ? ORDER BY id DESC LIMIT 1`, project.ConfigRepoID,
		).Scan(&metadata); err != nil {
			t.Fatalf("config pr.merged audit: %v", err)
		}
		var parsed map[string]any
		_ = json.Unmarshal([]byte(metadata), &parsed)
		if parsed["solePolicyAdminException"] != true || parsed["mergeCommitSha"] != intent.MergeCommitSHA {
			t.Fatalf("config pr.merged metadata = %+v", parsed)
		}
		var actorID int64
		var createdAt string
		if err := fx.db.QueryRowContext(ctx,
			`SELECT actor_id, created_at FROM audit_events WHERE action = 'pr.merged' AND scope_id = ? ORDER BY id DESC LIMIT 1`, project.ConfigRepoID,
		).Scan(&actorID, &createdAt); err != nil || actorID != owner.ID || createdAt != intent.MergedAt {
			t.Fatalf("config pr.merged audit actor=%d created=%s err=%v, want actor=%d time=%s", actorID, createdAt, err, owner.ID, intent.MergedAt)
		}
	})

	t.Run("repo metadata and issue workflow fields plus notification", func(t *testing.T) {
		fx, owner, _, _, carol, _, project, repo, _ := prFixture(t)
		ctx := context.Background()
		custom := `apiVersion: parametron.pdm/v1
kind: IssuePRWorkflow
rules:
  - name: merged-card-done
    event: pr.merged
    actions:
      - type: set-work-item-field
        field: card_status
        value: done
`
		_ = updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/issues-pr.yaml", []byte(custom), "recovery-issue-workflow")
		setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
		pr := openFeaturePR(t, fx, owner, repo.ID, "recovery-fields", "recovery-fields-1", "docs/recovery-fields.txt", []byte("f\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve: %v", err)
		}
		if _, err := fx.db.ExecContext(ctx, `DELETE FROM notification_outbox`); err != nil {
			t.Fatalf("clear outbox: %v", err)
		}
		installCrashAt(t, fx, "after_repo_metadata")
		releasePullRequestExpectingCrash(t, fx, owner, repo.ID, pr.Number)
		service.SetMergeCrashHookForTest(fx.service, nil)
		prReleased, err := fx.store.GetWorkItemByNumber(ctx, repo.ID, pr.Number)
		if err != nil || prReleased.State != "released" {
			t.Fatalf("PR after cut = %+v err=%v", prReleased, err)
		}
		metaBefore, err := fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
		if err != nil || decodeMetadataString(t, metaBefore.Fields["status"]) != "done" {
			t.Fatalf("metadata after cut = %+v err=%v", metaBefore, err)
		}
		itemBefore, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
		if err != nil || decodeMetadataString(t, itemBefore.Fields["card_status"]) == "done" {
			t.Fatalf("workflow field should not be applied before recovery: %+v err=%v", itemBefore, err)
		}
		if countOutboxEvent(t, fx, "pr.merged") != 0 {
			t.Fatal("pr.merged notification should not exist before recovery")
		}
		mergedBeforeRecovery := countAuditAction(t, fx, "pr.merged")
		ruleBeforeRecovery := countAuditAction(t, fx, "workflow.rule_applied")
		result := runMergeRecovery(t, fx, time.Now().UTC().Add(time.Hour), time.Hour)
		if result.MergesRecovered != 1 {
			t.Fatalf("recovery result = %+v", result)
		}
		itemAfter, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
		if err != nil || decodeMetadataString(t, itemAfter.Fields["card_status"]) != "done" {
			t.Fatalf("workflow field after recovery = %+v err=%v", itemAfter, err)
		}
		outboxCount := countOutboxEvent(t, fx, "pr.merged")
		ruleCount := countAuditAction(t, fx, "workflow.rule_applied")
		mergedCount := countAuditAction(t, fx, "pr.merged")
		if outboxCount == 0 || ruleCount <= ruleBeforeRecovery || mergedCount != mergedBeforeRecovery {
			t.Fatalf("post-recovery counts outbox=%d rule=%d(prev %d) pr.merged=%d(prev %d)", outboxCount, ruleCount, ruleBeforeRecovery, mergedCount, mergedBeforeRecovery)
		}
		second := runMergeRecovery(t, fx, time.Now().UTC().Add(2*time.Hour), time.Hour)
		if second.MergesRecovered != 0 {
			t.Fatalf("second recovery = %+v", second)
		}
		if countOutboxEvent(t, fx, "pr.merged") != outboxCount || countAuditAction(t, fx, "workflow.rule_applied") != ruleCount || countAuditAction(t, fx, "pr.merged") != mergedCount {
			t.Fatal("second recovery duplicated audit or notification")
		}
	})

	t.Run("already merged and three-way recovery", func(t *testing.T) {
		// already_merged
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "same-head", StartPoint: "main"}, apiMeta()); err != nil {
			t.Fatalf("CreateBranch same-head: %v", err)
		}
		prSame, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "Same head", SourceBranch: "same-head", TargetBranch: "main"}, apiMeta())
		if err != nil {
			t.Fatalf("CreatePullRequest same: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, prSame.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve same: %v", err)
		}
		installCrashAt(t, fx, "after_ref_update")
		releasePullRequestExpectingCrash(t, fx, owner, repo.ID, prSame.Number)
		service.SetMergeCrashHookForTest(fx.service, nil)
		sameIntent := pendingMergeIntent(t, fx)
		if sameIntent.MergeType != "already_merged" || sameIntent.NeedsRefUpdate {
			t.Fatalf("already merged intent = %+v", sameIntent)
		}
		result := runMergeRecovery(t, fx, time.Now().UTC().Add(time.Hour), time.Hour)
		if result.MergesRecovered != 1 {
			t.Fatalf("already merged recovery result = %+v", result)
		}
		releasedSame, err := fx.service.GetPullRequest(ctx, owner, repo.ID, prSame.Number)
		if err != nil || releasedSame.State != "released" {
			t.Fatalf("already merged PR after recovery = %+v err=%v", releasedSame, err)
		}

		// three-way on a non-default target branch with merged content object.
		if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "release", StartPoint: "main"}, apiMeta()); err != nil {
			t.Fatalf("CreateBranch release: %v", err)
		}
		_ = commitBranchFile(t, fx, owner, repo.ID, "release", "release-base", "docs/shared.txt", []byte("line1\nline2\nline3\n"), "add")
		if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "three-feature", StartPoint: "release"}, apiMeta()); err != nil {
			t.Fatalf("CreateBranch three-feature: %v", err)
		}
		_ = commitBranchFile(t, fx, owner, repo.ID, "three-feature", "three-feature-1", "docs/shared.txt", []byte("line1\nline2\nfeature-line3\n"), "modify")
		_ = commitBranchFile(t, fx, owner, repo.ID, "release", "release-advance", "docs/shared.txt", []byte("main-line1\nline2\nline3\n"), "modify")
		prThree, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{Title: "Three way", SourceBranch: "three-feature", TargetBranch: "release"}, apiMeta())
		if err != nil {
			t.Fatalf("CreatePullRequest three: %v", err)
		}
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, prThree.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve three: %v", err)
		}
		installCrashAt(t, fx, "after_ref_update")
		releasePullRequestExpectingCrash(t, fx, owner, repo.ID, prThree.Number)
		service.SetMergeCrashHookForTest(fx.service, nil)
		intents, err := fx.store.ListPendingMergeIntents(ctx)
		if err != nil || len(intents) != 1 {
			t.Fatalf("pending three-way intents = %+v err=%v", intents, err)
		}
		threeIntent := intents[0]
		if threeIntent.MergeType != "three_way" {
			t.Fatalf("three-way intent = %+v", threeIntent)
		}
		var objects []store.CheckinObject
		if err := json.Unmarshal([]byte(threeIntent.ObjectsJSON), &objects); err != nil || len(objects) == 0 {
			t.Fatalf("three-way merged objects = %+v err=%v", objects, err)
		}
		digest := objects[0].SHA256
		// Orphan grace fully elapsed; recovery must still preserve the merged
		// object both through the pending intent and afterwards through lfs_objects.
		result = runMergeRecovery(t, fx, time.Now().UTC().Add(48*time.Hour), 0)
		if result.MergesRecovered != 1 {
			t.Fatalf("three-way recovery result = %+v", result)
		}
		releasedThree, err := fx.service.GetPullRequest(ctx, owner, repo.ID, prThree.Number)
		if err != nil || releasedThree.State != "released" {
			t.Fatalf("three-way PR after recovery = %+v err=%v", releasedThree, err)
		}
		commitCountBeforeSecond := gitCommitCount(t, fx, repo.ID)
		result = runMergeRecovery(t, fx, time.Now().UTC().Add(72*time.Hour), 0)
		if result.MergesRecovered != 0 || gitCommitCount(t, fx, repo.ID) != commitCountBeforeSecond {
			t.Fatalf("second three-way recovery changed commits/result=%+v", result)
		}
		if _, err := fx.objects.Read(ctx, digest); err != nil {
			t.Fatalf("three-way merged object deleted by orphan cleanup: %v", err)
		}
	})
}

func gitCommitCount(t *testing.T, fx fixture, repoID int64) int {
	t.Helper()
	repoDir := gitstore.BarePath(fx.gitRoot, repoID)
	head := branchHead(t, fx, repoID, "release")
	_, total, err := gitstore.ListCommits(t.Context(), repoDir, head, 1, 0)
	if err != nil {
		t.Fatalf("ListCommits: %v", err)
	}
	return total
}

func TestMergeRecoveryHandlesMainAdvanceApprovalLossAndConcurrencyAndAmbiguity(t *testing.T) {
	t.Run("main advanced after interrupted merge", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "advance-base", "advance-base-1", "docs/advance-base.txt", []byte("b\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve: %v", err)
		}
		installCrashAt(t, fx, "after_ref_update")
		releasePullRequestExpectingCrash(t, fx, owner, repo.ID, pr.Number)
		service.SetMergeCrashHookForTest(fx.service, nil)
		intent := pendingMergeIntent(t, fx)
		// Another PR merges new work onto main after the interrupted merge.
		extraPR := openFeaturePR(t, fx, owner, repo.ID, "advance-extra", "advance-extra-1", "docs/advance-extra.txt", []byte("e\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, extraPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve extra: %v", err)
		}
		extraReleased, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, extraPR.Number, service.ReleasePullRequestInput{}, apiMeta())
		if err != nil || extraReleased.State != "released" {
			t.Fatalf("release extra PR = %+v err=%v", extraReleased, err)
		}
		mainAfterExtra := branchHead(t, fx, repo.ID, "main")
		result := runMergeRecovery(t, fx, time.Now().UTC().Add(time.Hour), time.Hour)
		if result.MergesRecovered != 1 {
			t.Fatalf("recovery result = %+v", result)
		}
		if head := branchHead(t, fx, repo.ID, "main"); head != mainAfterExtra {
			t.Fatalf("recovery reverted/advanced main: %s want %s", head, mainAfterExtra)
		}
		released, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
		if err != nil || released.State != "released" || released.HeadSHA != intent.SourceHeadSHA {
			t.Fatalf("original PR after recovery = %+v err=%v", released, err)
		}
	})

	t.Run("approval rules not re-evaluated on recovery", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "approval-loss", "approval-loss-1", "docs/approval-loss.txt", []byte("a\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve: %v", err)
		}
		installCrashAt(t, fx, "after_ref_update")
		releasePullRequestExpectingCrash(t, fx, owner, repo.ID, pr.Number)
		service.SetMergeCrashHookForTest(fx.service, nil)
		// Removing the approver makes the PR fail approval if re-evaluated.
		assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{}})
		result := runMergeRecovery(t, fx, time.Now().UTC().Add(time.Hour), time.Hour)
		if result.MergesRecovered != 1 {
			t.Fatalf("recovery with lost approval = %+v", result)
		}
		released, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
		if err != nil || released.State != "released" {
			t.Fatalf("PR after approval-loss recovery = %+v err=%v", released, err)
		}
	})

	t.Run("normal merge and recovery synchronize on branch locks", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "concurrent", "concurrent-1", "docs/concurrent.txt", []byte("c\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve: %v", err)
		}
		entered := make(chan struct{})
		releaseEntered := make(chan struct{})
		var once sync.Once
		service.SetMergeCrashHookForTest(fx.service, func(stage string) error {
			if stage == "after_ref_update" {
				once.Do(func() {
					close(entered)
					<-releaseEntered
				})
			}
			return nil
		})
		defer service.SetMergeCrashHookForTest(fx.service, nil)
		releaseErrCh := make(chan error, 1)
		go func() {
			_, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
			releaseErrCh <- err
		}()
		<-entered
		recoveryDone := make(chan error, 1)
		go func() {
			_, err := fx.service.RunRecovery(ctx, service.RecoveryOptions{
				Now: time.Now().UTC().Add(time.Hour), IntentStaleAfter: time.Hour, OrphanGrace: time.Hour,
			})
			recoveryDone <- err
		}()
		time.Sleep(100 * time.Millisecond)
		close(releaseEntered)
		if err := <-releaseErrCh; err != nil {
			t.Fatalf("concurrent normal release: %v", err)
		}
		if err := <-recoveryDone; err != nil {
			t.Fatalf("concurrent recovery: %v", err)
		}
		released, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
		if err != nil || released.State != "released" {
			t.Fatalf("PR after concurrent merge/recovery = %+v err=%v", released, err)
		}
		if countAuditAction(t, fx, "pr.merged") != 1 {
			t.Fatalf("pr.merged audit count = %d, want 1", countAuditAction(t, fx, "pr.merged"))
		}
	})

	t.Run("ambiguous partial state fails safely without mutation", func(t *testing.T) {
		fx, owner, _, _, carol, _, _, repo, _ := prFixture(t)
		ctx := context.Background()
		pr := openFeaturePR(t, fx, owner, repo.ID, "ambiguous", "ambiguous-1", "docs/ambiguous.txt", []byte("a\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("approve: %v", err)
		}
		installCrashAt(t, fx, "after_intent_created")
		releasePullRequestExpectingCrash(t, fx, owner, repo.ID, pr.Number)
		service.SetMergeCrashHookForTest(fx.service, nil)
		intent := pendingMergeIntent(t, fx)
		sourceHead, exists, err := gitstore.Head(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), "ambiguous")
		if err != nil || !exists {
			t.Fatalf("read source head: %s %v %v", sourceHead, exists, err)
		}
		if err := gitstore.DeleteRefCAS(ctx, gitstore.BarePath(fx.gitRoot, repo.ID), "ambiguous", sourceHead); err != nil {
			t.Fatalf("delete source branch for ambiguous state: %v", err)
		}
		_, err = fx.service.RunRecovery(ctx, service.RecoveryOptions{
			Now: time.Now().UTC().Add(time.Hour), IntentStaleAfter: time.Hour, OrphanGrace: time.Hour,
		})
		if model.Code(err) != "merge_recovery_ambiguous" {
			t.Fatalf("ambiguous recovery code = %q, detail=%v", model.Code(err), err)
		}
		stillPending, getErr := fx.store.GetMergeIntentByID(ctx, intent.ID)
		if getErr != nil || stillPending.Status != "prepared" {
			t.Fatalf("ambiguous recovery mutated intent = %+v err=%v", stillPending, getErr)
		}
		prAfter, err := fx.store.GetWorkItemByNumber(ctx, repo.ID, pr.Number)
		if err != nil || prAfter.State != "open" {
			t.Fatalf("ambiguous recovery mutated PR = %+v err=%v", prAfter, err)
		}
		if head := branchHead(t, fx, repo.ID, "main"); head != intent.TargetHeadSHA {
			t.Fatalf("ambiguous recovery mutated target = %s want %s", head, intent.TargetHeadSHA)
		}
	})
}
