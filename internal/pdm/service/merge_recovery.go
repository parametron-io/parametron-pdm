package service

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

func mergeRecoveryAmbiguous(message string, details map[string]any) error {
	return model.NewErrorWithDetails("merge_recovery_ambiguous", message, details)
}

func (s *Service) cleanupMergeSourceBranch(
	ctx context.Context,
	repoDir, sourceBranch, expectedHead string,
	allowMissing bool,
) error {
	head, exists, err := gitstore.Head(ctx, repoDir, sourceBranch)
	if err != nil {
		return model.NewError("storage_failed", "read source branch head failed")
	}
	if !exists {
		if allowMissing {
			return nil
		}
		return model.NewError("storage_failed", "delete source branch failed")
	}
	if head != expectedHead {
		return mergeRecoveryAmbiguous("source branch moved before merge finalization", map[string]any{
			"branch": sourceBranch, "expectedHead": expectedHead, "actualHead": head,
		})
	}
	if err := gitstore.DeleteRefCAS(ctx, repoDir, sourceBranch, expectedHead); err != nil {
		if _, stillExists, headErr := gitstore.Head(ctx, repoDir, sourceBranch); headErr == nil && !stillExists {
			return nil
		}
		return model.NewError("storage_failed", "delete source branch failed")
	}
	return nil
}

func (s *Service) repoMetadataAlreadyMatches(
	ctx context.Context,
	repoID int64,
	before, working map[string]json.RawMessage,
) (bool, error) {
	changedKey := ""
	for key, target := range working {
		if !jsonRawEqual(before[key], target) {
			changedKey = key
			break
		}
	}
	if changedKey == "" {
		return false, nil
	}
	current, err := s.store.GetRepoMetadataValues(ctx, repoID)
	if err != nil {
		return false, model.NewError("storage_failed", "load repository metadata failed")
	}
	keySet := map[string]struct{}{}
	for key := range before {
		keySet[key] = struct{}{}
	}
	for key := range working {
		keySet[key] = struct{}{}
	}
	for key := range keySet {
		expected, okTarget := working[key]
		actual, okActual := current[key]
		if !okTarget || len(expected) == 0 || string(expected) == "null" {
			if okActual {
				return false, nil
			}
			continue
		}
		if !okActual || !jsonRawEqual(expected, actual) {
			return false, nil
		}
	}
	return true, nil
}

// finalizeMergeIntent completes all post-ref-update work from a durable merge
// intent. It is shared by the normal release path and RunRecovery and is
// idempotent at each stage.
func (s *Service) finalizeMergeIntent(
	ctx context.Context,
	repo model.Repository,
	intent model.MergeIntent,
	recovered bool,
	meta RequestMeta,
	hook func(stage string) error,
) (model.WorkItem, error) {
	callHook := func(stage string) error {
		if hook == nil {
			return nil
		}
		return hook(stage)
	}
	mergedAt, err := time.Parse(time.RFC3339Nano, intent.MergedAt)
	if err != nil {
		return model.WorkItem{}, model.NewError("storage_failed", "parse merge intent timestamp failed")
	}
	if meta.Origin == "" {
		meta.Origin = auditOrigin(intent.Origin)
	}
	if meta.IPAddress == "" {
		meta.IPAddress = intent.IPAddress
	}
	var objects []store.CheckinObject
	if intent.ObjectsJSON != "" {
		if err := json.Unmarshal([]byte(intent.ObjectsJSON), &objects); err != nil {
			return model.WorkItem{}, model.NewError("storage_failed", "decode merge intent objects failed")
		}
	}
	var outcome issuePRWorkflowOutcome
	if intent.WorkflowOutcomeJSON != "" && intent.WorkflowOutcomeJSON != "{}" {
		if err := json.Unmarshal([]byte(intent.WorkflowOutcomeJSON), &outcome); err != nil {
			return model.WorkItem{}, model.NewError("storage_failed", "decode merge intent workflow outcome failed")
		}
	}
	var repoBefore, repoWorking map[string]json.RawMessage
	if intent.RepoBeforeJSON != "" {
		if err := json.Unmarshal([]byte(intent.RepoBeforeJSON), &repoBefore); err != nil {
			return model.WorkItem{}, model.NewError("storage_failed", "decode merge intent repo metadata failed")
		}
	}
	if intent.RepoWorkingJSON != "" {
		if err := json.Unmarshal([]byte(intent.RepoWorkingJSON), &repoWorking); err != nil {
			return model.WorkItem{}, model.NewError("storage_failed", "decode merge intent repo metadata failed")
		}
	}
	var repoRuleEvents []audit.Event
	if intent.RepoRuleEventsJSON != "" && intent.RepoRuleEventsJSON != "[]" {
		if err := json.Unmarshal([]byte(intent.RepoRuleEventsJSON), &repoRuleEvents); err != nil {
			return model.WorkItem{}, model.NewError("storage_failed", "decode merge intent repo workflow events failed")
		}
	}

	// 1. Source branch cleanup (idempotent; missing is fine on recovery).
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	if err := s.cleanupMergeSourceBranch(ctx, repoDir, intent.SourceBranch, intent.SourceHeadSHA, recovered); err != nil {
		return model.WorkItem{}, err
	}
	if err := callHook("after_source_delete"); err != nil {
		return model.WorkItem{}, err
	}

	// 2. Mark the PR released exactly once.
	pr, err := s.store.GetWorkItemByNumber(ctx, repo.ID, intent.WorkItemNumber)
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	switch pr.State {
	case "open":
		if err := s.store.ReleaseWorkItem(ctx, store.ReleaseWorkItemParams{
			WorkItemID: pr.ID, RepoID: repo.ID, Number: pr.Number, HeadSHA: intent.SourceHeadSHA,
			ClosedAt: intent.MergedAt, UpdatedAt: mergedAt, Objects: objects,
			ActorID: intent.ActorID, Origin: auditOrigin(intent.Origin), IPAddress: intent.IPAddress,
			ConflictResolution: intent.ConflictResolution, MergeCommitSHA: intent.MergeCommitSHA,
			TargetBranch: intent.TargetBranch, SourceBranch: intent.SourceBranch,
			TargetHeadSHA: intent.TargetHeadSHA, SourceHeadSHA: intent.SourceHeadSHA, MergeType: intent.MergeType,
			SolePolicyAdminException: intent.SolePolicyAdminException, Recovered: recovered,
		}); err != nil {
			return model.WorkItem{}, wrapWorkItemStorage(err)
		}
	case "released":
		// Already finalized by the interrupted request or a previous recovery pass.
	default:
		return model.WorkItem{}, mergeRecoveryAmbiguous("pull request is not open or released during merge recovery", map[string]any{
			"workItemNumber": intent.WorkItemNumber, "state": pr.State, "intentId": intent.ID,
		})
	}
	if err := callHook("after_pr_release"); err != nil {
		return model.WorkItem{}, err
	}

	// 3. Config repository policy compile exactly once.
	if repo.IsConfigRepo && !intent.PolicyCommitted {
		alreadyCompiled := false
		compiled, compileErr := s.store.GetCompiledPolicy(ctx, repo.ProjectID)
		if compileErr == nil && compiled.ConfigCommitSHA == intent.MergeCommitSHA {
			alreadyCompiled = true
		} else if compileErr != nil && model.Code(compileErr) != "not_found" {
			return model.WorkItem{}, wrapPolicyStorageError(compileErr)
		}
		if !alreadyCompiled {
			if _, err := s.compileConfigRepoCommitAt(ctx, repo.ProjectID, repo.ID, intent.MergeCommitSHA, intent.ActorID, meta, mergedAt); err != nil {
				return model.WorkItem{}, err
			}
		}
		if err := s.store.MarkMergeIntentStage(ctx, intent.ID, "policy", time.Now().UTC()); err != nil {
			return model.WorkItem{}, model.NewError("storage_failed", "mark merge policy stage failed")
		}
	}
	if err := callHook("after_policy_compile"); err != nil {
		return model.WorkItem{}, err
	}

	// 4. Repo metadata (for example done/readonly) exactly once.
	if intent.RepoWorkflowApplied && !intent.MetadataCommitted {
		alreadyMatches, err := s.repoMetadataAlreadyMatches(ctx, repo.ID, repoBefore, repoWorking)
		if err != nil {
			return model.WorkItem{}, err
		}
		if !alreadyMatches {
			if err := s.commitRepoMetadataChanges(ctx, repo, repoBefore, repoWorking, repoRuleEvents, intent.ActorID, meta, mergedAt); err != nil {
				return model.WorkItem{}, err
			}
		}
		if err := s.store.MarkMergeIntentStage(ctx, intent.ID, "metadata", time.Now().UTC()); err != nil {
			return model.WorkItem{}, model.NewError("storage_failed", "mark merge metadata stage failed")
		}
	}
	if err := callHook("after_repo_metadata"); err != nil {
		return model.WorkItem{}, err
	}

	// 5. Issue/PR workflow outcome fields and audit events exactly once.
	if !intent.WorkflowApplied {
		if len(outcome.ChangedFields) > 0 || len(outcome.Events) > 0 {
			reloaded, err := s.store.GetWorkItemByNumber(ctx, repo.ID, intent.WorkItemNumber)
			if err != nil {
				return model.WorkItem{}, wrapWorkItemStorage(err)
			}
			hydrated, err := s.hydrateWorkItem(ctx, reloaded)
			if err != nil {
				return model.WorkItem{}, err
			}
			wctx := workItemContext{repo: repo}
			if _, err := s.applyIssuePRWorkflowOutcome(ctx, wctx, hydrated, outcome, mergedAt); err != nil {
				return model.WorkItem{}, err
			}
		}
		if err := s.store.MarkMergeIntentStage(ctx, intent.ID, "workflow", time.Now().UTC()); err != nil {
			return model.WorkItem{}, model.NewError("storage_failed", "mark merge workflow stage failed")
		}
	}
	if err := callHook("after_workflow"); err != nil {
		return model.WorkItem{}, err
	}

	// 6. pr.merged notification exactly once.
	if !intent.NotificationEnqueued {
		hasNotification, err := s.store.HasPRMergedNotification(ctx, repo.ID, intent.WorkItemNumber)
		if err != nil {
			return model.WorkItem{}, model.NewError("storage_failed", "check pr.merged notification failed")
		}
		if !hasNotification {
			s.enqueueNotificationBestEffort(ctx, NotificationEvent{
				ProjectID: repo.ProjectID, RepoID: repo.ID, ActorID: intent.ActorID,
				EventType: "pr.merged", TargetType: "work_item", TargetID: strconv.Itoa(intent.WorkItemNumber),
				WorkItemNumber: intent.WorkItemNumber,
				Summary:        fmt.Sprintf("merged PR #%d into %s", intent.WorkItemNumber, intent.TargetBranch),
				Diff: map[string]any{
					"state": "released", "merge_commit_sha": intent.MergeCommitSHA, "merge_type": intent.MergeType,
					"source_branch": intent.SourceBranch, "target_branch": intent.TargetBranch,
				},
			}, mergedAt)
		}
		if err := s.store.MarkMergeIntentStage(ctx, intent.ID, "notification", time.Now().UTC()); err != nil {
			return model.WorkItem{}, model.NewError("storage_failed", "mark merge notification stage failed")
		}
	}

	// 7. Mark the durable merge record complete.
	if err := s.store.CompleteMergeIntent(ctx, intent.ID, time.Now().UTC()); err != nil {
		return model.WorkItem{}, model.NewError("storage_failed", "complete merge intent failed")
	}
	reloaded, err := s.store.GetWorkItemByNumber(ctx, repo.ID, intent.WorkItemNumber)
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	return s.hydrateWorkItem(ctx, reloaded)
}

// recoverMergeIntents processes pending durable merge records under the same
// source/target branch locks as normal releases.
func (s *Service) recoverMergeIntents(ctx context.Context, opts RecoveryOptions) (recovered, cancelled int, err error) {
	intents, err := s.store.ListPendingMergeIntents(ctx)
	if err != nil {
		return 0, 0, model.NewError("storage_failed", "list pending merge intents failed")
	}
	for _, listed := range intents {
		lockKeys := []string{
			fmt.Sprintf("%d/%s", listed.RepoID, listed.SourceBranch),
			fmt.Sprintf("%d/%s", listed.RepoID, listed.TargetBranch),
		}
		if lockKeys[0] > lockKeys[1] {
			lockKeys[0], lockKeys[1] = lockKeys[1], lockKeys[0]
		}
		unlocks := make([]func(), 0, 2)
		for _, key := range lockKeys {
			unlocks = append(unlocks, s.locks.lock(key))
		}
		intent, allErr := s.recoverOneMergeIntent(ctx, listed.ID, opts)
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
		if allErr != nil {
			return recovered, cancelled, allErr
		}
		switch intent {
		case "recovered":
			recovered++
		case "cancelled":
			cancelled++
		}
	}
	return recovered, cancelled, nil
}

func (s *Service) recoverOneMergeIntent(ctx context.Context, intentID int64, opts RecoveryOptions) (string, error) {
	intent, err := s.store.GetMergeIntentByID(ctx, intentID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return "", nil
		}
		return "", model.NewError("storage_failed", "load merge intent failed")
	}
	if intent.Status != "prepared" {
		return "", nil
	}
	repo, err := s.store.GetRepositoryByID(ctx, intent.RepoID)
	if err != nil {
		return "", mergeRecoveryAmbiguous("repository for merge intent is missing", map[string]any{"intentId": intent.ID, "repoId": intent.RepoID})
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	targetHead, targetExists, err := gitstore.Head(ctx, repoDir, intent.TargetBranch)
	if err != nil {
		return "", model.NewError("storage_failed", "read target branch head failed")
	}
	if !targetExists || targetHead == "" {
		return "", mergeRecoveryAmbiguous("target branch is missing during merge recovery", map[string]any{
			"intentId": intent.ID, "targetBranch": intent.TargetBranch,
		})
	}
	applied := false
	if !intent.NeedsRefUpdate {
		// already_merged: target already contained the source; verify provenance.
		isAncestor, ancestorErr := gitstore.IsAncestor(ctx, repoDir, intent.SourceHeadSHA, targetHead)
		if ancestorErr != nil {
			return "", mergeRecoveryAmbiguous("cannot verify already-merged source ancestry", map[string]any{"intentId": intent.ID})
		}
		if !isAncestor {
			return "", mergeRecoveryAmbiguous("already-merged source is not an ancestor of target", map[string]any{
				"intentId": intent.ID, "sourceHead": intent.SourceHeadSHA, "targetHead": targetHead,
			})
		}
		applied = true
	} else {
		if targetHead == intent.TargetHeadSHA {
			applied = false
		} else {
			isAncestor, ancestorErr := gitstore.IsAncestor(ctx, repoDir, intent.MergeCommitSHA, targetHead)
			if ancestorErr != nil {
				// Merge commit/source object may not exist if the intent was
				// prepared but never applied; treat as not applied only when
				// the target branch is unchanged.
				return "", mergeRecoveryAmbiguous("cannot verify merge commit ancestry", map[string]any{
					"intentId": intent.ID, "mergeCommit": intent.MergeCommitSHA, "targetHead": targetHead,
				})
			}
			applied = isAncestor
		}
	}
	if !applied {
		// Ref was never updated: cancel the durable record, keep PR open and
		// leave the source branch untouched.
		sourceHead, sourceExists, headErr := gitstore.Head(ctx, repoDir, intent.SourceBranch)
		if headErr != nil {
			return "", model.NewError("storage_failed", "read source branch head failed")
		}
		if !sourceExists || sourceHead != intent.SourceHeadSHA {
			return "", mergeRecoveryAmbiguous("merge ref was not applied but source branch changed or disappeared", map[string]any{
				"intentId": intent.ID, "sourceBranch": intent.SourceBranch, "expectedHead": intent.SourceHeadSHA,
			})
		}
		if err := s.store.CancelMergeIntent(ctx, intent.ID, opts.Now); err != nil {
			return "", model.NewError("storage_failed", "cancel merge intent failed")
		}
		return "cancelled", nil
	}
	// Validate source branch before any finalize mutation: missing is fine
	// once target applied; moved head is ambiguous and must not mutate.
	if sourceHead, sourceExists, headErr := gitstore.Head(ctx, repoDir, intent.SourceBranch); headErr != nil {
		return "", model.NewError("storage_failed", "read source branch head failed")
	} else if sourceExists && sourceHead != intent.SourceHeadSHA {
		return "", mergeRecoveryAmbiguous("source branch moved during merge recovery", map[string]any{
			"intentId": intent.ID, "sourceBranch": intent.SourceBranch, "expectedHead": intent.SourceHeadSHA, "actualHead": sourceHead,
		})
	}
	meta := RequestMeta{Origin: audit.Origin(intent.Origin), IPAddress: intent.IPAddress}
	if _, err := s.finalizeMergeIntent(ctx, repo, intent, true, meta, nil); err != nil {
		return "", err
	}
	return "recovered", nil
}
