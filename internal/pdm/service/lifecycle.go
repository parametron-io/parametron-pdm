package service

import (
	"context"
	"fmt"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

// UpdateProjectInput is the API input for project lifecycle metadata updates.
type UpdateProjectInput struct {
	Slug        *string `json:"slug,omitempty"`
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	Visibility  *string `json:"visibility,omitempty"`
}

// UpdateRepositoryInput is the API input for repository lifecycle metadata
// updates.
type UpdateRepositoryInput struct {
	Slug        *string `json:"slug,omitempty"`
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
	Visibility  *string `json:"visibility,omitempty"`
}

// LifecycleDeleteInput carries explicit deletion confirmation/force flags.
type LifecycleDeleteInput struct {
	Confirm bool
	Force   bool
}

func (s *Service) authorizeProjectLifecycleAdmin(ctx context.Context, actor model.User, projectSlug string) (model.Project, projectAccess, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return model.Project{}, projectAccess{}, err
	}
	if !access.Visible || !access.allowsIgnoringArchive(PermissionRepoAdmin) {
		return model.Project{}, projectAccess{}, model.ErrForbidden
	}
	return project, access, nil
}

func (s *Service) authorizeRepositoryLifecycleAdmin(ctx context.Context, actor model.User, projectSlug, repoSlug string) (model.Repository, model.Project, repoAccessDecision, error) {
	repo, err := s.store.GetRepositoryBySlug(ctx, projectSlug, repoSlug)
	if err != nil {
		return model.Repository{}, model.Project{}, repoAccessDecision{}, err
	}
	project, err := s.store.GetProjectByID(ctx, repo.ProjectID)
	if err != nil {
		return model.Repository{}, model.Project{}, repoAccessDecision{}, err
	}
	decision, err := s.evaluateRepoAccess(ctx, actor, repo, project)
	if err != nil {
		return model.Repository{}, model.Project{}, repoAccessDecision{}, err
	}
	if !decision.Visible || !decision.allowsIgnoringArchive(PermissionRepoAdmin) {
		return model.Repository{}, model.Project{}, repoAccessDecision{}, model.ErrForbidden
	}
	return repo, project, decision, nil
}

func updateProjectDiff(before, after model.Project) map[string]any {
	changes := map[string]any{}
	if before.Slug != after.Slug {
		changes["slug"] = map[string]any{"old": before.Slug, "new": after.Slug}
	}
	if before.Name != after.Name {
		changes["name"] = map[string]any{"old": before.Name, "new": after.Name}
	}
	if before.Description != after.Description {
		changes["description"] = map[string]any{"old": before.Description, "new": after.Description}
	}
	if before.Visibility != after.Visibility {
		changes["visibility"] = map[string]any{"old": string(before.Visibility), "new": string(after.Visibility)}
	}
	return changes
}

func updateRepositoryDiff(before, after model.Repository) map[string]any {
	changes := map[string]any{}
	if before.Slug != after.Slug {
		changes["slug"] = map[string]any{"old": before.Slug, "new": after.Slug}
	}
	if before.Name != after.Name {
		changes["name"] = map[string]any{"old": before.Name, "new": after.Name}
	}
	if before.Description != after.Description {
		changes["description"] = map[string]any{"old": before.Description, "new": after.Description}
	}
	if before.Visibility != after.Visibility {
		changes["visibility"] = map[string]any{"old": string(before.Visibility), "new": string(after.Visibility)}
	}
	return changes
}

func (s *Service) enqueueProjectLifecycleEvent(ctx context.Context, projectID, repoID, actorID int64, eventType, targetType string, targetID int64, summary string, diff map[string]any, now time.Time) {
	s.enqueueNotificationBestEffort(ctx, NotificationEvent{
		ProjectID: projectID, RepoID: repoID, ActorID: actorID,
		EventType: eventType, TargetType: targetType, TargetID: fmt.Sprintf("%d", targetID),
		Summary: summary, Diff: diff,
	}, now)
}

// UpdateProject updates project slug/name/description/visibility with
// lifecycle admin authorization, visibility ceiling checks, audit and
// notification events.
func (s *Service) UpdateProject(ctx context.Context, actor model.User, projectSlug string, input UpdateProjectInput, meta RequestMeta) (model.Project, error) {
	project, access, err := s.authorizeProjectLifecycleAdmin(ctx, actor, projectSlug)
	if err != nil {
		return model.Project{}, err
	}
	if access.Archived {
		return model.Project{}, model.ErrProjectArchived
	}
	if input.Slug == nil && input.Name == nil && input.Description == nil && input.Visibility == nil {
		return model.Project{}, model.NewError("invalid_request", "at least one lifecycle field is required")
	}
	params := store.UpdateProjectLifecycleParams{
		ProjectID: project.ID, Slug: input.Slug, Name: input.Name, Description: input.Description,
		ActorID: actor.ID, Origin: normalizeMetaOrigin(meta), IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	}
	if input.Visibility != nil {
		visibility, err := model.ParseVisibility(*input.Visibility)
		if err != nil {
			return model.Project{}, err
		}
		params.Visibility = &visibility
	}
	updated, err := s.store.UpdateProjectLifecycle(ctx, params)
	if err != nil {
		return model.Project{}, wrapQuotaStorageError(err)
	}
	s.enqueueProjectLifecycleEvent(ctx, updated.ID, 0, actor.ID, "project.updated", "project", updated.ID,
		fmt.Sprintf("updated project %s", updated.Slug), updateProjectDiff(project, updated), time.Now().UTC())
	return updated, nil
}

// SetProjectArchived archive/unarchive helper.
func (s *Service) SetProjectArchived(ctx context.Context, actor model.User, projectSlug string, archived bool, meta RequestMeta) (model.Project, error) {
	project, _, err := s.authorizeProjectLifecycleAdmin(ctx, actor, projectSlug)
	if err != nil {
		return model.Project{}, err
	}
	updated, changed, err := s.store.SetProjectArchived(ctx, project.ID, actor.ID, archived, normalizeMetaOrigin(meta), meta.IPAddress, time.Now().UTC())
	if err != nil {
		return model.Project{}, wrapQuotaStorageError(err)
	}
	if changed {
		eventType := "project.unarchived"
		summary := fmt.Sprintf("unarchived project %s", updated.Slug)
		if archived {
			eventType = "project.archived"
			summary = fmt.Sprintf("archived project %s", updated.Slug)
		}
		s.enqueueProjectLifecycleEvent(ctx, updated.ID, 0, actor.ID, eventType, "project", updated.ID, summary,
			map[string]any{"slug": updated.Slug, "archived": archived}, time.Now().UTC())
	}
	return updated, nil
}

// ArchiveProject archives a project (read-only lifecycle state).
func (s *Service) ArchiveProject(ctx context.Context, actor model.User, projectSlug string, meta RequestMeta) (model.Project, error) {
	return s.SetProjectArchived(ctx, actor, projectSlug, true, meta)
}

// UnarchiveProject clears the archived state.
func (s *Service) UnarchiveProject(ctx context.Context, actor model.User, projectSlug string, meta RequestMeta) (model.Project, error) {
	return s.SetProjectArchived(ctx, actor, projectSlug, false, meta)
}

// DeleteProject performs confirmed soft-delete retention of a project and its
// repositories.
func (s *Service) DeleteProject(ctx context.Context, actor model.User, projectSlug string, input LifecycleDeleteInput, meta RequestMeta) (model.ProjectDeleteResult, error) {
	if !input.Confirm {
		return model.ProjectDeleteResult{}, model.ErrConfirmationRequired
	}
	project, _, err := s.authorizeProjectLifecycleAdmin(ctx, actor, projectSlug)
	if err != nil {
		return model.ProjectDeleteResult{}, err
	}
	result, err := s.store.DeleteProjectLifecycle(ctx, store.DeleteProjectLifecycleParams{
		ProjectID: project.ID, ActorID: actor.ID, Force: input.Force,
		Origin: normalizeMetaOrigin(meta), IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		return model.ProjectDeleteResult{}, wrapQuotaStorageError(err)
	}
	return result, nil
}

// UpdateRepository updates active repository slug/name/description/visibility
// with lifecycle admin authorization, visibility ceiling checks, audit and
// notification events.
func (s *Service) UpdateRepository(ctx context.Context, actor model.User, projectSlug, repoSlug string, input UpdateRepositoryInput, meta RequestMeta) (model.Repository, error) {
	repo, project, decision, err := s.authorizeRepositoryLifecycleAdmin(ctx, actor, projectSlug, repoSlug)
	if err != nil {
		return model.Repository{}, err
	}
	if decision.Project.Archived {
		return model.Repository{}, model.ErrProjectArchived
	}
	if decision.Archived {
		return model.Repository{}, model.ErrRepositoryArchived
	}
	if input.Slug == nil && input.Name == nil && input.Description == nil && input.Visibility == nil {
		return model.Repository{}, model.NewError("invalid_request", "at least one lifecycle field is required")
	}
	params := store.UpdateRepositoryLifecycleParams{
		RepoID: repo.ID, Slug: input.Slug, Name: input.Name, Description: input.Description,
		ActorID: actor.ID, Origin: normalizeMetaOrigin(meta), IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	}
	if input.Visibility != nil {
		visibility, err := model.ParseVisibility(*input.Visibility)
		if err != nil {
			return model.Repository{}, err
		}
		params.Visibility = &visibility
	}
	updated, err := s.store.UpdateRepositoryLifecycle(ctx, params)
	if err != nil {
		return model.Repository{}, wrapQuotaStorageError(err)
	}
	s.enqueueProjectLifecycleEvent(ctx, project.ID, updated.ID, actor.ID, "repo.updated", "repository", updated.ID,
		fmt.Sprintf("updated repository %s", updated.Slug), updateRepositoryDiff(repo, updated), time.Now().UTC())
	return updated, nil
}

// SetRepositoryArchived archive/unarchive helper.
func (s *Service) SetRepositoryArchived(ctx context.Context, actor model.User, projectSlug, repoSlug string, archived bool, meta RequestMeta) (model.Repository, error) {
	repo, project, decision, err := s.authorizeRepositoryLifecycleAdmin(ctx, actor, projectSlug, repoSlug)
	if err != nil {
		return model.Repository{}, err
	}
	if decision.Project.Archived {
		return model.Repository{}, model.ErrProjectArchived
	}
	updated, changed, err := s.store.SetRepositoryArchived(ctx, repo.ID, actor.ID, archived, normalizeMetaOrigin(meta), meta.IPAddress, time.Now().UTC())
	if err != nil {
		return model.Repository{}, wrapQuotaStorageError(err)
	}
	if changed {
		eventType := "repo.unarchived"
		summary := fmt.Sprintf("unarchived repository %s", updated.Slug)
		if archived {
			eventType = "repo.archived"
			summary = fmt.Sprintf("archived repository %s", updated.Slug)
		}
		s.enqueueProjectLifecycleEvent(ctx, project.ID, updated.ID, actor.ID, eventType, "repository", updated.ID, summary,
			map[string]any{"slug": updated.Slug, "archived": archived}, time.Now().UTC())
	}
	return updated, nil
}

// ArchiveRepository archives a repository (read-only lifecycle state).
func (s *Service) ArchiveRepository(ctx context.Context, actor model.User, projectSlug, repoSlug string, meta RequestMeta) (model.Repository, error) {
	return s.SetRepositoryArchived(ctx, actor, projectSlug, repoSlug, true, meta)
}

// UnarchiveRepository clears the archived state.
func (s *Service) UnarchiveRepository(ctx context.Context, actor model.User, projectSlug, repoSlug string, meta RequestMeta) (model.Repository, error) {
	return s.SetRepositoryArchived(ctx, actor, projectSlug, repoSlug, false, meta)
}

// DeleteRepository performs confirmed soft-delete retention of a repository.
func (s *Service) DeleteRepository(ctx context.Context, actor model.User, projectSlug, repoSlug string, input LifecycleDeleteInput, meta RequestMeta) (model.RepositoryDeleteResult, error) {
	if !input.Confirm {
		return model.RepositoryDeleteResult{}, model.ErrConfirmationRequired
	}
	repo, _, _, err := s.authorizeRepositoryLifecycleAdmin(ctx, actor, projectSlug, repoSlug)
	if err != nil {
		return model.RepositoryDeleteResult{}, err
	}
	result, err := s.store.DeleteRepositoryLifecycle(ctx, store.DeleteRepositoryLifecycleParams{
		RepoID: repo.ID, ActorID: actor.ID, Force: input.Force,
		Origin: normalizeMetaOrigin(meta), IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		return model.RepositoryDeleteResult{}, wrapQuotaStorageError(err)
	}
	return result, nil
}

// ListProjectsWithOptions lists visible projects, optionally including
// archived projects.
func (s *Service) ListProjectsWithOptions(ctx context.Context, actor model.User, includeArchived bool) ([]model.Project, error) {
	projects, err := s.store.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	visible := make([]model.Project, 0, len(projects))
	for _, project := range projects {
		access, err := s.evaluateProjectAccess(ctx, actor, project)
		if err != nil {
			return nil, err
		}
		if !access.Visible {
			continue
		}
		if !includeArchived && project.ArchivedAt != nil {
			continue
		}
		visible = append(visible, project)
	}
	return visible, nil
}

// ListRepositoriesWithOptions lists readable repositories, optionally
// including archived repositories (and repositories of archived projects).
func (s *Service) ListRepositoriesWithOptions(ctx context.Context, actor model.User, projectSlug string, includeArchived bool) ([]model.Repository, error) {
	_, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return nil, err
	}
	if !access.Visible {
		return nil, model.ErrForbidden
	}
	repositories, err := s.store.ListRepositories(ctx, projectSlug)
	if err != nil {
		return nil, err
	}
	visible := make([]model.Repository, 0, len(repositories))
	for _, repository := range repositories {
		decision, err := s.evaluateRepoAccessWithAccess(ctx, actor, repository, access)
		if err != nil {
			return nil, err
		}
		if !decision.Visible || !decision.ReadAllowed {
			continue
		}
		if !includeArchived && (access.Archived || repository.ArchivedAt != nil) {
			continue
		}
		visible = append(visible, repository)
	}
	return visible, nil
}
