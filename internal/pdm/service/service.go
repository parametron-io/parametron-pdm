// Package service implements PDM application flows over the store and bare Git
// storage.
package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/store"
)

// Service coordinates domain validation, persistence, object storage, and bare
// Git repository operations.
type Service struct {
	store         *store.Store
	gitRoot       string
	objects       objstore.Store
	presigner     *objstore.Presigner
	locks         *branchLocker
	pickSemaphore chan struct{}
}

// New builds a Service over the store, git root, object storage, and presigner.
func New(st *store.Store, gitRoot string, objects objstore.Store, presigner *objstore.Presigner) *Service {
	return &Service{
		store:         st,
		gitRoot:       gitRoot,
		objects:       objects,
		presigner:     presigner,
		locks:         newBranchLocker(),
		pickSemaphore: make(chan struct{}, 4),
	}
}

func newLockGroupID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate lock group id: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// RequestMeta carries request-origin context recorded in audit events.
type RequestMeta struct {
	Origin    audit.Origin
	IPAddress string
}

// CreateProjectInput is the raw API input for project creation.
type CreateProjectInput struct {
	Slug       string
	Name       string
	Visibility string
}

// CreateRepositoryInput is the raw API input for repository creation.
type CreateRepositoryInput struct {
	Slug       string
	Visibility string
}

// CreateProject validates input and creates a project owned by actor.
func (s *Service) CreateProject(
	ctx context.Context,
	actor model.User,
	input CreateProjectInput,
	meta RequestMeta,
) (model.Project, error) {
	if err := model.ValidateSlug(input.Slug); err != nil {
		return model.Project{}, err
	}
	if err := model.ValidateName(input.Name); err != nil {
		return model.Project{}, err
	}
	visibility, err := model.ParseVisibility(input.Visibility)
	if err != nil {
		return model.Project{}, err
	}
	created, err := s.store.CreateProject(ctx, store.CreateProjectParams{
		Slug:       input.Slug,
		Name:       strings.TrimSpace(input.Name),
		Visibility: visibility,
		OwnerID:    actor.ID,
		Origin:     meta.Origin,
		IPAddress:  meta.IPAddress,
	})
	if err != nil {
		return model.Project{}, err
	}
	return s.bootstrapProjectConfiguration(ctx, actor, created, meta)
}

// GetProject returns one project by slug.
func (s *Service) GetProject(ctx context.Context, slug string) (model.Project, error) {
	return s.store.GetProjectBySlug(ctx, slug)
}

// ListProjects returns all projects in deterministic order.
func (s *Service) ListProjects(ctx context.Context) ([]model.Project, error) {
	return s.store.ListProjects(ctx)
}

// CreateRepository validates input, creates the repository row, initializes its
// bare Git repository under <gitRoot>/<repo-id>.git on default branch main, and
// records the repo.created audit event.
func (s *Service) CreateRepository(
	ctx context.Context,
	actor model.User,
	projectSlug string,
	input CreateRepositoryInput,
	meta RequestMeta,
) (model.Repository, error) {
	if err := model.ValidateSlug(projectSlug); err != nil {
		return model.Repository{}, err
	}
	if err := model.ValidateSlug(input.Slug); err != nil {
		return model.Repository{}, err
	}
	visibility, err := model.ParseVisibility(input.Visibility)
	if err != nil {
		return model.Repository{}, err
	}

	createdPath := ""
	repository, err := s.store.CreateRepository(ctx, store.CreateRepositoryParams{
		ProjectSlug:   projectSlug,
		Slug:          input.Slug,
		DefaultBranch: "main",
		Visibility:    visibility,
		ActorID:       actor.ID,
		Origin:        meta.Origin,
		IPAddress:     meta.IPAddress,
	}, func(repoID int64) error {
		path, initErr := gitstore.InitBare(ctx, s.gitRoot, repoID, "main")
		if initErr != nil {
			return model.NewError("storage_failed", "bare git repository initialization failed")
		}
		createdPath = path
		return nil
	})
	if err != nil {
		if createdPath != "" {
			_ = os.RemoveAll(createdPath)
		}
		return model.Repository{}, err
	}
	return repository, nil
}

// GetRepository returns one repository by project slug and repository slug.
func (s *Service) GetRepository(ctx context.Context, projectSlug, repoSlug string) (model.Repository, error) {
	return s.store.GetRepositoryBySlug(ctx, projectSlug, repoSlug)
}

// ListRepositories returns a project's repositories in deterministic order.
func (s *Service) ListRepositories(ctx context.Context, projectSlug string) ([]model.Repository, error) {
	return s.store.ListRepositories(ctx, projectSlug)
}
