package service

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
)

// mergeReadinessResult is the single shared evaluation used by both PR detail
// mergeability and ReleasePullRequest. GetPullRequest treats it as read-only;
// ReleasePullRequest runs it under source/target branch locks and then executes
// the merge only when Blockers is empty.
type mergeReadinessResult struct {
	Repo       model.Repository
	Project    model.Project
	Decision   repoAccessDecision
	Compiled   policypkg.CompiledPolicy
	PR         model.WorkItem
	HydratedPR model.WorkItem

	SourceBranch string
	TargetBranch string
	SourceHead   string
	TargetHead   string
	BaseHead     string

	Blockers []model.PullRequestBlocker

	IssueWorkflowOutcome issuePRWorkflowOutcome
	RepoWorkflowApplied  bool
	RepoBefore           map[string]json.RawMessage
	RepoWorking          map[string]json.RawMessage
	RepoRuleEvents       []audit.Event

	ConfigSolePolicyAdminException bool
}

func mergeRequiredPermissions(repo model.Repository) []string {
	if repo.IsConfigRepo {
		return []string{PermissionRepoApprove, PermissionPolicyAdmin}
	}
	return []string{PermissionRepoCheckin}
}

func mergeLifecycleIndependentMissingPermissions(repo model.Repository, decision repoAccessDecision) []string {
	required := mergeRequiredPermissions(repo)
	missing := make([]string, 0, len(required))
	for _, permission := range required {
		if !decision.allowsIgnoringLifecycle(permission) {
			missing = append(missing, permission)
		}
	}
	return missing
}

func mergeMissingPermissions(repo model.Repository, decision repoAccessDecision) []string {
	required := []string{PermissionRepoCheckin}
	if repo.IsConfigRepo {
		required = []string{PermissionRepoApprove, PermissionPolicyAdmin}
	}
	missing := make([]string, 0, len(required))
	for _, permission := range required {
		if !decision.allows(permission) {
			missing = append(missing, permission)
		}
	}
	return missing
}

func blockerDomainError(blocker model.PullRequestBlocker) error {
	switch blocker.Code {
	case "forbidden":
		return model.NewErrorWithDetails("forbidden", "operation is not allowed for this actor", blocker.Details)
	case "repository_archived":
		return model.NewErrorWithDetails("repository_archived", "repository is archived and read-only", blocker.Details)
	default:
		return model.NewErrorWithDetails(blocker.Code, blocker.Message, blocker.Details)
	}
}

func blockersFromWorkflowError(err error) ([]model.PullRequestBlocker, bool) {
	workflowBlockers := make([]model.PullRequestBlocker, 0)
	appendDomain := func(domainErr *model.Error) bool {
		if domainErr == nil || domainErr.Code != "workflow_guard_failed" {
			return false
		}
		workflowBlockers = append(workflowBlockers, model.PullRequestBlocker{
			Code: domainErr.Code, Message: domainErr.Message, Details: domainErr.Details,
		})
		return true
	}
	switch typed := err.(type) {
	case *model.Error:
		if !appendDomain(typed) {
			return nil, false
		}
	case *workflowGuardErrorSet:
		for _, domainErr := range typed.Errors {
			appendDomain(domainErr)
		}
		if len(workflowBlockers) == 0 {
			return nil, false
		}
	default:
		return nil, false
	}
	return workflowBlockers, true
}

// evaluateMergeReadiness computes all merge blockers in fixed order:
// repository_archived, repository_read_only, forbidden, branch_not_found,
// branch_in_use, changes_requested_blocked, approval_required,
// workflow_guard_failed (issues-pr then repo-lifecycle), merge_conflict.
// It performs no writes.
func (s *Service) evaluateMergeReadiness(
	ctx context.Context,
	actor model.User,
	repo model.Repository,
	project model.Project,
	decision repoAccessDecision,
	compiled policypkg.CompiledPolicy,
	pr model.WorkItem,
	resolution string,
	meta RequestMeta,
) (mergeReadinessResult, error) {
	result := mergeReadinessResult{
		Repo: repo, Project: project, Decision: decision, Compiled: compiled, PR: pr, HydratedPR: pr,
		Blockers: make([]model.PullRequestBlocker, 0),
	}
	appendBlocker := func(code, message string, details map[string]any) {
		result.Blockers = append(result.Blockers, model.PullRequestBlocker{Code: code, Message: message, Details: details})
	}

	// 1-3. Repository lifecycle state and viewer-specific merge authorization.
	stateBlocked := false
	if decision.Archived {
		source := decision.ArchivedSource
		if source != "project" {
			source = "repository"
		}
		code := "repository_archived"
		message := "repository is archived and read-only"
		if source == "project" {
			code = "project_archived"
			message = "project is archived and read-only"
		}
		appendBlocker(code, message, map[string]any{
			"repoId": repo.ID, "projectId": project.ID, "archived": true, "source": source,
		})
		stateBlocked = true
	}
	if decision.ReadOnly {
		status := decision.Status
		appendBlocker("repository_read_only", "repository is read-only in its current lifecycle state", map[string]any{
			"repoId": repo.ID, "status": status, "readOnly": true,
		})
		stateBlocked = true
	}
	if !stateBlocked {
		if missing := mergeMissingPermissions(repo, decision); len(missing) > 0 {
			appendBlocker("forbidden", "operation is not allowed for this actor", map[string]any{
				"missingPermissions":  missing,
				"requiredPermissions": mergeRequiredPermissions(repo),
			})
		}
	}

	// 4-5. Branch validity/availability and prepared source intent.
	sourceBranch := strings.TrimSpace(pr.SourceBranch)
	targetBranch := strings.TrimSpace(pr.TargetBranch)
	if err := model.ValidateBranchName(sourceBranch); err != nil {
		return result, err
	}
	if err := model.ValidateBranchName(targetBranch); err != nil {
		return result, err
	}
	if sourceBranch == targetBranch {
		return result, model.NewError("invalid_pull_request", "source and target branches must differ")
	}
	if repo.IsConfigRepo && targetBranch != repo.DefaultBranch {
		return result, model.NewErrorWithDetails("invalid_pull_request", "config repository pull requests must target the default branch", map[string]any{"targetBranch": targetBranch})
	}
	result.SourceBranch = sourceBranch
	result.TargetBranch = targetBranch

	sourceHead, sourceExists, err := s.liveBranchHead(ctx, repo, sourceBranch)
	if err != nil {
		return result, err
	}
	targetHead, targetExists, err := s.liveBranchHead(ctx, repo, targetBranch)
	if err != nil {
		return result, err
	}
	result.SourceHead = sourceHead
	result.TargetHead = targetHead
	if !sourceExists || sourceHead == "" {
		appendBlocker("branch_not_found", "source branch does not exist or has no commits", map[string]any{
			"branch": sourceBranch, "role": "source",
		})
	}
	if !targetExists || targetHead == "" {
		appendBlocker("branch_not_found", "target branch does not exist or has no commits", map[string]any{
			"branch": targetBranch, "role": "target",
		})
	}
	hasPrepared, err := s.store.HasPreparedCheckinIntentForBranch(ctx, repo.ID, sourceBranch)
	if err != nil {
		return result, model.NewError("storage_failed", "check source branch intents failed")
	}
	if hasPrepared {
		appendBlocker("branch_in_use", model.ErrBranchInUse.Message, map[string]any{"branch": sourceBranch})
	}
	pendingMerge, err := s.store.HasPendingMergeIntentForWorkItem(ctx, pr.ID)
	if err != nil {
		return result, model.NewError("storage_failed", "check pending merge intent failed")
	}
	if pendingMerge {
		appendBlocker("merge_in_progress", model.ErrMergeInProgress.Message, map[string]any{
			"workItemNumber": pr.Number, "sourceBranch": sourceBranch, "targetBranch": targetBranch,
		})
	}

	// 6. Unresolved changes-requested blockers.
	changesBlockers, err := s.outstandingChangesRequested(ctx, repo, pr)
	if err != nil {
		return result, err
	}
	if len(changesBlockers) > 0 {
		details := make([]map[string]any, 0, len(changesBlockers))
		for _, blocker := range changesBlockers {
			details = append(details, map[string]any{
				"reviewerId": blocker.ReviewerID, "reviewerUsername": blocker.ReviewerUsername, "commitSha": blocker.CommitSHA,
			})
		}
		blockerHead := sourceHead
		if blockerHead == "" {
			blockerHead = pr.HeadSHA
		}
		appendBlocker("changes_requested_blocked", "pull request has unresolved changes-requested reviews", map[string]any{
			"sourceHead": blockerHead, "unresolvedCount": len(changesBlockers), "blockers": details,
		})
	}

	// 7. Effective approval requirements.
	lastCheckinActorID, hasLastCheckinActor, err := s.store.LastCheckinActorID(ctx, repo.ID, sourceBranch)
	if err != nil {
		return result, model.NewError("storage_failed", "load last check-in actor failed")
	}
	if sourceExists && sourceHead != "" {
		if repo.IsConfigRepo {
			reviews, err := s.store.ListWorkItemReviews(ctx, pr.ID)
			if err != nil {
				return result, wrapWorkItemStorage(err)
			}
			activeAdmins, err := s.activePolicyAdminUserIDs(ctx, compiled, project)
			if err != nil {
				return result, err
			}
			effective, err := s.effectiveApprovalPolicyForProject(ctx, project.ID)
			if err != nil {
				return result, err
			}
			required := effective.Needed
			if required < 1 {
				required = 1
			}
			evaluation := evaluateConfigRepoApproval(
				reviews, pr.AuthorID, actor.ID, lastCheckinActorID, hasLastCheckinActor,
				sourceHead, activeAdmins, required, effective.Defaulted, effective.Reason,
			)
			if !evaluation.Approved {
				appendBlocker("approval_required", "config repository pull request requires approved policy-admin reviews", evaluation.Details)
			} else {
				result.ConfigSolePolicyAdminException = evaluation.SolePolicyAdminException
			}
		} else {
			approved, blockers, err := s.evaluateNormalRepoApproval(ctx, repo, project, pr, sourceHead)
			if err != nil {
				return result, err
			}
			if !approved {
				appendBlocker("approval_required", "pull request requires additional valid approvals", blockers)
			}
		}
	}

	// 8. Issue/PR and repository workflow guards applicable before merge.
	now := time.Now().UTC()
	wctx := workItemContext{repo: repo, project: project, compiled: compiled, access: decision}
	issueOutcome, issueErr := s.evaluateIssuePRWorkflowRules(ctx, wctx, pr, "pr.merged", actor, meta, now, false)
	if issueErr != nil {
		if workflowBlockers, ok := blockersFromWorkflowError(issueErr); ok {
			for _, blocker := range workflowBlockers {
				appendBlocker(blocker.Code, blocker.Message, blocker.Details)
			}
		} else {
			return result, issueErr
		}
	} else {
		result.IssueWorkflowOutcome = issueOutcome
	}
	if targetBranch == repo.DefaultBranch {
		repoBefore, err := s.loadEffectiveRepoMetadata(ctx, repo.ID, compiled)
		if err != nil {
			return result, err
		}
		repoWorking := copyRawMap(repoBefore)
		_, repoEvents, repoErr := s.evaluateRepoWorkflowRules(ctx, wctx, "pr.merged", repoWorking, actor, meta, now, false, &pr, false)
		if repoErr != nil {
			if workflowBlockers, ok := blockersFromWorkflowError(repoErr); ok {
				for _, blocker := range workflowBlockers {
					appendBlocker(blocker.Code, blocker.Message, blocker.Details)
				}
			} else {
				return result, repoErr
			}
		} else {
			result.RepoWorkflowApplied = true
			result.RepoBefore = repoBefore
			result.RepoWorking = repoWorking
			result.RepoRuleEvents = repoEvents
		}
	}

	// 9. Merge conflict detection (read-only; no merged objects are written).
	if sourceExists && targetExists && sourceHead != "" && targetHead != "" {
		repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
		baseHead, err := gitstore.MergeBase(ctx, repoDir, targetHead, sourceHead)
		if err != nil {
			return result, model.NewError("storage_failed", "compute merge base failed")
		}
		result.BaseHead = baseHead
		if baseHead == "" {
			conflicts := []model.MergeConflict{{
				Path: "", Kind: "branch", Reason: "no_merge_base",
				ResolvableByResolution: false,
			}}
			appendBlocker("merge_conflict", "source and target branches have no common ancestor", map[string]any{
				"conflicts": conflicts, "resolvableByResolution": false, "resolutionRequired": false,
			})
		} else if baseHead != sourceHead && baseHead != targetHead {
			_, _, conflicts, err := s.planHybridMerge(ctx, repoDir, baseHead, targetHead, sourceHead, resolution, false)
			if err != nil {
				return result, err
			}
			if len(conflicts) > 0 {
				appendBlocker("merge_conflict", "pull request has merge conflicts; provide resolution source or target", map[string]any{
					"conflicts":              conflicts,
					"resolvableByResolution": true,
					"resolutionOptions":      []string{"source", "target"},
					"resolutionRequired":     true,
				})
			}
		}
	}

	return result, nil
}

// buildMergeabilityResponse converts shared blockers into the detail response
// object. Readers see viewer-specific blockers (including forbidden) and all
// objective blockers in fixed order.
func buildMergeabilityResponse(blockers []model.PullRequestBlocker) *model.PullRequestMergeability {
	if blockers == nil {
		blockers = make([]model.PullRequestBlocker, 0)
	}
	return &model.PullRequestMergeability{Mergeable: len(blockers) == 0, Blockers: blockers}
}
