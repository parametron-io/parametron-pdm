package service

import (
	"context"
	"sort"

	"parametron/internal/pdm/gitstore"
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

func latestDecisionReviews(reviews []model.WorkItemReview) map[int64]model.WorkItemReview {
	latestDecision := make(map[int64]model.WorkItemReview)
	for _, review := range reviews {
		if review.Status == "commented" {
			continue
		}
		latestDecision[review.ReviewerID] = review
	}
	return latestDecision
}

func sortedReviewerIDs(decisions map[int64]model.WorkItemReview) []int64 {
	ids := make([]int64, 0, len(decisions))
	for id := range decisions {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// approvalEvaluation is the shared structured result of approval counting for
// both normal and `.parametron` repositories.
type approvalEvaluation struct {
	Approved                 bool
	SolePolicyAdminException bool
	Details                  map[string]any
}

// evaluateConfigRepoApproval evaluates the .parametron config-repository
// approval rule at merge time. Latest non-comment review decision per reviewer
// is used (a comment never changes an established decision). A normal approval
// requires an active policy admin other than the PR author and the actor who
// made the latest source-branch check-in, on the current source head. The sole
// policy-admin exception permits the author to use their own current-head
// approval only when they are the single active policy admin.
func evaluateConfigRepoApproval(
	reviews []model.WorkItemReview,
	authorID, actorID, lastCheckinActorID int64,
	hasLastCheckinActor bool,
	sourceHead string,
	activeAdmins map[int64]struct{},
	required int,
	defaulted bool,
	reason string,
) approvalEvaluation {
	if required < 1 {
		required = 1
	}
	latestDecision := latestDecisionReviews(reviews)
	validCount := 0
	staleCount := 0
	ineligibleCount := 0
	for _, reviewerID := range sortedReviewerIDs(latestDecision) {
		review := latestDecision[reviewerID]
		if review.Status != "approved" {
			continue
		}
		if review.CommitSHA != sourceHead {
			staleCount++
			continue
		}
		if reviewerID == authorID {
			ineligibleCount++
			continue
		}
		if hasLastCheckinActor && reviewerID == lastCheckinActorID {
			ineligibleCount++
			continue
		}
		if _, active := activeAdmins[reviewerID]; !active {
			ineligibleCount++
			continue
		}
		validCount++
	}
	if validCount >= required {
		return approvalEvaluation{Approved: true}
	}
	if actorID == authorID && len(activeAdmins) == 1 {
		if _, active := activeAdmins[actorID]; active {
			if review, exists := latestDecision[actorID]; exists && review.Status == "approved" && review.CommitSHA == sourceHead {
				return approvalEvaluation{Approved: true, SolePolicyAdminException: true}
			}
		}
	}
	details := map[string]any{
		"required":            required,
		"valid":               validCount,
		"missing":             required - validCount,
		"staleApprovals":      staleCount,
		"ineligibleApprovals": ineligibleCount,
		"defaulted":           defaulted,
	}
	if reason != "" {
		details["reason"] = reason
	}
	return approvalEvaluation{Details: details}
}

type changesRequestedBlocker struct {
	ReviewID         int64
	ReviewerID       int64
	ReviewerUsername string
	CommitSHA        string
}

// outstandingChangesRequested returns valid unresolved changes-requested
// blockers for a PR. The latest non-commented decision per reviewer is used, so
// a later same-reviewer approval resolves that reviewer's earlier request while
// comments never clear it. Author requests (legacy rows), disabled requesters,
// requesters without current repo:approve (and policy:admin for `.parametron`)
// permission, and legacy review rows dismissed by an ask-to-review-again
// request are ignored.
func (s *Service) outstandingChangesRequested(ctx context.Context, repo model.Repository, pr model.WorkItem) ([]changesRequestedBlocker, error) {
	reviews, err := s.store.ListWorkItemReviews(ctx, pr.ID)
	if err != nil {
		return nil, wrapWorkItemStorage(err)
	}
	dismissed, err := s.store.ListWorkItemReviewDismissals(ctx, pr.ID)
	if err != nil {
		return nil, model.NewError("storage_failed", "load review request dismissals failed")
	}
	latestDecision := latestDecisionReviews(reviews)
	blockers := make([]changesRequestedBlocker, 0)
	for _, reviewerID := range sortedReviewerIDs(latestDecision) {
		review := latestDecision[reviewerID]
		if review.Status != "changes_requested" {
			continue
		}
		if _, isDismissed := dismissed[review.ID]; isDismissed {
			continue
		}
		if reviewerID == pr.AuthorID {
			continue
		}
		user, err := s.store.GetUserByID(ctx, reviewerID)
		if err != nil {
			if model.Code(err) == "user_not_found" {
				continue
			}
			return nil, model.NewError("storage_failed", "load changes-requested reviewer failed")
		}
		if user.Disabled {
			continue
		}
		decision, err := s.repoAccessDecisionForRepo(ctx, user, repo)
		if err != nil {
			return nil, wrapPolicyStorageError(err)
		}
		if !decision.allowsIgnoringLifecycle(PermissionRepoApprove) {
			continue
		}
		if repo.IsConfigRepo && !decision.allowsIgnoringLifecycle(PermissionPolicyAdmin) {
			continue
		}
		blockers = append(blockers, changesRequestedBlocker{
			ReviewID: review.ID, ReviewerID: reviewerID, ReviewerUsername: user.Username, CommitSHA: review.CommitSHA,
		})
	}
	return blockers, nil
}

func (s *Service) unresolvedChangesRequestedBlockers(ctx context.Context, repo model.Repository, pr model.WorkItem) ([]map[string]any, error) {
	blockers, err := s.outstandingChangesRequested(ctx, repo, pr)
	if err != nil {
		return nil, err
	}
	details := make([]map[string]any, 0, len(blockers))
	for _, blocker := range blockers {
		details = append(details, map[string]any{
			"reviewerId":       blocker.ReviewerID,
			"reviewerUsername": blocker.ReviewerUsername,
			"commitSha":        blocker.CommitSHA,
		})
	}
	return details, nil
}

func (s *Service) approvalReviewerEligible(ctx context.Context, repo model.Repository, project model.Project, approvalTeam string, reviewerID int64) (bool, error) {
	isOwner := reviewerID == project.OwnerID
	if !isOwner {
		if approvalTeam == "" {
			return false, nil
		}
		teamSlugs, err := s.store.ListUserTeamSlugs(ctx, project.ID, reviewerID)
		if err != nil {
			return false, model.NewError("storage_failed", "load reviewer teams failed")
		}
		member := false
		for _, slug := range teamSlugs {
			if slug == approvalTeam {
				member = true
				break
			}
		}
		if !member {
			return false, nil
		}
	}
	user, err := s.store.GetUserByID(ctx, reviewerID)
	if err != nil {
		if model.Code(err) == "user_not_found" {
			return false, nil
		}
		return false, model.NewError("storage_failed", "load reviewer failed")
	}
	if user.Disabled {
		return false, nil
	}
	decision, err := s.repoAccessDecisionForRepo(ctx, user, repo)
	if err != nil {
		return false, wrapPolicyStorageError(err)
	}
	if !decision.allowsIgnoringLifecycle(PermissionRepoApprove) {
		return false, nil
	}
	return true, nil
}

// evaluateNormalRepoApproval evaluates the effective project approval policy
// for a normal repository PR at merge time, after branch locks and sourceHead
// resolution. It returns structured blocker details when not approved.
func (s *Service) evaluateNormalRepoApproval(
	ctx context.Context,
	repo model.Repository,
	project model.Project,
	pr model.WorkItem,
	sourceHead string,
) (approved bool, blockers map[string]any, err error) {
	effective, err := s.effectiveApprovalPolicyForProject(ctx, project.ID)
	if err != nil {
		return false, nil, err
	}
	if effective.Needed == 0 {
		return true, nil, nil
	}
	reviews, err := s.store.ListWorkItemReviews(ctx, pr.ID)
	if err != nil {
		return false, nil, wrapWorkItemStorage(err)
	}
	lastActorID, hasLastActor, err := s.store.LastCheckinActorID(ctx, repo.ID, pr.SourceBranch)
	if err != nil {
		return false, nil, model.NewError("storage_failed", "load last check-in actor failed")
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	latestDecision := latestDecisionReviews(reviews)
	validReviewers := make([]int64, 0)
	staleReviewers := make([]int64, 0)
	ineligibleReviewers := make([]int64, 0)
	for _, reviewerID := range sortedReviewerIDs(latestDecision) {
		review := latestDecision[reviewerID]
		if review.Status != "approved" {
			continue
		}
		headValid := review.CommitSHA != "" && review.CommitSHA == sourceHead
		if !headValid && !effective.AskAgain && review.CommitSHA != "" {
			ancestor, ancestorErr := gitstore.IsAncestor(ctx, repoDir, review.CommitSHA, sourceHead)
			if ancestorErr == nil && ancestor {
				headValid = true
			}
		}
		if !headValid {
			staleReviewers = append(staleReviewers, reviewerID)
			continue
		}
		if reviewerID == pr.AuthorID {
			ineligibleReviewers = append(ineligibleReviewers, reviewerID)
			continue
		}
		if hasLastActor && reviewerID == lastActorID {
			ineligibleReviewers = append(ineligibleReviewers, reviewerID)
			continue
		}
		eligible, err := s.approvalReviewerEligible(ctx, repo, project, effective.Team, reviewerID)
		if err != nil {
			return false, nil, err
		}
		if !eligible {
			ineligibleReviewers = append(ineligibleReviewers, reviewerID)
			continue
		}
		validReviewers = append(validReviewers, reviewerID)
	}
	if len(validReviewers) >= effective.Needed {
		return true, nil, nil
	}
	blockers = map[string]any{
		"required":            effective.Needed,
		"valid":               len(validReviewers),
		"missing":             effective.Needed - len(validReviewers),
		"staleApprovals":      len(staleReviewers),
		"ineligibleApprovals": len(ineligibleReviewers),
		"defaulted":           effective.Defaulted,
	}
	if effective.Reason != "" {
		blockers["reason"] = effective.Reason
	}
	return false, blockers, nil
}
