package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

// CreatePullRequestInput is the API input for opening a pull request.
type CreatePullRequestInput struct {
	Title        string   `json:"title"`
	Body         string   `json:"body"`
	SourceBranch string   `json:"source_branch"`
	TargetBranch string   `json:"target_branch"`
	Labels       []string `json:"labels,omitempty"`
}

// AddPullRequestReviewInput is the API input for a PR review.
type AddPullRequestReviewInput struct {
	Status    string `json:"status"`
	CommitSHA string `json:"commit_sha,omitempty"`
	Body      string `json:"body,omitempty"`
}

// ReleasePullRequestInput is the API input for hybrid release merge.
type ReleasePullRequestInput struct {
	Resolution string `json:"resolution,omitempty"`
}

func (s *Service) liveBranchHead(ctx context.Context, repo model.Repository, branch string) (string, bool, error) {
	if err := model.ValidateBranchName(branch); err != nil {
		return "", false, err
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	head, exists, err := gitstore.Head(ctx, repoDir, branch)
	if err != nil {
		return "", false, model.NewError("storage_failed", "read branch head failed")
	}
	return head, exists, nil
}

// CreatePullRequest opens a PR WorkItem from source_branch into target_branch.
func (s *Service) CreatePullRequest(ctx context.Context, actor model.User, repoID int64, input CreatePullRequestInput, meta RequestMeta) (model.WorkItem, error) {
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, PermissionWorkItemsWrite)
	if err != nil {
		return model.WorkItem{}, err
	}
	sourceBranch := strings.TrimSpace(input.SourceBranch)
	targetBranch := strings.TrimSpace(input.TargetBranch)
	if err := model.ValidateBranchName(sourceBranch); err != nil {
		return model.WorkItem{}, err
	}
	if err := model.ValidateBranchName(targetBranch); err != nil {
		return model.WorkItem{}, err
	}
	if sourceBranch == targetBranch {
		return model.WorkItem{}, model.NewErrorWithDetails("invalid_pull_request", "source_branch and target_branch must differ", map[string]any{
			"sourceBranch": sourceBranch, "targetBranch": targetBranch,
		})
	}
	if wctx.repo.IsConfigRepo && targetBranch != wctx.repo.DefaultBranch {
		return model.WorkItem{}, model.NewErrorWithDetails("invalid_pull_request", "config repository pull requests must target the default branch", map[string]any{
			"targetBranch": targetBranch, "defaultBranch": wctx.repo.DefaultBranch,
		})
	}
	title := strings.TrimSpace(input.Title)
	if title == "" {
		return model.WorkItem{}, model.NewError("invalid_request", "title must not be empty")
	}
	labels, labelDiags := s.validateWorkItemLabels(wctx.compiled, input.Labels)
	if len(labelDiags) > 0 {
		return model.WorkItem{}, fieldDiagnosticsError(labelDiags)
	}
	sourceHead, sourceExists, err := s.liveBranchHead(ctx, wctx.repo, sourceBranch)
	if err != nil {
		return model.WorkItem{}, err
	}
	if !sourceExists || sourceHead == "" {
		return model.WorkItem{}, model.NewErrorWithDetails("branch_not_found", "source branch does not exist or has no commits", map[string]any{"branch": sourceBranch})
	}
	targetHead, targetExists, err := s.liveBranchHead(ctx, wctx.repo, targetBranch)
	if err != nil {
		return model.WorkItem{}, err
	}
	if !targetExists || targetHead == "" {
		return model.WorkItem{}, model.NewErrorWithDetails("branch_not_found", "target branch does not exist or has no commits", map[string]any{"branch": targetBranch})
	}
	now := time.Now().UTC()
	item, err := s.store.CreateWorkItem(ctx, store.CreateWorkItemParams{
		RepoID: wctx.repo.ID, Kind: "pr", IssueTypeSlug: "", Title: title, Body: input.Body,
		State: "open", AuthorID: actor.ID, Labels: labels, Fields: map[string]json.RawMessage{},
		SourceBranch: sourceBranch, TargetBranch: targetBranch, HeadSHA: sourceHead,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	hydrated, err := s.hydrateWorkItem(ctx, item)
	if err != nil {
		return model.WorkItem{}, err
	}
	updated, _, err := s.processIssuePRWorkflowEvent(ctx, wctx, hydrated, "pr.opened", actor, meta, now)
	if err != nil {
		return model.WorkItem{}, err
	}
	s.enqueueNotificationBestEffort(ctx, NotificationEvent{
		ProjectID: wctx.repo.ProjectID, RepoID: wctx.repo.ID, ActorID: actor.ID,
		EventType: "pr.opened", TargetType: "work_item", TargetID: strconv.Itoa(updated.Number),
		WorkItemNumber: updated.Number,
		Summary:        fmt.Sprintf("opened PR #%d: %s", updated.Number, updated.Title),
		Diff: map[string]any{
			"title": updated.Title, "source_branch": updated.SourceBranch,
			"target_branch": updated.TargetBranch, "head_sha": updated.HeadSHA, "state": "open",
		},
	}, now)
	return updated, nil
}

// ListPullRequests lists repository pull requests ordered by number.
func (s *Service) ListPullRequests(ctx context.Context, actor model.User, repoID int64, state string) ([]model.WorkItem, error) {
	return s.ListWorkItems(ctx, actor, repoID, WorkItemListFilter{Kind: "pr", State: state})
}

// GetPullRequest loads one pull request by number.
func (s *Service) GetPullRequest(ctx context.Context, actor model.User, repoID int64, number int) (model.WorkItem, error) {
	item, err := s.GetWorkItem(ctx, actor, repoID, number)
	if err != nil {
		return model.WorkItem{}, err
	}
	if item.Kind != "pr" {
		return model.WorkItem{}, model.NewErrorWithDetails("invalid_pull_request", "work item is not a pull request", map[string]any{"number": number})
	}
	return item, nil
}

// AddPullRequestReview records a review with repo:approve permission (and
// policy:admin for .parametron config repositories).
func (s *Service) AddPullRequestReview(ctx context.Context, actor model.User, repoID int64, number int, input AddPullRequestReviewInput, meta RequestMeta) (model.WorkItemReview, error) {
	repo, project, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return model.WorkItemReview{}, err
	}
	if !decision.allows(PermissionRepoApprove) {
		return model.WorkItemReview{}, model.ErrForbidden
	}
	if repo.IsConfigRepo && !decision.allows(PermissionPolicyAdmin) {
		return model.WorkItemReview{}, model.ErrForbidden
	}
	if number <= 0 {
		return model.WorkItemReview{}, model.ErrWorkItemNotFound
	}
	pr, err := s.store.GetWorkItemByNumber(ctx, repo.ID, number)
	if err != nil {
		return model.WorkItemReview{}, wrapWorkItemStorage(err)
	}
	if pr.Kind != "pr" {
		return model.WorkItemReview{}, model.NewErrorWithDetails("invalid_pull_request", "work item is not a pull request", map[string]any{"number": number})
	}
	if pr.State != "open" {
		return model.WorkItemReview{}, model.NewErrorWithDetails("invalid_work_item_state", "pull request is not open", map[string]any{"state": pr.State})
	}
	status := strings.TrimSpace(input.Status)
	switch status {
	case "approved", "changes_requested", "commented":
	default:
		return model.WorkItemReview{}, model.NewErrorWithDetails("invalid_review", "review status must be approved, changes_requested, or commented", map[string]any{"status": status})
	}
	if status == "changes_requested" && actor.ID == pr.AuthorID {
		return model.WorkItemReview{}, model.ErrSelfReviewNotAllowed
	}
	sourceHead, sourceExists, err := s.liveBranchHead(ctx, repo, pr.SourceBranch)
	if err != nil {
		return model.WorkItemReview{}, err
	}
	if !sourceExists || sourceHead == "" {
		return model.WorkItemReview{}, model.NewErrorWithDetails("branch_not_found", "source branch does not exist or has no commits", map[string]any{"branch": pr.SourceBranch})
	}
	commitSHA := strings.TrimSpace(input.CommitSHA)
	if commitSHA == "" {
		commitSHA = sourceHead
	} else {
		if !baseCommitPattern.MatchString(commitSHA) {
			return model.WorkItemReview{}, model.NewError("invalid_commit", "commit_sha must be a full commit object id")
		}
		repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
		exists, err := gitstore.CommitExists(ctx, repoDir, commitSHA)
		if err != nil {
			return model.WorkItemReview{}, model.NewError("storage_failed", "check review commit failed")
		}
		if !exists {
			return model.WorkItemReview{}, model.NewError("invalid_commit", "commit does not exist in repository")
		}
		if commitSHA != sourceHead {
			ancestor, err := gitstore.IsAncestor(ctx, repoDir, commitSHA, sourceHead)
			if err != nil {
				return model.WorkItemReview{}, model.NewError("storage_failed", "compare review commit failed")
			}
			if !ancestor {
				return model.WorkItemReview{}, model.NewErrorWithDetails("invalid_review", "review commit is not on the source branch", map[string]any{"commitSha": commitSHA})
			}
		}
	}
	if repo.IsConfigRepo && status == "approved" && commitSHA != sourceHead {
		return model.WorkItemReview{}, model.NewErrorWithDetails("invalid_review", "config repository approval must reference the current source head", map[string]any{
			"commitSha": commitSHA, "sourceHead": sourceHead,
		})
	}
	now := time.Now().UTC()
	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		return model.WorkItemReview{}, wrapPolicyStorageError(err)
	}
	solePolicyAdminException := false
	if status == "approved" && actor.ID == pr.AuthorID {
		if repo.IsConfigRepo {
			activeAdmins, err := s.activePolicyAdminUserIDs(ctx, compiled, project)
			if err != nil {
				return model.WorkItemReview{}, err
			}
			if len(activeAdmins) == 1 {
				if _, active := activeAdmins[actor.ID]; active {
					solePolicyAdminException = true
				}
			}
		}
		if !solePolicyAdminException {
			return model.WorkItemReview{}, model.ErrSelfReviewNotAllowed
		}
	}
	wctx := workItemContext{repo: repo, project: project, compiled: compiled, access: decision}
	var repoBefore, repoWorking map[string]json.RawMessage
	var repoEvents []audit.Event
	if status == "approved" {
		repoBefore, err = s.loadEffectiveRepoMetadata(ctx, repo.ID, compiled)
		if err != nil {
			return model.WorkItemReview{}, err
		}
		repoWorking = copyRawMap(repoBefore)
		_, repoEvents, err = s.evaluateRepoWorkflowRules(ctx, wctx, "pr.approved", repoWorking, actor, meta, now, false, &pr)
		if err != nil {
			return model.WorkItemReview{}, err
		}
	}
	review, err := s.store.AddWorkItemReview(ctx, store.AddWorkItemReviewParams{
		RepoID: repo.ID, WorkItemID: pr.ID, Number: pr.Number, ReviewerID: actor.ID,
		Status: status, CommitSHA: commitSHA, Body: input.Body,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
		SolePolicyAdminException: solePolicyAdminException,
	})
	if err != nil {
		return model.WorkItemReview{}, wrapWorkItemStorage(err)
	}
	if status == "approved" {
		if err := s.commitRepoMetadataChanges(ctx, repo, repoBefore, repoWorking, repoEvents, actor.ID, meta, now); err != nil {
			return model.WorkItemReview{}, err
		}
	}
	hydratedPR, err := s.hydrateWorkItem(ctx, pr)
	if err != nil {
		return model.WorkItemReview{}, err
	}
	if _, _, err := s.processIssuePRWorkflowEvent(ctx, wctx, hydratedPR, "pr.review_submitted", actor, meta, now); err != nil {
		return model.WorkItemReview{}, err
	}
	if status == "approved" {
		s.enqueueNotificationBestEffort(ctx, NotificationEvent{
			ProjectID: repo.ProjectID, RepoID: repo.ID, ActorID: actor.ID,
			EventType: "pr.approved", TargetType: "work_item", TargetID: strconv.Itoa(pr.Number),
			WorkItemNumber: pr.Number,
			Summary:        fmt.Sprintf("approved PR #%d", pr.Number),
			Diff: map[string]any{
				"review_status": "approved", "commit_sha": commitSHA, "reviewer_id": actor.ID,
			},
		}, now)
	}
	return review, nil
}

// ListPullRequestReviews lists PR reviews in ascending id order.
func (s *Service) ListPullRequestReviews(ctx context.Context, actor model.User, repoID int64, number int) ([]model.WorkItemReview, error) {
	repo, _, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return nil, err
	}
	if !decision.allows(PermissionWorkItemsRead) {
		return nil, model.ErrForbidden
	}
	if number <= 0 {
		return nil, model.ErrWorkItemNotFound
	}
	pr, err := s.store.GetWorkItemByNumber(ctx, repo.ID, number)
	if err != nil {
		return nil, wrapWorkItemStorage(err)
	}
	if pr.Kind != "pr" {
		return nil, model.NewErrorWithDetails("invalid_pull_request", "work item is not a pull request", map[string]any{"number": number})
	}
	reviews, err := s.store.ListWorkItemReviews(ctx, pr.ID)
	if err != nil {
		return nil, wrapWorkItemStorage(err)
	}
	if reviews == nil {
		reviews = []model.WorkItemReview{}
	}
	return reviews, nil
}

type fileTreeState struct {
	exists    bool
	sha256    string
	sizeBytes int64
}

func fileTreeStates(files []gitstore.TreeFile) map[string]fileTreeState {
	states := make(map[string]fileTreeState, len(files))
	for _, file := range files {
		states[file.Path] = fileTreeState{exists: true, sha256: file.SHA256, sizeBytes: file.SizeBytes}
	}
	return states
}

func fileStatesEqual(a, b fileTreeState) bool {
	if a.exists != b.exists {
		return false
	}
	if !a.exists {
		return true
	}
	return a.sha256 == b.sha256
}

func (s *Service) contentForState(ctx context.Context, state fileTreeState) ([]byte, error) {
	if !state.exists {
		return nil, nil
	}
	content, err := s.objects.Read(ctx, state.sha256)
	if err != nil {
		return nil, model.NewErrorWithDetails("storage_failed", "read merge content failed", map[string]any{"sha256": state.sha256})
	}
	return content, nil
}

func isTextMergeContent(content []byte) bool {
	return bytes.IndexByte(content, 0) < 0 && utf8.Valid(content)
}

func (s *Service) planHybridMerge(
	ctx context.Context,
	repoDir string,
	baseHead, targetHead, sourceHead, resolution string,
) ([]gitstore.CommitChange, []store.CheckinObject, []model.MergeConflict, error) {
	baseFiles, err := gitstore.ListTreeFiles(ctx, repoDir, baseHead)
	if err != nil {
		return nil, nil, nil, model.NewError("storage_failed", "read merge base tree failed")
	}
	targetFiles, err := gitstore.ListTreeFiles(ctx, repoDir, targetHead)
	if err != nil {
		return nil, nil, nil, model.NewError("storage_failed", "read target tree failed")
	}
	sourceFiles, err := gitstore.ListTreeFiles(ctx, repoDir, sourceHead)
	if err != nil {
		return nil, nil, nil, model.NewError("storage_failed", "read source tree failed")
	}
	baseStates := fileTreeStates(baseFiles)
	targetStates := fileTreeStates(targetFiles)
	sourceStates := fileTreeStates(sourceFiles)
	pathSet := map[string]struct{}{}
	for _, mapping := range []map[string]fileTreeState{baseStates, targetStates, sourceStates} {
		for path := range mapping {
			pathSet[path] = struct{}{}
		}
	}
	paths := make([]string, 0, len(pathSet))
	for path := range pathSet {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	changes := make([]gitstore.CommitChange, 0)
	conflicts := make([]model.MergeConflict, 0)
	objectSizes := map[string]int64{}
	recordObject := func(state fileTreeState) {
		if state.exists {
			objectSizes[state.sha256] = state.sizeBytes
		}
	}
	applyState := func(path string, target, chosen fileTreeState) error {
		if fileStatesEqual(target, chosen) {
			return nil
		}
		if !chosen.exists {
			changes = append(changes, gitstore.CommitChange{Path: path, Action: string(model.ActionDelete)})
			return nil
		}
		content, err := s.contentForState(ctx, chosen)
		if err != nil {
			return err
		}
		action := string(model.ActionAdd)
		if target.exists {
			action = string(model.ActionModify)
		}
		changes = append(changes, gitstore.CommitChange{Path: path, Action: action, Content: content, SHA256: chosen.sha256})
		recordObject(chosen)
		return nil
	}

	for _, path := range paths {
		base, target, source := baseStates[path], targetStates[path], sourceStates[path]
		switch {
		case fileStatesEqual(target, base):
			// Target unchanged: take source change (including delete/add).
			if err := applyState(path, target, source); err != nil {
				return nil, nil, nil, err
			}
		case fileStatesEqual(source, base), fileStatesEqual(source, target):
			// Source unchanged or both changed identically: target already final.
		default:
			// Both changed differently: hybrid text merge or conflict/resolution.
			conflictReason := ""
			conflictKind := "file"
			if base.exists && target.exists && source.exists {
				baseContent, err := s.contentForState(ctx, base)
				if err != nil {
					return nil, nil, nil, err
				}
				targetContent, err := s.contentForState(ctx, target)
				if err != nil {
					return nil, nil, nil, err
				}
				sourceContent, err := s.contentForState(ctx, source)
				if err != nil {
					return nil, nil, nil, err
				}
				if isTextMergeContent(baseContent) && isTextMergeContent(targetContent) && isTextMergeContent(sourceContent) {
					merged, conflict, err := gitstore.MergeText(ctx, baseContent, targetContent, sourceContent)
					if err != nil {
						return nil, nil, nil, model.NewError("storage_failed", "three-way text merge failed")
					}
					if !conflict {
						sum := sha256.Sum256(merged)
						digest := hex.EncodeToString(sum[:])
						if digest != target.sha256 {
							if _, err := s.objects.Put(ctx, digest, bytes.NewReader(merged)); err != nil {
								return nil, nil, nil, model.NewError("storage_failed", "store merged content failed")
							}
							changes = append(changes, gitstore.CommitChange{Path: path, Action: string(model.ActionModify), Content: merged, SHA256: digest})
							objectSizes[digest] = int64(len(merged))
						}
						continue
					}
					conflictReason = "both_modified_text"
					conflictKind = "text"
				} else {
					conflictReason = "binary_conflict"
					conflictKind = "binary"
				}
			} else if !base.exists && target.exists && source.exists {
				conflictReason = "add_add"
				conflictKind = "file"
			} else {
				conflictReason = "delete_modify"
				conflictKind = "file"
			}
			if resolution == "" {
				conflicts = append(conflicts, model.MergeConflict{Path: path, Kind: conflictKind, Reason: conflictReason})
				continue
			}
			chosen := source
			if resolution == "target" {
				chosen = target
			}
			if err := applyState(path, target, chosen); err != nil {
				return nil, nil, nil, err
			}
		}
	}
	if len(conflicts) > 0 {
		return nil, nil, conflicts, nil
	}
	objects := make([]store.CheckinObject, 0, len(objectSizes))
	digests := make([]string, 0, len(objectSizes))
	for digest := range objectSizes {
		digests = append(digests, digest)
	}
	sort.Strings(digests)
	for _, digest := range digests {
		objects = append(objects, store.CheckinObject{SHA256: digest, SizeBytes: objectSizes[digest]})
	}
	return changes, objects, nil, nil
}

// ReleasePullRequest performs the hybrid merge into the target branch, marks
// the PR released, cleans up the source branch, and recompiles config policies
// for .parametron repositories.
func (s *Service) ReleasePullRequest(
	ctx context.Context,
	actor model.User,
	repoID int64,
	number int,
	input ReleasePullRequestInput,
	meta RequestMeta,
) (model.WorkItem, error) {
	repo, project, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return model.WorkItem{}, err
	}
	if repo.IsConfigRepo {
		if !decision.allows(PermissionRepoApprove) || !decision.allows(PermissionPolicyAdmin) {
			return model.WorkItem{}, model.ErrForbidden
		}
	} else if !decision.allows(PermissionRepoCheckin) {
		return model.WorkItem{}, model.ErrForbidden
	}
	if number <= 0 {
		return model.WorkItem{}, model.ErrWorkItemNotFound
	}
	pr, err := s.store.GetWorkItemByNumber(ctx, repo.ID, number)
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	if pr.Kind != "pr" {
		return model.WorkItem{}, model.NewErrorWithDetails("invalid_pull_request", "work item is not a pull request", map[string]any{"number": number})
	}
	if pr.State != "open" {
		return model.WorkItem{}, model.NewErrorWithDetails("invalid_work_item_state", "only open pull requests can be released", map[string]any{"state": pr.State})
	}
	resolution := strings.TrimSpace(input.Resolution)
	if resolution != "" && resolution != "source" && resolution != "target" {
		return model.WorkItem{}, model.NewErrorWithDetails("invalid_resolution", "resolution must be source or target", map[string]any{"resolution": resolution})
	}
	sourceBranch := strings.TrimSpace(pr.SourceBranch)
	targetBranch := strings.TrimSpace(pr.TargetBranch)
	if err := model.ValidateBranchName(sourceBranch); err != nil {
		return model.WorkItem{}, err
	}
	if err := model.ValidateBranchName(targetBranch); err != nil {
		return model.WorkItem{}, err
	}
	if sourceBranch == targetBranch {
		return model.WorkItem{}, model.NewError("invalid_pull_request", "source and target branches must differ")
	}
	if repo.IsConfigRepo {
		if targetBranch != repo.DefaultBranch {
			return model.WorkItem{}, model.NewErrorWithDetails("invalid_pull_request", "config repository pull requests must target the default branch", map[string]any{"targetBranch": targetBranch})
		}
	}

	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		return model.WorkItem{}, wrapPolicyStorageError(err)
	}
	wctx := workItemContext{repo: repo, project: project, compiled: compiled, access: decision}
	hydratedPR, err := s.hydrateWorkItem(ctx, pr)
	if err != nil {
		return model.WorkItem{}, err
	}
	workflowOutcome, err := s.evaluateIssuePRWorkflowRules(ctx, wctx, hydratedPR, "pr.merged", actor, meta, time.Now().UTC())
	if err != nil {
		return model.WorkItem{}, err
	}

	lockKeys := []string{
		fmt.Sprintf("%d/%s", repo.ID, sourceBranch),
		fmt.Sprintf("%d/%s", repo.ID, targetBranch),
	}
	sort.Strings(lockKeys)
	unlocks := make([]func(), 0, len(lockKeys))
	for _, key := range lockKeys {
		unlocks = append(unlocks, s.locks.lock(key))
	}
	defer func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}()

	sourceHead, sourceExists, err := s.liveBranchHead(ctx, repo, sourceBranch)
	if err != nil {
		return model.WorkItem{}, err
	}
	if !sourceExists || sourceHead == "" {
		return model.WorkItem{}, model.NewErrorWithDetails("branch_not_found", "source branch does not exist or has no commits", map[string]any{"branch": sourceBranch})
	}
	targetHead, targetExists, err := s.liveBranchHead(ctx, repo, targetBranch)
	if err != nil {
		return model.WorkItem{}, err
	}
	if !targetExists || targetHead == "" {
		return model.WorkItem{}, model.NewErrorWithDetails("branch_not_found", "target branch does not exist or has no commits", map[string]any{"branch": targetBranch})
	}
	hasPrepared, err := s.store.HasPreparedCheckinIntentForBranch(ctx, repo.ID, sourceBranch)
	if err != nil {
		return model.WorkItem{}, model.NewError("storage_failed", "check source branch intents failed")
	}
	if hasPrepared {
		return model.WorkItem{}, model.ErrBranchInUse
	}
	lastCheckinActorID, hasLastCheckinActor, err := s.store.LastCheckinActorID(ctx, repo.ID, sourceBranch)
	if err != nil {
		return model.WorkItem{}, model.NewError("storage_failed", "load last check-in actor failed")
	}
	changesBlockers, err := s.unresolvedChangesRequestedBlockers(ctx, repo, project, pr)
	if err != nil {
		return model.WorkItem{}, err
	}
	if len(changesBlockers) > 0 {
		return model.WorkItem{}, model.NewErrorWithDetails("changes_requested_blocked", "pull request has unresolved changes-requested reviews", map[string]any{
			"sourceHead": sourceHead, "unresolvedCount": len(changesBlockers), "blockers": changesBlockers,
		})
	}
	configSolePolicyAdminException := false
	if repo.IsConfigRepo {
		reviews, err := s.store.ListWorkItemReviews(ctx, pr.ID)
		if err != nil {
			return model.WorkItem{}, wrapWorkItemStorage(err)
		}
		activeAdmins, err := s.activePolicyAdminUserIDs(ctx, compiled, project)
		if err != nil {
			return model.WorkItem{}, err
		}
		effective, err := s.effectiveApprovalPolicyForProject(ctx, project.ID)
		if err != nil {
			return model.WorkItem{}, err
		}
		required := effective.Needed
		if required < 1 {
			required = 1
		}
		approved, soleException, validCount := evaluateConfigRepoApproval(
			reviews, pr.AuthorID, actor.ID, lastCheckinActorID, hasLastCheckinActor,
			sourceHead, activeAdmins, required,
		)
		if !approved {
			details := map[string]any{
				"required":            required,
				"valid":               validCount,
				"missing":             required - validCount,
				"ineligibleApprovals": 0,
				"defaulted":           effective.Defaulted,
			}
			if effective.Reason != "" {
				details["reason"] = effective.Reason
			}
			return model.WorkItem{}, model.NewErrorWithDetails("approval_required", "config repository pull request requires approved policy-admin reviews", details)
		}
		configSolePolicyAdminException = soleException
	} else {
		approved, blockers, err := s.evaluateNormalRepoApproval(ctx, repo, project, pr, sourceHead)
		if err != nil {
			return model.WorkItem{}, err
		}
		if !approved {
			return model.WorkItem{}, model.NewErrorWithDetails("approval_required", "pull request requires additional valid approvals", blockers)
		}
	}
	now := time.Now().UTC()
	repoWorkflowApplied := false
	var repoBefore, repoWorking map[string]json.RawMessage
	var repoRuleEvents []audit.Event
	if targetBranch == repo.DefaultBranch {
		repoBefore, err = s.loadEffectiveRepoMetadata(ctx, repo.ID, compiled)
		if err != nil {
			return model.WorkItem{}, err
		}
		repoWorking = copyRawMap(repoBefore)
		_, repoRuleEvents, err = s.evaluateRepoWorkflowRules(ctx, wctx, "pr.merged", repoWorking, actor, meta, now, false, &pr)
		if err != nil {
			return model.WorkItem{}, err
		}
		repoWorkflowApplied = true
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	baseHead, err := gitstore.MergeBase(ctx, repoDir, targetHead, sourceHead)
	if err != nil {
		return model.WorkItem{}, model.NewError("storage_failed", "compute merge base failed")
	}
	if baseHead == "" {
		return model.WorkItem{}, model.NewErrorWithDetails("merge_conflict", "source and target branches have no common ancestor", map[string]any{
			"conflicts": []model.MergeConflict{{Path: "", Kind: "branch", Reason: "no_merge_base"}},
		})
	}

	mergeCommit := targetHead
	mergeType := "already_merged"
	objects := []store.CheckinObject{}
	conflictResolution := ""
	switch {
	case baseHead == sourceHead:
		// Source is already an ancestor of target; no target changes.
		mergeType = "already_merged"
		mergeCommit = targetHead
	case baseHead == targetHead:
		// Fast-forward target to source head.
		if err := gitstore.UpdateRefCAS(ctx, repoDir, targetBranch, sourceHead, targetHead); err != nil {
			currentHead, _, _ := gitstore.Head(ctx, repoDir, targetBranch)
			return model.WorkItem{}, staleBaseError(currentHead, nil)
		}
		mergeCommit = sourceHead
		mergeType = "fast_forward"
	default:
		changes, mergedObjects, conflicts, err := s.planHybridMerge(ctx, repoDir, baseHead, targetHead, sourceHead, resolution)
		if err != nil {
			return model.WorkItem{}, err
		}
		if len(conflicts) > 0 {
			return model.WorkItem{}, model.NewErrorWithDetails("merge_conflict", "pull request has merge conflicts; provide resolution source or target", map[string]any{
				"conflicts": conflicts,
			})
		}
		if len(changes) == 0 {
			mergeCommit = targetHead
			mergeType = "already_merged"
		} else {
			commitSHA, _, err := gitstore.BuildCommit(ctx, gitstore.BuildCommitParams{
				RepoDir:        repoDir,
				Parents:        []string{targetHead, sourceHead},
				IdempotencyKey: fmt.Sprintf("pr-%d-release", pr.Number),
				Message:        fmt.Sprintf("release: PR #%d %s -> %s", pr.Number, sourceBranch, targetBranch),
				AuthorDate:     now,
				Changes:        changes,
			})
			if err != nil {
				return model.WorkItem{}, model.NewError("storage_failed", "construct merge commit failed")
			}
			if err := gitstore.UpdateRefCAS(ctx, repoDir, targetBranch, commitSHA, targetHead); err != nil {
				currentHead, _, _ := gitstore.Head(ctx, repoDir, targetBranch)
				return model.WorkItem{}, staleBaseError(currentHead, nil)
			}
			mergeCommit = commitSHA
			mergeType = "three_way"
			objects = mergedObjects
			if resolution != "" {
				conflictResolution = resolution
			}
		}
	}

	// Automatic source branch cleanup after successful target update.
	if err := gitstore.DeleteRefCAS(ctx, repoDir, sourceBranch, sourceHead); err != nil {
		return model.WorkItem{}, model.NewError("storage_failed", "delete source branch failed")
	}
	closedAt := now.Format(time.RFC3339Nano)
	if err := s.store.ReleaseWorkItem(ctx, store.ReleaseWorkItemParams{
		WorkItemID: pr.ID, RepoID: repo.ID, Number: pr.Number, HeadSHA: sourceHead,
		ClosedAt: closedAt, UpdatedAt: now, Objects: objects,
		ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress,
		ConflictResolution: conflictResolution, MergeCommitSHA: mergeCommit,
		TargetBranch: targetBranch, SourceBranch: sourceBranch,
		TargetHeadSHA: targetHead, SourceHeadSHA: sourceHead, MergeType: mergeType,
		SolePolicyAdminException: configSolePolicyAdminException,
	}); err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	if repo.IsConfigRepo {
		if _, err := s.compileConfigRepoCommit(ctx, repo.ProjectID, repo.ID, mergeCommit, actor.ID, meta); err != nil {
			return model.WorkItem{}, err
		}
	}
	if repoWorkflowApplied {
		if err := s.commitRepoMetadataChanges(ctx, repo, repoBefore, repoWorking, repoRuleEvents, actor.ID, meta, now); err != nil {
			return model.WorkItem{}, err
		}
	}
	reloaded, err := s.store.GetWorkItemByNumber(ctx, repo.ID, pr.Number)
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	released, err := s.hydrateWorkItem(ctx, reloaded)
	if err != nil {
		return model.WorkItem{}, err
	}
	if len(workflowOutcome.ChangedFields) > 0 || len(workflowOutcome.Events) > 0 {
		released, err = s.applyIssuePRWorkflowOutcome(ctx, wctx, released, workflowOutcome, now)
		if err != nil {
			return model.WorkItem{}, err
		}
	}
	s.enqueueNotificationBestEffort(ctx, NotificationEvent{
		ProjectID: repo.ProjectID, RepoID: repo.ID, ActorID: actor.ID,
		EventType: "pr.merged", TargetType: "work_item", TargetID: strconv.Itoa(released.Number),
		WorkItemNumber: released.Number,
		Summary:        fmt.Sprintf("merged PR #%d into %s", released.Number, targetBranch),
		Diff: map[string]any{
			"state": "released", "merge_commit_sha": mergeCommit, "merge_type": mergeType,
			"source_branch": sourceBranch, "target_branch": targetBranch,
		},
	}, now)
	return released, nil
}
