package service

import (
	"context"
	"strings"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
)

// PullRequestDiffQuery carries pagination and exact path filtering for a pull
// request diff.
type PullRequestDiffQuery struct {
	Path   string
	Limit  int
	Offset int
}

// GetPullRequestDiff returns the changed files and text/binary-aware diff for
// a pull request using the same merge-base comparison point as merge readiness
// and release. Requires repository read permission.
func (s *Service) GetPullRequestDiff(ctx context.Context, actor model.User, repoID int64, number int, query PullRequestDiffQuery) (model.RepoDiffResult, error) {
	repo, err := s.authorizeRepoBrowse(ctx, actor, repoID)
	if err != nil {
		return model.RepoDiffResult{}, err
	}
	limit, offset, err := validateBrowsePagination(query.Limit, query.Offset, RepoDiffLimitDefault, RepoDiffLimitMax)
	if err != nil {
		return model.RepoDiffResult{}, err
	}
	filterPath, err := validateBrowseQueryPath(strings.TrimSpace(query.Path))
	if err != nil {
		return model.RepoDiffResult{}, err
	}
	if number <= 0 {
		return model.RepoDiffResult{}, model.ErrWorkItemNotFound
	}
	pr, err := s.store.GetWorkItemByNumber(ctx, repo.ID, number)
	if err != nil {
		return model.RepoDiffResult{}, wrapWorkItemStorage(err)
	}
	if pr.Kind != "pr" {
		return model.RepoDiffResult{}, model.ErrWorkItemNotFound
	}
	sourceBranch := strings.TrimSpace(pr.SourceBranch)
	targetBranch := strings.TrimSpace(pr.TargetBranch)
	if err := model.ValidateBranchName(sourceBranch); err != nil {
		return model.RepoDiffResult{}, err
	}
	if err := model.ValidateBranchName(targetBranch); err != nil {
		return model.RepoDiffResult{}, err
	}
	sourceHead, sourceExists, err := s.liveBranchHead(ctx, repo, sourceBranch)
	if err != nil {
		return model.RepoDiffResult{}, err
	}
	if !sourceExists || sourceHead == "" {
		return model.RepoDiffResult{}, model.NewErrorWithDetails("branch_not_found", "source branch does not exist or has no commits", map[string]any{"branch": sourceBranch})
	}
	targetHead, targetExists, err := s.liveBranchHead(ctx, repo, targetBranch)
	if err != nil {
		return model.RepoDiffResult{}, err
	}
	if !targetExists || targetHead == "" {
		return model.RepoDiffResult{}, model.NewErrorWithDetails("branch_not_found", "target branch does not exist or has no commits", map[string]any{"branch": targetBranch})
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	baseHead, err := gitstore.MergeBase(ctx, repoDir, targetHead, sourceHead)
	if err != nil {
		return model.RepoDiffResult{}, model.NewError("storage_failed", "compute merge base failed")
	}
	changes, err := gitstore.ListCommitFileChanges(ctx, repoDir, baseHead, sourceHead)
	if err != nil {
		return model.RepoDiffResult{}, model.NewError("storage_failed", "read pull request changes failed")
	}
	return s.buildRepoDiffFromChangeSet(ctx, repo, baseHead, sourceHead, changes, filterPath, limit, offset)
}
