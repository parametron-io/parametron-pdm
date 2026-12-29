package service

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/store"
)

// ReplaceTeamMembersInput is the bulk assignment request for one team.
type ReplaceTeamMembersInput struct {
	UserIDs   []int64  `json:"user_ids,omitempty"`
	Usernames []string `json:"usernames,omitempty"`
}

// ProjectTeamsResult is the deterministic project team catalog response.
type ProjectTeamsResult struct {
	ProjectSlug string              `json:"project_slug"`
	Teams       []model.ProjectTeam `json:"teams"`
}

// TeamMembersResult is the deterministic team membership response.
type TeamMembersResult struct {
	ProjectSlug string                    `json:"project_slug"`
	TeamSlug    string                    `json:"team_slug"`
	Members     []model.ProjectTeamMember `json:"members"`
}

func compiledTeam(compiled policypkg.CompiledPolicy, teamSlug string) (policypkg.Team, bool) {
	for _, team := range compiled.RBAC.Teams {
		if team.Slug == teamSlug {
			return team, true
		}
	}
	return policypkg.Team{}, false
}

// ListTeamMembers returns concrete users assigned to a project team. Project
// members and instance admins may read; unknown teams return team_not_found.
func (s *Service) ListTeamMembers(ctx context.Context, actor model.User, projectSlug, teamSlug string) (TeamMembersResult, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return TeamMembersResult{}, err
	}
	if !access.Visible || !(access.Admin || access.Member) {
		return TeamMembersResult{}, model.ErrForbidden
	}
	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return TeamMembersResult{}, model.ErrTeamNotFound
		}
		return TeamMembersResult{}, wrapPolicyStorageError(err)
	}
	if _, ok := compiledTeam(compiled, teamSlug); !ok {
		return TeamMembersResult{}, model.ErrTeamNotFound
	}
	members, err := s.store.ListTeamMembers(ctx, project.ID, teamSlug)
	if err != nil {
		return TeamMembersResult{}, model.NewError("storage_failed", "load team members failed")
	}
	if members == nil {
		members = []model.ProjectTeamMember{}
	}
	return TeamMembersResult{ProjectSlug: project.Slug, TeamSlug: teamSlug, Members: members}, nil
}

// ReplaceTeamMembers replaces the concrete user membership of one project team.
// Requires policy:admin, validates the team and user references, and rejects
// changes that would leave no active policy:admin actor.
func (s *Service) ReplaceTeamMembers(
	ctx context.Context,
	actor model.User,
	projectSlug, teamSlug string,
	input ReplaceTeamMembersInput,
	meta RequestMeta,
) (TeamMembersResult, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return TeamMembersResult{}, err
	}
	if access.Archived {
		return TeamMembersResult{}, model.ErrProjectArchived
	}
	if !access.Visible || !access.allows(PermissionPolicyAdmin) {
		return TeamMembersResult{}, model.ErrForbidden
	}
	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return TeamMembersResult{}, model.ErrTeamNotFound
		}
		return TeamMembersResult{}, wrapPolicyStorageError(err)
	}
	if _, ok := compiledTeam(compiled, teamSlug); !ok {
		return TeamMembersResult{}, model.ErrTeamNotFound
	}

	desired := map[int64]struct{}{}
	for _, userID := range input.UserIDs {
		if userID <= 0 {
			return TeamMembersResult{}, model.NewError("invalid_request", "user_ids must be positive integers")
		}
		if _, err := s.store.GetUserByID(ctx, userID); err != nil {
			if model.Code(err) == "user_not_found" {
				return TeamMembersResult{}, model.NewErrorWithDetails("user_not_found", "user not found", map[string]any{"userId": userID})
			}
			return TeamMembersResult{}, model.NewError("storage_failed", "load team member user failed")
		}
		desired[userID] = struct{}{}
	}
	sortedUsernames := append([]string{}, input.Usernames...)
	sort.Strings(sortedUsernames)
	for _, raw := range sortedUsernames {
		username := strings.TrimSpace(raw)
		if username == "" {
			return TeamMembersResult{}, model.NewError("invalid_request", "usernames must not contain empty values")
		}
		user, err := s.store.GetUserByUsername(ctx, username)
		if err != nil {
			if model.Code(err) == "not_found" {
				return TeamMembersResult{}, model.NewErrorWithDetails("user_not_found", "user not found", map[string]any{"username": username})
			}
			return TeamMembersResult{}, model.NewError("storage_failed", "load team member user failed")
		}
		desired[user.ID] = struct{}{}
	}
	userIDs := make([]int64, 0, len(desired))
	for id := range desired {
		userIDs = append(userIDs, id)
	}
	sort.Slice(userIDs, func(i, j int) bool { return userIDs[i] < userIDs[j] })

	current, err := s.store.ListProjectMemberships(ctx, project.ID)
	if err != nil {
		return TeamMembersResult{}, model.NewError("storage_failed", "load project memberships failed")
	}
	candidate := make([]store.TeamMembership, 0, len(current)+len(userIDs))
	for _, membership := range current {
		if membership.TeamSlug != teamSlug {
			candidate = append(candidate, membership)
		}
	}
	for _, userID := range userIDs {
		candidate = append(candidate, store.TeamMembership{ProjectID: project.ID, TeamSlug: teamSlug, UserID: userID})
	}
	if !activePolicyAdminExists(compiled, project.OwnerID, candidate) {
		return TeamMembersResult{}, model.NewErrorWithDetails(
			"self_lockout",
			"membership change would leave no active policy:admin actor",
			map[string]any{"teamSlug": teamSlug},
		)
	}

	if _, _, err := s.store.ReplaceTeamMembers(ctx, store.ReplaceTeamMembersParams{
		ProjectID:  project.ID,
		TeamSlug:   teamSlug,
		UserIDs:    userIDs,
		AssignedBy: actor.ID,
		Origin:     meta.Origin,
		IPAddress:  meta.IPAddress,
		Now:        time.Now().UTC(),
	}); err != nil {
		var domainErr *model.Error
		if errors.As(err, &domainErr) {
			return TeamMembersResult{}, err
		}
		return TeamMembersResult{}, model.NewError("storage_failed", "replace team members failed")
	}
	members, err := s.store.ListTeamMembers(ctx, project.ID, teamSlug)
	if err != nil {
		return TeamMembersResult{}, model.NewError("storage_failed", "load team members failed")
	}
	if members == nil {
		members = []model.ProjectTeamMember{}
	}
	return TeamMembersResult{ProjectSlug: project.Slug, TeamSlug: teamSlug, Members: members}, nil
}
