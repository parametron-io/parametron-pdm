package service

import (
	"context"
	"encoding/json"
	"sort"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/store"
)

// Permission atoms used by the compiled RBAC policy.
const (
	PermissionRepoRead            = "repo:read"
	PermissionRepoWrite           = "repo:write"
	PermissionRepoCheckout        = "repo:checkout"
	PermissionRepoCheckin         = "repo:checkin"
	PermissionRepoApprove         = "repo:approve"
	PermissionRepoAdmin           = "repo:admin"
	PermissionPolicyAdmin         = "policy:admin"
	PermissionLocksForceUnlock    = "locks:force_unlock"
	PermissionLocksTransfer       = "locks:transfer"
	PermissionWorkItemsRead       = "work-items:read"
	PermissionWorkItemsWrite      = "work-items:write"
	PermissionNotificationsRead   = "notifications:read"
	PermissionNotificationsManage = "notifications:manage"
	projectOwnerRole              = "project_owner"
	repoStatusFieldKey            = "status"
)

var readOnlyBlockedPermissions = []string{
	PermissionRepoWrite,
	PermissionRepoCheckout,
	PermissionRepoCheckin,
	PermissionRepoApprove,
	PermissionLocksForceUnlock,
	PermissionLocksTransfer,
}

type projectAccess struct {
	Admin          bool
	Owner          bool
	BootstrapOwner bool
	Member         bool
	Visible        bool
	Archived       bool
	Teams          map[string]struct{}
	Permissions    map[string]struct{}
	Compiled       policypkg.CompiledPolicy
	HasPolicy      bool
}

func archiveReadOnlyPermission(permission string) bool {
	switch permission {
	case PermissionRepoRead, PermissionWorkItemsRead, PermissionNotificationsRead:
		return true
	default:
		return false
	}
}

func (a projectAccess) allowsIgnoringArchive(permission string) bool {
	if a.Admin || a.BootstrapOwner {
		return true
	}
	_, ok := a.Permissions[permission]
	return ok
}

func (a projectAccess) allows(permission string) bool {
	if a.Archived && !archiveReadOnlyPermission(permission) {
		return false
	}
	return a.allowsIgnoringArchive(permission)
}

type repoAccessDecision struct {
	Project         projectAccess
	Visible         bool
	ReadAllowed     bool
	Hidden          bool
	ReadOnly        bool
	Archived        bool
	ArchivedSource  string
	Status          string
	Permissions     map[string]struct{}
	FullPermissions map[string]struct{}
}

func (d repoAccessDecision) archivedError() error {
	if d.ArchivedSource == "project" {
		return model.ErrProjectArchived
	}
	return model.ErrRepositoryArchived
}

func (d repoAccessDecision) allowsIgnoringArchive(permission string) bool {
	if d.Project.Admin || d.Project.BootstrapOwner {
		return true
	}
	if !d.Visible || d.Hidden {
		return false
	}
	if permission == PermissionRepoRead {
		return d.ReadAllowed
	}
	_, ok := d.Permissions[permission]
	return ok
}

func (d repoAccessDecision) allows(permission string) bool {
	if d.Archived && !archiveReadOnlyPermission(permission) {
		return false
	}
	return d.allowsIgnoringArchive(permission)
}

func (d repoAccessDecision) allowsIgnoringReadOnly(permission string) bool {
	if d.Archived && !archiveReadOnlyPermission(permission) {
		return false
	}
	if d.Project.Admin || d.Project.BootstrapOwner {
		return true
	}
	if !d.Visible || d.Hidden {
		return false
	}
	if permission == PermissionRepoRead {
		return d.ReadAllowed
	}
	_, ok := d.FullPermissions[permission]
	return ok
}

// allowsIgnoringLifecycle checks an underlying project/repository permission
// while ignoring archive and lifecycle read-only restrictions. It is used for
// reviewer/approval/changes-requested eligibility so archived or read-only
// state does not erase valid participants or outstanding review requests.
func (d repoAccessDecision) allowsIgnoringLifecycle(permission string) bool {
	if d.Project.Admin || d.Project.BootstrapOwner {
		return true
	}
	if !d.Visible || d.Hidden {
		return false
	}
	if permission == PermissionRepoRead {
		return d.ReadAllowed
	}
	_, ok := d.FullPermissions[permission]
	return ok
}

func (s *Service) loadCompiledPolicy(ctx context.Context, projectID int64) (policypkg.CompiledPolicy, error) {
	compiledRow, err := s.store.GetCompiledPolicy(ctx, projectID)
	if err != nil {
		return policypkg.CompiledPolicy{}, err
	}
	var compiled policypkg.CompiledPolicy
	if err := json.Unmarshal(compiledRow.PolicyBlob, &compiled); err != nil {
		return policypkg.CompiledPolicy{}, model.NewError("storage_failed", "decode compiled policy failed")
	}
	return compiled, nil
}

func (s *Service) evaluateProjectAccess(ctx context.Context, actor model.User, project model.Project) (projectAccess, error) {
	access := projectAccess{
		Owner:       actor.ID > 0 && actor.ID == project.OwnerID,
		Archived:    project.ArchivedAt != nil,
		Teams:       map[string]struct{}{},
		Permissions: map[string]struct{}{},
	}
	if actor.IsInstanceAdmin {
		access.Admin = true
		access.Visible = true
		access.Member = true
		return access, nil
	}
	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		if model.Code(err) == "not_found" {
			if access.Owner {
				// Bootstrap window: the owner is allowed until the initial
				// .parametron policy commit has been compiled.
				access.BootstrapOwner = true
				access.Member = true
				access.Visible = true
				return access, nil
			}
			access.Visible = project.Visibility != model.VisibilityPrivate
			return access, nil
		}
		return access, wrapPolicyStorageError(err)
	}
	access.Compiled = compiled
	access.HasPolicy = true

	teamSlugs, err := s.store.ListUserTeamSlugs(ctx, project.ID, actor.ID)
	if err != nil {
		return access, model.NewError("storage_failed", "load project memberships failed")
	}
	for _, slug := range teamSlugs {
		access.Teams[slug] = struct{}{}
	}
	access.Member = access.Owner || len(access.Teams) > 0
	access.Visible = access.Member || project.Visibility != model.VisibilityPrivate

	addRole := func(roleName string) {
		role, ok := compiled.RBAC.Roles[roleName]
		if !ok {
			return
		}
		for _, permission := range role.Permissions {
			access.Permissions[permission] = struct{}{}
		}
	}
	if access.Owner {
		addRole(projectOwnerRole)
	}
	for slug := range access.Teams {
		for _, team := range compiled.RBAC.Teams {
			if team.Slug == slug {
				addRole(team.Role)
				break
			}
		}
	}
	return access, nil
}

func (s *Service) evaluateRepoAccessWithAccess(
	ctx context.Context,
	actor model.User,
	repo model.Repository,
	access projectAccess,
) (repoAccessDecision, error) {
	decision := repoAccessDecision{
		Project:         access,
		Permissions:     map[string]struct{}{},
		FullPermissions: map[string]struct{}{},
		Archived:        access.Archived || repo.ArchivedAt != nil,
	}
	if access.Archived {
		decision.ArchivedSource = "project"
	} else if repo.ArchivedAt != nil {
		decision.ArchivedSource = "repository"
	}
	if access.Admin {
		decision.Visible = true
		decision.ReadAllowed = true
		return decision, nil
	}
	if access.BootstrapOwner {
		decision.Visible = true
		decision.ReadAllowed = true
		return decision, nil
	}
	if !access.Visible {
		return decision, nil
	}
	decision.Visible = access.Member || repo.Visibility != model.VisibilityPrivate
	if !decision.Visible {
		return decision, nil
	}
	for permission := range access.Permissions {
		decision.Permissions[permission] = struct{}{}
		decision.FullPermissions[permission] = struct{}{}
	}
	decision.ReadAllowed = decision.Visible &&
		(access.allows(PermissionRepoRead) || repo.Visibility != model.VisibilityPrivate || (repo.IsConfigRepo && access.Member))
	if !access.HasPolicy && !access.Owner {
		return decision, nil
	}
	status := s.repoStatus(ctx, repo.ID, access.Compiled)
	decision.Status = status
	narrowing := access.Compiled.Workflows.RepoLifecycleNarrowing
	for _, hiddenTeam := range narrowing.HiddenTeamsByState[status] {
		if _, member := access.Teams[hiddenTeam]; member {
			decision.Hidden = true
			decision.Visible = false
			decision.ReadAllowed = false
			decision.Permissions = map[string]struct{}{}
			return decision, nil
		}
	}
	for _, readOnlyState := range narrowing.ReadOnlyStates {
		if readOnlyState == status {
			decision.ReadOnly = true
			for _, permission := range readOnlyBlockedPermissions {
				delete(decision.Permissions, permission)
			}
			break
		}
	}
	return decision, nil
}

func (s *Service) evaluateRepoAccess(ctx context.Context, actor model.User, repo model.Repository, project model.Project) (repoAccessDecision, error) {
	access, err := s.evaluateProjectAccess(ctx, actor, project)
	if err != nil {
		return repoAccessDecision{}, err
	}
	return s.evaluateRepoAccessWithAccess(ctx, actor, repo, access)
}

func (s *Service) repoStatus(ctx context.Context, repoID int64, compiled policypkg.CompiledPolicy) string {
	if !hasRepoField(compiled, repoStatusFieldKey) {
		return ""
	}
	defaultValue := ""
	for _, field := range compiled.Metadata.Repo.Fields {
		if field.Key == repoStatusFieldKey {
			if text, ok := field.Default.(string); ok {
				defaultValue = text
			}
			break
		}
	}
	value, found, err := s.store.GetRepoMetadataValue(ctx, repoID, repoStatusFieldKey)
	if err != nil || !found {
		return defaultValue
	}
	var status string
	if err := json.Unmarshal(value, &status); err != nil {
		return defaultValue
	}
	return status
}

func hasRepoField(compiled policypkg.CompiledPolicy, key string) bool {
	for _, field := range compiled.Metadata.Repo.Fields {
		if field.Key == key {
			return true
		}
	}
	return false
}

func (s *Service) getProjectForActor(ctx context.Context, actor model.User, projectSlug string) (model.Project, projectAccess, error) {
	project, err := s.store.GetProjectBySlug(ctx, projectSlug)
	if err != nil {
		return model.Project{}, projectAccess{}, err
	}
	access, err := s.evaluateProjectAccess(ctx, actor, project)
	if err != nil {
		return model.Project{}, projectAccess{}, err
	}
	return project, access, nil
}

func (s *Service) requireProjectPermission(ctx context.Context, actor model.User, projectSlug, permission string) (model.Project, projectAccess, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return model.Project{}, projectAccess{}, err
	}
	if !access.Visible || !access.allows(permission) {
		return model.Project{}, projectAccess{}, model.ErrForbidden
	}
	return project, access, nil
}

func (s *Service) repoAccessForID(ctx context.Context, actor model.User, repoID int64) (model.Repository, model.Project, repoAccessDecision, error) {
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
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
	return repo, project, decision, nil
}

func (s *Service) requireRepoPermission(ctx context.Context, actor model.User, repoID int64, permission string) (model.Repository, model.Project, repoAccessDecision, error) {
	repo, project, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return model.Repository{}, model.Project{}, repoAccessDecision{}, err
	}
	if !decision.allows(permission) {
		return model.Repository{}, model.Project{}, repoAccessDecision{}, model.ErrForbidden
	}
	if repo.IsConfigRepo && !decision.allows(PermissionPolicyAdmin) {
		return model.Repository{}, model.Project{}, repoAccessDecision{}, model.ErrForbidden
	}
	return repo, project, decision, nil
}

func (s *Service) repoAccessDecisionForRepo(ctx context.Context, actor model.User, repo model.Repository) (repoAccessDecision, error) {
	project, err := s.store.GetProjectByID(ctx, repo.ProjectID)
	if err != nil {
		return repoAccessDecision{}, err
	}
	return s.evaluateRepoAccess(ctx, actor, repo, project)
}

func (s *Service) requireLoadedRepoPermission(ctx context.Context, actor model.User, repo model.Repository, permission string) (repoAccessDecision, error) {
	decision, err := s.repoAccessDecisionForRepo(ctx, actor, repo)
	if err != nil {
		return repoAccessDecision{}, err
	}
	if decision.Archived && !archiveReadOnlyPermission(permission) {
		return repoAccessDecision{}, decision.archivedError()
	}
	if !decision.allows(permission) {
		return repoAccessDecision{}, model.ErrForbidden
	}
	if repo.IsConfigRepo && !(decision.allows(PermissionPolicyAdmin) || (decision.Archived && archiveReadOnlyPermission(permission) && decision.allowsIgnoringArchive(PermissionPolicyAdmin))) {
		return repoAccessDecision{}, model.ErrForbidden
	}
	return decision, nil
}

func roleHasPermission(compiled policypkg.CompiledPolicy, roleName, permission string) bool {
	role, ok := compiled.RBAC.Roles[roleName]
	if !ok {
		return false
	}
	for _, candidate := range role.Permissions {
		if candidate == permission {
			return true
		}
	}
	return false
}

func activePolicyAdminExists(compiled policypkg.CompiledPolicy, ownerID int64, memberships []store.TeamMembership) bool {
	if ownerID > 0 && roleHasPermission(compiled, projectOwnerRole, PermissionPolicyAdmin) {
		return true
	}
	teams := make(map[string]string, len(compiled.RBAC.Teams))
	for _, team := range compiled.RBAC.Teams {
		teams[team.Slug] = team.Role
	}
	for _, membership := range memberships {
		roleName, ok := teams[membership.TeamSlug]
		if !ok {
			continue
		}
		if roleHasPermission(compiled, roleName, PermissionPolicyAdmin) {
			return true
		}
	}
	return false
}

func (s *Service) policyProtectionDiagnostics(ctx context.Context, projectID int64, compiled policypkg.CompiledPolicy) ([]policypkg.Diagnostic, error) {
	project, err := s.store.GetProjectByID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	memberships, err := s.store.ListProjectMemberships(ctx, projectID)
	if err != nil {
		return nil, model.NewError("storage_failed", "load project memberships failed")
	}
	diagnostics := make([]policypkg.Diagnostic, 0)
	teamsBySlug := make(map[string]struct{}, len(compiled.RBAC.Teams))
	for _, team := range compiled.RBAC.Teams {
		teamsBySlug[team.Slug] = struct{}{}
	}
	orphanTeams := map[string]struct{}{}
	for _, membership := range memberships {
		if _, ok := teamsBySlug[membership.TeamSlug]; !ok {
			orphanTeams[membership.TeamSlug] = struct{}{}
		}
	}
	orphanSlugs := make([]string, 0, len(orphanTeams))
	for slug := range orphanTeams {
		orphanSlugs = append(orphanSlugs, slug)
	}
	sort.Strings(orphanSlugs)
	for _, slug := range orphanSlugs {
		diagnostics = append(diagnostics, policypkg.Diagnostic{
			Code:    "orphaned_binding",
			File:    "rbac/teams.yaml",
			Path:    "teams",
			Message: "team " + slug + " is referenced by active project memberships",
		})
	}
	if !activePolicyAdminExists(compiled, project.OwnerID, memberships) {
		diagnostics = append(diagnostics, policypkg.Diagnostic{
			Code:    "self_lockout",
			File:    "rbac/roles.yaml",
			Path:    "roles",
			Message: "policy change would leave no active policy:admin actor",
		})
	}
	return policypkg.SortDiagnostics(diagnostics), nil
}
