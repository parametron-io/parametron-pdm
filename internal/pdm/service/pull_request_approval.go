package service

import (
	"context"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
)

// activePolicyAdminUserIDs returns the active users holding project policy
// administration authority: the project owner when the project_owner role
// grants policy:admin, plus members of teams whose compiled role grants
// policy:admin. Instance-admin flag alone does not add a user; disabled users
// are excluded; each user is counted once.
func (s *Service) activePolicyAdminUserIDs(ctx context.Context, compiled policypkg.CompiledPolicy, project model.Project) (map[int64]struct{}, error) {
	candidates := map[int64]struct{}{}
	if project.OwnerID > 0 && roleHasPermission(compiled, projectOwnerRole, PermissionPolicyAdmin) {
		candidates[project.OwnerID] = struct{}{}
	}
	memberships, err := s.store.ListProjectMemberships(ctx, project.ID)
	if err != nil {
		return nil, model.NewError("storage_failed", "load project memberships failed")
	}
	teamRoles := make(map[string]string, len(compiled.RBAC.Teams))
	for _, team := range compiled.RBAC.Teams {
		teamRoles[team.Slug] = team.Role
	}
	for _, membership := range memberships {
		roleName, ok := teamRoles[membership.TeamSlug]
		if !ok {
			continue
		}
		if roleHasPermission(compiled, roleName, PermissionPolicyAdmin) {
			candidates[membership.UserID] = struct{}{}
		}
	}
	active := make(map[int64]struct{}, len(candidates))
	for userID := range candidates {
		user, err := s.store.GetUserByID(ctx, userID)
		if err != nil {
			if model.Code(err) == "user_not_found" {
				continue
			}
			return nil, model.NewError("storage_failed", "load policy admin user failed")
		}
		if user.Disabled {
			continue
		}
		active[userID] = struct{}{}
	}
	return active, nil
}

// evaluateConfigRepoApproval evaluates the .parametron config-repository
// approval rule at merge time. Latest non-comment review decision per reviewer
// is used (a comment never changes an established decision). A normal approval
// requires an active policy admin other than the PR author on the current
// source head. The sole policy-admin exception permits the author to use their
// own current-head approval only when they are the single active policy admin.
func evaluateConfigRepoApproval(
	reviews []model.WorkItemReview,
	authorID, actorID int64,
	sourceHead string,
	activeAdmins map[int64]struct{},
) (approved bool, solePolicyAdminException bool) {
	latestDecision := make(map[int64]model.WorkItemReview)
	for _, review := range reviews {
		if review.Status == "commented" {
			continue
		}
		latestDecision[review.ReviewerID] = review
	}
	for reviewerID, review := range latestDecision {
		if reviewerID == authorID {
			continue
		}
		if review.Status != "approved" || review.CommitSHA != sourceHead {
			continue
		}
		if _, active := activeAdmins[reviewerID]; active {
			return true, false
		}
	}
	if actorID == authorID && len(activeAdmins) == 1 {
		if _, active := activeAdmins[actorID]; active {
			if review, exists := latestDecision[actorID]; exists && review.Status == "approved" && review.CommitSHA == sourceHead {
				return true, true
			}
		}
	}
	return false, false
}
