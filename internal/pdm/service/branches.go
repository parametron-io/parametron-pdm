package service

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
)

// CreateBranchInput is the API input for creating a branch.
type CreateBranchInput struct {
	Name       string `json:"name"`
	StartPoint string `json:"start_point,omitempty"`
}

// BranchListResult is the deterministic branch list response.
type BranchListResult struct {
	RepoID   int64          `json:"repo_id"`
	Branches []model.Branch `json:"branches"`
}

// DeleteBranchResult reports a deleted branch and its previous head commit.
type DeleteBranchResult struct {
	RepoID                int64  `json:"repo_id"`
	Name                  string `json:"name"`
	Deleted               bool   `json:"deleted"`
	PreviousHeadCommitSHA string `json:"previous_head_commit_sha"`
}

func normalizeMetaOrigin(meta RequestMeta) audit.Origin {
	if meta.Origin == audit.OriginStudio || meta.Origin == audit.OriginRunner || meta.Origin == audit.OriginAPI {
		return meta.Origin
	}
	return audit.OriginAPI
}

// ListBranches returns repository branches in deterministic name order,
// including the logical default branch even when the repository is unborn.
func (s *Service) ListBranches(ctx context.Context, actor model.User, repoID int64) (BranchListResult, error) {
	repo, _, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return BranchListResult{}, err
	}
	if !decision.allows(PermissionRepoRead) {
		return BranchListResult{}, model.ErrForbidden
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	refs, err := gitstore.ListBranches(ctx, repoDir)
	if err != nil {
		return BranchListResult{}, model.NewError("storage_failed", "list branches failed")
	}
	branches := make([]model.Branch, 0, len(refs)+1)
	hasDefault := false
	for _, ref := range refs {
		isDefault := ref.Name == repo.DefaultBranch
		if isDefault {
			hasDefault = true
		}
		branches = append(branches, model.Branch{Name: ref.Name, HeadCommitSHA: ref.Commit, Default: isDefault})
	}
	if !hasDefault {
		branches = append(branches, model.Branch{Name: repo.DefaultBranch, Default: true})
	}
	sort.Slice(branches, func(i, j int) bool { return branches[i].Name < branches[j].Name })
	return BranchListResult{RepoID: repo.ID, Branches: branches}, nil
}

// GetBranch returns one branch with its current head commit.
func (s *Service) GetBranch(ctx context.Context, actor model.User, repoID int64, name string) (model.Branch, error) {
	if err := model.ValidateBranchName(name); err != nil {
		return model.Branch{}, err
	}
	repo, _, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return model.Branch{}, err
	}
	if !decision.allows(PermissionRepoRead) {
		return model.Branch{}, model.ErrForbidden
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	head, exists, err := gitstore.Head(ctx, repoDir, name)
	if err != nil {
		return model.Branch{}, model.NewError("storage_failed", "read branch head failed")
	}
	isDefault := name == repo.DefaultBranch
	if !exists && !isDefault {
		return model.Branch{}, model.ErrBranchNotFound
	}
	return model.Branch{Name: name, HeadCommitSHA: head, Default: isDefault}, nil
}

func (s *Service) resolveBranchStartCommit(
	ctx context.Context,
	repo model.Repository,
	repoDir, startPoint string,
) (string, error) {
	if startPoint == "" {
		head, exists, err := gitstore.Head(ctx, repoDir, repo.DefaultBranch)
		if err != nil {
			return "", model.NewError("storage_failed", "read default branch head failed")
		}
		if !exists {
			return "", model.ErrInvalidBranchStart
		}
		return head, nil
	}
	startCommit := ""
	if model.ValidateBranchName(startPoint) == nil {
		head, exists, err := gitstore.Head(ctx, repoDir, startPoint)
		if err != nil {
			return "", model.NewError("storage_failed", "read start branch head failed")
		}
		if exists {
			startCommit = head
		}
	}
	if startCommit == "" && baseCommitPattern.MatchString(startPoint) {
		exists, err := gitstore.CommitExists(ctx, repoDir, startPoint)
		if err != nil {
			return "", model.NewError("storage_failed", "check start commit failed")
		}
		if exists {
			startCommit = startPoint
		}
	}
	if startCommit == "" {
		return "", model.ErrInvalidBranchStart
	}
	return startCommit, nil
}

func (s *Service) hasPendingMergeIntentForBranchName(ctx context.Context, repoID int64, name string) (bool, error) {
	sourcePending, err := s.store.HasPendingMergeIntentForBranch(ctx, repoID, name)
	if err != nil {
		return false, model.NewError("storage_failed", "check pending merge intent failed")
	}
	if sourcePending {
		return true, nil
	}
	targetPending, err := s.store.HasPendingMergeIntentForTargetBranch(ctx, repoID, name)
	if err != nil {
		return false, model.NewError("storage_failed", "check pending merge intent failed")
	}
	return targetPending, nil
}

// branchNameConflict returns a deterministic existing branch that conflicts
// with name as an exact match or Git ref namespace prefix (m1 vs m1/sub).
func (s *Service) branchNameConflict(ctx context.Context, repoDir, name string) (string, error) {
	refs, err := gitstore.ListBranches(ctx, repoDir)
	if err != nil {
		return "", model.NewError("storage_failed", "list branches failed")
	}
	names := make([]string, 0, len(refs))
	for _, ref := range refs {
		names = append(names, ref.Name)
	}
	sort.Strings(names)
	for _, existing := range names {
		if existing == name || strings.HasPrefix(existing, name+"/") || strings.HasPrefix(name, existing+"/") {
			return existing, nil
		}
	}
	return "", nil
}

func branchConflictError(name, conflicting string) error {
	if conflicting == name {
		return model.ErrBranchExists
	}
	return model.NewErrorWithDetails("branch_exists",
		fmt.Sprintf("branch %q conflicts with existing branch %q", name, conflicting),
		map[string]any{"branch": name, "conflictingBranch": conflicting})
}

// CreateBranch creates a branch from an optional start point (branch name or
// commit SHA; defaults to the default branch head) using ref CAS.
func (s *Service) CreateBranch(
	ctx context.Context,
	actor model.User,
	repoID int64,
	input CreateBranchInput,
	meta RequestMeta,
) (model.Branch, error) {
	name := strings.TrimSpace(input.Name)
	if err := model.ValidateBranchName(name); err != nil {
		return model.Branch{}, err
	}
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return model.Branch{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, repo, PermissionRepoWrite); err != nil {
		return model.Branch{}, err
	}
	if name == repo.DefaultBranch {
		return model.Branch{}, model.ErrBranchExists
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	unlock := s.locks.lock(fmt.Sprintf("%d/%s", repo.ID, name))
	defer unlock()
	pendingMerge, err := s.hasPendingMergeIntentForBranchName(ctx, repo.ID, name)
	if err != nil {
		return model.Branch{}, err
	}
	if pendingMerge {
		return model.Branch{}, model.ErrMergeInProgress
	}
	if conflicting, err := s.branchNameConflict(ctx, repoDir, name); err != nil {
		return model.Branch{}, err
	} else if conflicting != "" {
		return model.Branch{}, branchConflictError(name, conflicting)
	}

	startPoint := strings.TrimSpace(input.StartPoint)
	startCommit, err := s.resolveBranchStartCommit(ctx, repo, repoDir, startPoint)
	if err != nil {
		return model.Branch{}, err
	}
	if err := gitstore.UpdateRefCAS(ctx, repoDir, name, startCommit, ""); err != nil {
		if conflicting, conflictErr := s.branchNameConflict(ctx, repoDir, name); conflictErr == nil && conflicting != "" {
			return model.Branch{}, branchConflictError(name, conflicting)
		}
		return model.Branch{}, model.NewError("storage_failed", "create branch failed")
	}
	if err := s.store.RecordAuditEvent(ctx, audit.Event{
		Action:    "repo.branch_created",
		ActorID:   audit.Ptr(actor.ID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(repo.ID),
		Origin:    normalizeMetaOrigin(meta),
		IPAddress: meta.IPAddress,
		Metadata: map[string]any{
			"branch":         name,
			"startBranch":    startPoint,
			"startCommitSha": startCommit,
			"defaultBranch":  repo.DefaultBranch,
		},
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		return model.Branch{}, model.NewError("storage_failed", "record branch audit failed")
	}
	return model.Branch{Name: name, HeadCommitSHA: startCommit, Default: false}, nil
}

// DeleteBranch deletes a non-default branch with ref CAS and prepared-intent
// safety. The default branch is protected.
func (s *Service) DeleteBranch(
	ctx context.Context,
	actor model.User,
	repoID int64,
	name string,
	meta RequestMeta,
) (DeleteBranchResult, error) {
	if err := model.ValidateBranchName(name); err != nil {
		return DeleteBranchResult{}, err
	}
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return DeleteBranchResult{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, repo, PermissionRepoWrite); err != nil {
		return DeleteBranchResult{}, err
	}
	if name == repo.DefaultBranch {
		return DeleteBranchResult{}, model.ErrDefaultBranchProtected
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	unlock := s.locks.lock(fmt.Sprintf("%d/%s", repo.ID, name))
	defer unlock()
	head, exists, err := gitstore.Head(ctx, repoDir, name)
	if err != nil {
		return DeleteBranchResult{}, model.NewError("storage_failed", "read branch head failed")
	}
	if !exists {
		return DeleteBranchResult{}, model.ErrBranchNotFound
	}
	hasPrepared, err := s.store.HasPreparedCheckinIntentForBranch(ctx, repo.ID, name)
	if err != nil {
		return DeleteBranchResult{}, model.NewError("storage_failed", "check branch prepared intents failed")
	}
	if hasPrepared {
		return DeleteBranchResult{}, model.ErrBranchInUse
	}
	pendingMerge, err := s.store.HasPendingMergeIntentForBranch(ctx, repo.ID, name)
	if err != nil {
		return DeleteBranchResult{}, model.NewError("storage_failed", "check pending merge intent failed")
	}
	if pendingMerge {
		return DeleteBranchResult{}, model.ErrMergeInProgress
	}
	pendingTargetMerge, err := s.store.HasPendingMergeIntentForTargetBranch(ctx, repo.ID, name)
	if err != nil {
		return DeleteBranchResult{}, model.NewError("storage_failed", "check pending merge intent failed")
	}
	if pendingTargetMerge {
		return DeleteBranchResult{}, model.ErrMergeInProgress
	}
	if err := gitstore.DeleteRefCAS(ctx, repoDir, name, head); err != nil {
		if _, stillExists, headErr := gitstore.Head(ctx, repoDir, name); headErr == nil && !stillExists {
			return DeleteBranchResult{}, model.ErrBranchNotFound
		}
		return DeleteBranchResult{}, model.NewError("storage_failed", "delete branch failed")
	}
	now := time.Now().UTC()
	if err := s.refreshRepositorySize(ctx, repo.ID, false, now); err != nil {
		return DeleteBranchResult{}, err
	}
	if err := s.store.RecordAuditEvent(ctx, audit.Event{
		Action:    "repo.branch_deleted",
		ActorID:   audit.Ptr(actor.ID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(repo.ID),
		Origin:    normalizeMetaOrigin(meta),
		IPAddress: meta.IPAddress,
		Metadata: map[string]any{
			"branch":                name,
			"previousHeadCommitSha": head,
		},
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		return DeleteBranchResult{}, model.NewError("storage_failed", "record branch audit failed")
	}
	return DeleteBranchResult{RepoID: repo.ID, Name: name, Deleted: true, PreviousHeadCommitSHA: head}, nil
}
