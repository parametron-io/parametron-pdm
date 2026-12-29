package service

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

func sortedReviewIDList(ids []int64) []int64 {
	out := append([]int64(nil), ids...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

func hasNewCurrentHeadBlockers(currentIDs, previousIDs []int64) bool {
	previous := make(map[int64]struct{}, len(previousIDs))
	for _, id := range previousIDs {
		previous[id] = struct{}{}
	}
	for _, id := range currentIDs {
		if _, seen := previous[id]; !seen {
			return true
		}
	}
	return false
}

// RequestPullRequestReview lets the PR author ask reviewers to review again
// after pushing a new source-branch commit. It dismisses only outstanding valid
// changes_requested reviews targeting older commits while keeping current-head
// requests blocking, never modifies historical review rows, and never creates
// approvals or changes approval counting/ask_again behavior.
func (s *Service) RequestPullRequestReview(
	ctx context.Context,
	actor model.User,
	repoID int64,
	number int,
	meta RequestMeta,
) (model.PullRequestReviewRequest, error) {
	loadedActor, err := s.store.GetUserByID(ctx, actor.ID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return model.PullRequestReviewRequest{}, model.ErrForbidden
		}
		return model.PullRequestReviewRequest{}, model.NewError("storage_failed", "load requesting user failed")
	}
	if loadedActor.Disabled {
		return model.PullRequestReviewRequest{}, model.ErrForbidden
	}
	wctx, err := s.loadWorkItemContext(ctx, loadedActor, repoID, PermissionWorkItemsWrite)
	if err != nil {
		return model.PullRequestReviewRequest{}, err
	}
	repo := wctx.repo
	if number <= 0 {
		return model.PullRequestReviewRequest{}, model.ErrWorkItemNotFound
	}
	pr, err := s.store.GetWorkItemByNumber(ctx, repo.ID, number)
	if err != nil {
		return model.PullRequestReviewRequest{}, wrapWorkItemStorage(err)
	}
	if pr.Kind != "pr" {
		return model.PullRequestReviewRequest{}, model.NewErrorWithDetails("invalid_pull_request", "work item is not a pull request", map[string]any{"number": number})
	}
	if pr.AuthorID != loadedActor.ID {
		return model.PullRequestReviewRequest{}, model.ErrForbidden
	}
	if pr.State != "open" {
		return model.PullRequestReviewRequest{}, model.NewErrorWithDetails("invalid_work_item_state", "only open pull requests can request review", map[string]any{"state": pr.State})
	}
	sourceBranch := strings.TrimSpace(pr.SourceBranch)
	if err := model.ValidateBranchName(sourceBranch); err != nil {
		return model.PullRequestReviewRequest{}, err
	}
	unlock := s.locks.lock(fmt.Sprintf("%d/%s", repo.ID, sourceBranch))
	defer unlock()

	// Head check, PR state re-read, dismissal computation, and persistence all
	// happen under the same per-branch lock as check-in and merge.
	pr, err = s.store.GetWorkItemByNumber(ctx, repo.ID, number)
	if err != nil {
		return model.PullRequestReviewRequest{}, wrapWorkItemStorage(err)
	}
	if pr.Kind != "pr" {
		return model.PullRequestReviewRequest{}, model.NewErrorWithDetails("invalid_pull_request", "work item is not a pull request", map[string]any{"number": number})
	}
	if pr.AuthorID != loadedActor.ID {
		return model.PullRequestReviewRequest{}, model.ErrForbidden
	}
	if pr.State != "open" {
		return model.PullRequestReviewRequest{}, model.NewErrorWithDetails("invalid_work_item_state", "only open pull requests can request review", map[string]any{"state": pr.State})
	}
	sourceHead, exists, err := s.liveBranchHead(ctx, repo, sourceBranch)
	if err != nil {
		return model.PullRequestReviewRequest{}, err
	}
	if !exists || sourceHead == "" {
		return model.PullRequestReviewRequest{}, model.NewErrorWithDetails("branch_not_found", "source branch does not exist or has no commits", map[string]any{"branch": sourceBranch})
	}
	blockers, err := s.outstandingChangesRequested(ctx, repo, pr)
	if err != nil {
		return model.PullRequestReviewRequest{}, err
	}
	dismissIDs := make([]int64, 0)
	currentHeadIDs := make([]int64, 0)
	currentHeadDetails := make([]map[string]any, 0)
	for _, blocker := range blockers {
		if blocker.CommitSHA == sourceHead {
			currentHeadIDs = append(currentHeadIDs, blocker.ReviewID)
			currentHeadDetails = append(currentHeadDetails, map[string]any{
				"reviewerId": blocker.ReviewerID, "reviewerUsername": blocker.ReviewerUsername, "commitSha": blocker.CommitSHA,
			})
			continue
		}
		dismissIDs = append(dismissIDs, blocker.ReviewID)
	}
	if len(dismissIDs) == 0 {
		existing, found, err := s.store.GetWorkItemReviewRequestBySourceHead(ctx, pr.ID, sourceHead)
		if err != nil {
			return model.PullRequestReviewRequest{}, model.NewError("storage_failed", "load existing review request failed")
		}
		if found {
			if hasNewCurrentHeadBlockers(currentHeadIDs, existing.RemainingCurrentHeadReviewIDs) {
				return model.PullRequestReviewRequest{}, model.NewErrorWithDetails(
					"new_commit_required",
					"a new source-branch commit is required before requesting review again",
					map[string]any{
						"sourceHead": sourceHead, "currentHeadReviewIds": currentHeadIDs, "blockers": currentHeadDetails,
					},
				)
			}
			return existing, nil
		}
		if len(currentHeadIDs) > 0 {
			return model.PullRequestReviewRequest{}, model.NewErrorWithDetails(
				"new_commit_required",
				"a new source-branch commit is required before requesting review again",
				map[string]any{
					"sourceHead": sourceHead, "currentHeadReviewIds": currentHeadIDs, "blockers": currentHeadDetails,
				},
			)
		}
	}
	dismissIDs = sortedReviewIDList(dismissIDs)
	currentHeadIDs = sortedReviewIDList(currentHeadIDs)
	now := time.Now().UTC()
	request, err := s.store.CreateWorkItemReviewRequest(ctx, store.CreateWorkItemReviewRequestParams{
		RepoID: repo.ID, WorkItemID: pr.ID, Number: pr.Number, RequestedBy: loadedActor.ID,
		SourceHead: sourceHead, DismissedReviewIDs: dismissIDs, RemainingCurrentHeadReviewIDs: currentHeadIDs,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		return model.PullRequestReviewRequest{}, wrapWorkItemStorage(err)
	}
	s.enqueueNotificationBestEffort(ctx, NotificationEvent{
		ProjectID: repo.ProjectID, RepoID: repo.ID, ActorID: loadedActor.ID,
		EventType: "pr.review_requested", TargetType: "work_item", TargetID: strconv.Itoa(pr.Number),
		WorkItemNumber: pr.Number,
		Summary:        fmt.Sprintf("requested review again for PR #%d", pr.Number),
		Diff: map[string]any{
			"source_head": sourceHead, "dismissed_count": len(dismissIDs), "requested_by": loadedActor.ID,
		},
	}, now)
	return request, nil
}
