package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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

const (
	gitSizeWorkerPollInterval = 500 * time.Millisecond
	gitSizeInitialRetryDelay  = time.Minute
	gitSizeMaxRetryDelay      = time.Hour
)

func gitSizeRetryDelay(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	delay := gitSizeInitialRetryDelay
	for i := 1; i < failures; i++ {
		if delay >= gitSizeMaxRetryDelay/2 {
			return gitSizeMaxRetryDelay
		}
		delay *= 2
	}
	if delay > gitSizeMaxRetryDelay {
		return gitSizeMaxRetryDelay
	}
	return delay
}

type gitSizeRetryState struct {
	Failures int
	Mark     int64
	Next     time.Time
}

type gitSizeRetryTracker struct {
	now    func() time.Time
	states map[int64]gitSizeRetryState
}

func newGitSizeRetryTracker(now func() time.Time) *gitSizeRetryTracker {
	if now == nil {
		now = time.Now
	}
	return &gitSizeRetryTracker{now: now, states: map[int64]gitSizeRetryState{}}
}

func (t *gitSizeRetryTracker) ready(repo store.MarkedRepositorySize) bool {
	state, ok := t.states[repo.ID]
	if !ok {
		return true
	}
	if state.Mark != repo.Mark {
		delete(t.states, repo.ID)
		return true
	}
	return !t.now().UTC().Before(state.Next)
}

func (t *gitSizeRetryTracker) recordFailure(repo store.MarkedRepositorySize) {
	state := t.states[repo.ID]
	if state.Mark != repo.Mark {
		state = gitSizeRetryState{}
	}
	state.Mark = repo.Mark
	state.Failures++
	state.Next = t.now().UTC().Add(gitSizeRetryDelay(state.Failures))
	t.states[repo.ID] = state
}

func (t *gitSizeRetryTracker) recordSuccess(repoID int64) {
	delete(t.states, repoID)
}

func (s *Service) measureRepositoryDiskUsage(ctx context.Context, repoID int64) (int64, error) {
	repoDir := gitstore.BarePath(s.gitRoot, repoID)
	if _, err := os.Stat(repoDir); err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	return gitstore.RepositoryDiskUsage(ctx, repoDir)
}

// MeasureMarkedRepositories runs one synchronous pass over marked
// repositories. Failures are logged and leave the repository marked.
func (s *Service) MeasureMarkedRepositories(ctx context.Context) error {
	if s.store == nil {
		return nil
	}
	repos, err := s.store.ListMarkedRepositories(ctx)
	if err != nil {
		slog.Warn("list repositories needing size measurement failed", "error", err)
		return err
	}
	for _, repo := range repos {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		size, measureErr := s.measureRepositoryDiskUsage(ctx, repo.ID)
		if measureErr != nil {
			slog.Warn("repository git size measurement failed", "repo_id", repo.ID, "error", measureErr)
			continue
		}
		if _, storeErr := s.store.StoreRepositoryGitSize(ctx, repo.ID, size, repo.Mark); storeErr != nil {
			slog.Warn("store repository git size failed", "repo_id", repo.ID, "error", storeErr)
		}
	}
	return nil
}

// StartGitSizeWorker starts the single background worker that measures marked
// repositories one after another, including repositories marked by a previous
// process before startup.
func (s *Service) StartGitSizeWorker(ctx context.Context) {
	s.gitSizeWorkerWG.Add(1)
	go func() {
		defer s.gitSizeWorkerWG.Done()
		s.runGitSizeWorker(ctx)
	}()
}

// WaitGitSizeWorker waits until the background measurement worker exits.
func (s *Service) WaitGitSizeWorker() {
	s.gitSizeWorkerWG.Wait()
}

func (s *Service) runGitSizeWorker(ctx context.Context) {
	if s.store == nil {
		return
	}
	tracker := newGitSizeRetryTracker(time.Now)
	for {
		repos, err := s.store.ListMarkedRepositories(ctx)
		if err != nil {
			if ctx.Err() == nil {
				slog.Warn("list repositories needing size measurement failed", "error", err)
			}
		} else {
			for _, repo := range repos {
				if ctx.Err() != nil {
					return
				}
				if !tracker.ready(repo) {
					continue
				}
				size, measureErr := s.measureRepositoryDiskUsage(ctx, repo.ID)
				if measureErr != nil {
					if ctx.Err() == nil {
						slog.Warn("repository git size measurement failed", "repo_id", repo.ID, "error", measureErr)
					}
					tracker.recordFailure(repo)
					continue
				}
				stored, storeErr := s.store.StoreRepositoryGitSize(ctx, repo.ID, size, repo.Mark)
				if storeErr != nil {
					if ctx.Err() == nil {
						slog.Warn("store repository git size failed", "repo_id", repo.ID, "error", storeErr)
					}
					tracker.recordFailure(repo)
					continue
				}
				if !stored {
					// A change arrived while measuring; the new mark stays pending
					// and is tried immediately on the next pass.
					continue
				}
				tracker.recordSuccess(repo.ID)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(gitSizeWorkerPollInterval):
		}
	}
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
