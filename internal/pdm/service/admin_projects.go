package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

// AdminUpdateProjectInput carries optional admin project management fields.
// Nil pointers leave fields unchanged; Set flags distinguish explicit null
// limits.
type AdminUpdateProjectInput struct {
	Name              *string       `json:"name,omitempty"`
	Visibility        *string       `json:"visibility,omitempty"`
	OwnerID           *int64        `json:"owner_id,omitempty"`
	StorageLimitBytes OptionalLimit `json:"storage_limit_bytes"`
	MaxRepositories   OptionalLimit `json:"max_repositories"`
}

// OptionalLimit distinguishes an omitted JSON numeric limit from explicit null.
type OptionalLimit struct {
	Set   bool
	Value *int64
}

// UnmarshalJSON accepts a whole number or null and rejects fractional numbers.
func (o *OptionalLimit) UnmarshalJSON(data []byte) error {
	return unmarshalOptionalWholeInt(data, &o.Set, &o.Value, "limit")
}

func unmarshalOptionalWholeInt(data []byte, set *bool, target **int64, label string) error {
	*set = true
	trimmed := bytes.TrimSpace(data)
	if string(trimmed) == "null" {
		*target = nil
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var raw any
	if err := decoder.Decode(&raw); err != nil {
		return errors.New(label + " must be a whole number or null")
	}
	number, ok := raw.(json.Number)
	if !ok {
		return errors.New(label + " must be a whole number or null")
	}
	text := number.String()
	if strings.ContainsAny(text, ".eE") {
		return errors.New(label + " must be a whole number or null")
	}
	value, err := json.Number(text).Int64()
	if err != nil {
		return errors.New(label + " must be a whole number or null")
	}
	*target = &value
	return nil
}

// AdminReleaseRepositoryLocksInput is the request body for releasing a user's
// checked-out locks in one repository.
type AdminReleaseRepositoryLocksInput struct {
	UserID int64 `json:"user_id"`
}

func (s *Service) repositoryGitSize(ctx context.Context, repoID int64) (int64, error) {
	repoDir := gitstore.BarePath(s.gitRoot, repoID)
	if _, err := os.Stat(repoDir); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	return gitstore.ReachableObjectSize(ctx, repoDir)
}

func (s *Service) syncRepositorySize(ctx context.Context, repoID int64, gitSize int64, touchChange bool, now time.Time) error {
	if err := s.store.UpdateRepositorySize(ctx, repoID, gitSize, touchChange, now); err != nil {
		return model.NewError("storage_failed", "update repository size failed")
	}
	return nil
}

func (s *Service) refreshRepositorySize(ctx context.Context, repoID int64, touchChange bool, now time.Time) error {
	gitSize, err := s.repositoryGitSize(ctx, repoID)
	if err != nil {
		return model.NewError("storage_failed", "measure repository size failed")
	}
	return s.syncRepositorySize(ctx, repoID, gitSize, touchChange, now)
}

func (s *Service) backfillRepositorySizes() int64 {
	if s.store == nil {
		return 0
	}
	ctx := context.Background()
	ids, err := s.store.RepositoryIDsNeedingGitSize(ctx)
	if err != nil || len(ids) == 0 {
		return 0
	}
	var measured int64
	for _, id := range ids {
		repoDir := gitstore.BarePath(s.gitRoot, id)
		if _, statErr := os.Stat(repoDir); statErr != nil {
			continue
		}
		size, sizeErr := gitstore.ReachableObjectSize(ctx, repoDir)
		if sizeErr != nil {
			continue
		}
		if err := s.store.BackfillRepositorySize(ctx, id, size); err != nil {
			continue
		}
		measured++
	}
	_ = s.store.MarkMissingGitSizesZero(ctx)
	return measured
}

// ListAdminProjects returns admin project summaries sorted by name with total.
func (s *Service) ListAdminProjects(ctx context.Context, actor model.User, limit, offset int) (model.AdminProjectList, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminProjectList{}, model.ErrForbidden
	}
	if limit < 0 || offset < 0 || limit > 1000 {
		return model.AdminProjectList{}, model.NewError("invalid_request", "limit must be 0..1000 and offset non-negative")
	}
	if limit == 0 {
		limit = 50
	}
	projects, total, err := s.store.ListAdminProjects(ctx, limit, offset, time.Now().UTC())
	if err != nil {
		return model.AdminProjectList{}, model.NewError("storage_failed", "list admin projects failed")
	}
	if projects == nil {
		projects = []model.AdminProjectSummary{}
	}
	return model.AdminProjectList{Projects: projects, Total: total}, nil
}

// GetAdminProjectDetail returns one admin project detail with current approval
// counts and repository list.
func (s *Service) GetAdminProjectDetail(ctx context.Context, actor model.User, projectSlug string) (model.AdminProjectDetail, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminProjectDetail{}, model.ErrForbidden
	}
	detail, err := s.store.GetAdminProjectDetail(ctx, projectSlug, time.Now().UTC())
	if err != nil {
		if model.Code(err) == "not_found" {
			return model.AdminProjectDetail{}, model.ErrNotFound
		}
		return model.AdminProjectDetail{}, model.NewError("storage_failed", "load admin project detail failed")
	}
	policy, err := s.effectiveApprovalPolicyForProject(ctx, detail.ID)
	if err != nil {
		return model.AdminProjectDetail{}, err
	}
	detail.Approvals = policy.Needed
	detail.AskAgain = policy.AskAgain
	if detail.RepositoryList == nil {
		detail.RepositoryList = []model.AdminProjectRepository{}
	}
	return detail, nil
}

// AdminUpdateProject applies project name, visibility, owner, and limit updates
// atomically as an instance admin and returns the updated detail.
func (s *Service) AdminUpdateProject(ctx context.Context, actor model.User, projectSlug string, input AdminUpdateProjectInput, meta RequestMeta) (model.AdminProjectDetail, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminProjectDetail{}, model.ErrForbidden
	}
	if input.Name == nil && input.Visibility == nil && input.OwnerID == nil &&
		!input.StorageLimitBytes.Set && !input.MaxRepositories.Set {
		return model.AdminProjectDetail{}, model.NewError("invalid_request", "at least one field is required")
	}
	project, err := s.store.GetProjectBySlug(ctx, projectSlug)
	if err != nil {
		if model.Code(err) == "not_found" {
			return model.AdminProjectDetail{}, model.ErrNotFound
		}
		return model.AdminProjectDetail{}, model.NewError("storage_failed", "load project failed")
	}
	params := store.AdminUpdateProjectParams{
		ProjectID: project.ID, Name: input.Name, OwnerID: input.OwnerID,
		SetStorageLimit: input.StorageLimitBytes.Set, StorageLimitBytes: input.StorageLimitBytes.Value,
		SetMaxRepositories: input.MaxRepositories.Set, MaxRepositories: input.MaxRepositories.Value,
		ActorID: actor.ID, Origin: normalizeMetaOrigin(meta), IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	}
	if input.Visibility != nil {
		visibility, err := model.ParseVisibility(*input.Visibility)
		if err != nil {
			return model.AdminProjectDetail{}, err
		}
		params.Visibility = &visibility
	}
	if _, err := s.store.AdminUpdateProject(ctx, params); err != nil {
		if model.Code(err) != "" {
			return model.AdminProjectDetail{}, err
		}
		return model.AdminProjectDetail{}, model.NewError("storage_failed", "update project failed")
	}
	return s.GetAdminProjectDetail(ctx, actor, projectSlug)
}

// AdminReleaseRepositoryLocks releases all active locks of one user in one
// repository, selected by project and repository slugs.
func (s *Service) AdminReleaseRepositoryLocks(ctx context.Context, actor model.User, projectSlug, repoSlug string, input AdminReleaseRepositoryLocksInput, meta RequestMeta) error {
	if !actor.IsInstanceAdmin {
		return model.ErrForbidden
	}
	if input.UserID <= 0 {
		return model.NewError("invalid_request", "user_id must be a positive user id")
	}
	repo, err := s.store.GetRepositoryBySlug(ctx, projectSlug, repoSlug)
	if err != nil {
		if model.Code(err) == "not_found" {
			return model.ErrNotFound
		}
		return model.NewError("storage_failed", "load repository failed")
	}
	err = s.store.ReleaseRepositoryUserLocks(ctx, store.ReleaseRepositoryUserLocksParams{
		RepoID: repo.ID, UserID: input.UserID, ActorID: actor.ID,
		Origin: normalizeMetaOrigin(meta), IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		if model.Code(err) != "" {
			return err
		}
		return model.NewError("storage_failed", "release repository locks failed")
	}
	return nil
}
