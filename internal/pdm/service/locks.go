package service

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/store"
)

// CheckoutAppendInput extends an existing lock group using graph resolution.
type CheckoutAppendInput struct {
	LockGroupID string   `json:"lock_group_id"`
	Branch      string   `json:"branch,omitempty"`
	Paths       []string `json:"paths,omitempty"`
	Partial     bool     `json:"partial,omitempty"`
}

// LockHeartbeatInput optionally restricts lease extension to one lock group.
type LockHeartbeatInput struct {
	LockGroupID string `json:"lock_group_id,omitempty"`
}

// LockHeartbeatResult reports extended locks and their new expiry.
type LockHeartbeatResult struct {
	RepoID        int64    `json:"repo_id"`
	LockGroupID   string   `json:"lock_group_id,omitempty"`
	ExtendedPaths []string `json:"extended_paths"`
	ExpiresAt     *string  `json:"expires_at,omitempty"`
}

// LockTransferInput selects the target user for a lock transfer.
type LockTransferInput struct {
	UserID   int64  `json:"user_id,omitempty"`
	Username string `json:"username,omitempty"`
}

// DependencyGraphInput is the graph ingestion request.
type DependencyGraphInput struct {
	CommitSHA string                 `json:"commit_sha"`
	Source    string                 `json:"source"`
	Edges     []model.DependencyEdge `json:"edges"`
}

func defaultLockPolicy() policypkg.LockPolicyCompiled {
	return policypkg.LockPolicyCompiled{
		HeartbeatIntervalMinutes: 15,
		ForceUnlock:              policypkg.PermissionRequirement{Permission: PermissionLocksForceUnlock},
		Transfer:                 policypkg.PermissionRequirement{Permission: PermissionLocksTransfer},
	}
}

func (s *Service) lockPolicyForProject(ctx context.Context, projectID int64) (policypkg.LockPolicyCompiled, error) {
	compiled, err := s.loadCompiledPolicy(ctx, projectID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return defaultLockPolicy(), nil
		}
		return policypkg.LockPolicyCompiled{}, wrapPolicyStorageError(err)
	}
	policy := compiled.LockPolicy
	if strings.TrimSpace(policy.ForceUnlock.Permission) == "" {
		policy.ForceUnlock.Permission = PermissionLocksForceUnlock
	}
	if strings.TrimSpace(policy.Transfer.Permission) == "" {
		policy.Transfer.Permission = PermissionLocksTransfer
	}
	return policy, nil
}

func leaseExpiry(policy policypkg.LockPolicyCompiled, now time.Time) *time.Time {
	if policy.LeaseHours == nil || *policy.LeaseHours <= 0 {
		return nil
	}
	expiry := now.Add(time.Duration(*policy.LeaseHours) * time.Hour).UTC()
	return &expiry
}

func matchesExcludePaths(patterns []string, candidate string) bool {
	for _, pattern := range patterns {
		if globMatch(pattern, candidate) {
			return true
		}
	}
	return false
}

func globMatch(pattern, value string) bool {
	return matchGlobSegments(strings.Split(pattern, "/"), strings.Split(value, "/"))
}

func matchGlobSegments(pattern, value []string) bool {
	if len(pattern) == 0 {
		return len(value) == 0
	}
	if pattern[0] == "**" {
		if matchGlobSegments(pattern[1:], value) {
			return true
		}
		if len(value) == 0 {
			return false
		}
		return matchGlobSegments(pattern, value[1:])
	}
	if len(value) == 0 {
		return false
	}
	matched, err := path.Match(pattern[0], value[0])
	if err != nil || !matched {
		return false
	}
	return matchGlobSegments(pattern[1:], value[1:])
}

// resolveDependencyLockPaths expands roots transitively through the graph with
// a visited set (cycle-safe) and splits excluded paths deterministically.
func resolveDependencyLockPaths(graph *model.DependencyGraph, roots []string, excludePatterns []string) ([]string, []string) {
	adjacency := map[string][]string{}
	if graph != nil {
		for _, edge := range graph.Edges {
			children := make([]string, 0, len(edge.DependsOn))
			children = append(children, edge.DependsOn...)
			sort.Strings(children)
			adjacency[edge.Path] = children
		}
	}
	visited := map[string]struct{}{}
	queue := append([]string{}, roots...)
	sort.Strings(queue)
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if _, seen := visited[current]; seen {
			continue
		}
		visited[current] = struct{}{}
		for _, child := range adjacency[current] {
			if _, seen := visited[child]; !seen {
				queue = append(queue, child)
			}
		}
	}
	all := make([]string, 0, len(visited))
	for candidate := range visited {
		all = append(all, candidate)
	}
	sort.Strings(all)
	lockPaths := make([]string, 0, len(all))
	excludedPaths := make([]string, 0)
	for _, candidate := range all {
		if matchesExcludePaths(excludePatterns, candidate) {
			excludedPaths = append(excludedPaths, candidate)
		} else {
			lockPaths = append(lockPaths, candidate)
		}
	}
	return lockPaths, excludedPaths
}

func validateCheckoutPaths(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, model.NewError("invalid_path", "paths must not be empty")
	}
	normalized := append([]string(nil), paths...)
	sort.Strings(normalized)
	for i, candidate := range normalized {
		if err := model.ValidateRepoPath(candidate); err != nil {
			return nil, err
		}
		if i > 0 && normalized[i-1] == candidate {
			return nil, model.NewError("invalid_path", "duplicate lock path")
		}
	}
	return normalized, nil
}

func lockActiveAt(lock model.FileLock, now time.Time) bool {
	if lock.ExpiresAt == nil {
		return true
	}
	parsed, err := time.Parse(time.RFC3339Nano, *lock.ExpiresAt)
	if err != nil {
		return false
	}
	return parsed.After(now)
}

func lockGroupExpiry(activeLocks []model.FileLock) (*time.Time, *string, error) {
	if len(activeLocks) == 0 {
		return nil, nil, nil
	}
	var earliest *time.Time
	earliestText := ""
	for _, lock := range activeLocks {
		if lock.ExpiresAt == nil {
			continue
		}
		parsed, err := time.Parse(time.RFC3339Nano, *lock.ExpiresAt)
		if err != nil {
			return nil, nil, model.NewError("storage_failed", "parse lock expiry failed")
		}
		if earliest == nil || parsed.Before(*earliest) || (parsed.Equal(*earliest) && (earliestText == "" || *lock.ExpiresAt < earliestText)) {
			candidate := parsed
			earliest = &candidate
			earliestText = *lock.ExpiresAt
		}
	}
	if earliest == nil {
		return nil, nil, nil
	}
	return earliest, &earliestText, nil
}

func cloneStringPtr(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

// CheckoutAppend extends an existing lock group. For file-scope groups only
// explicitly requested paths are added; dependencies-scope groups keep cached
// graph expansion with policy exclude paths. The original group expiry is
// preserved for all locks and returned as lock_expires_at.
func (s *Service) CheckoutAppend(
	ctx context.Context,
	actor model.User,
	repoID int64,
	input CheckoutAppendInput,
	meta RequestMeta,
) (CheckoutResult, error) {
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return CheckoutResult{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, repo, PermissionRepoCheckout); err != nil {
		return CheckoutResult{}, err
	}
	groupID := strings.TrimSpace(input.LockGroupID)
	if groupID == "" {
		return CheckoutResult{}, model.NewError("invalid_request", "lock_group_id is required")
	}
	requestedPaths := make([]string, 0)
	if len(input.Paths) > 0 {
		validated, err := validateCheckoutPaths(input.Paths)
		if err != nil {
			return CheckoutResult{}, err
		}
		requestedPaths = validated
	}
	branchForLock := strings.TrimSpace(input.Branch)
	if branchForLock == "" {
		branchForLock = repo.DefaultBranch
	}
	if err := model.ValidateBranchName(branchForLock); err != nil {
		return CheckoutResult{}, err
	}
	unlock := s.locks.lock(fmt.Sprintf("%d/%s", repo.ID, branchForLock))
	defer unlock()
	branch, headSHA, headExists, err := s.resolveBranchSelection(ctx, repo, input.Branch)
	if err != nil {
		return CheckoutResult{}, err
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	baseCommitSHA := ""
	if headExists {
		baseCommitSHA = headSHA
	}
	treeFiles, err := gitstore.ListTreeFiles(ctx, repoDir, baseCommitSHA)
	if err != nil {
		return CheckoutResult{}, model.NewError("storage_failed", "read repository tree failed")
	}
	now := time.Now().UTC()
	for _, file := range treeFiles {
		if _, err := s.objects.Stat(ctx, file.SHA256); err != nil {
			if errors.Is(err, objstore.ErrObjectNotFound) {
				return CheckoutResult{}, model.NewErrorWithDetails("storage_failed", "referenced object is missing from object storage", map[string]any{
					"path": file.Path, "sha256": file.SHA256,
				})
			}
			return CheckoutResult{}, model.NewError("storage_failed", "object storage stat failed")
		}
	}

	groupLocks, err := s.store.GetLockGroup(ctx, repo.ID, groupID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return CheckoutResult{}, model.NewErrorWithDetails("not_found", "lock group is released or expired", map[string]any{"lockGroupId": groupID})
		}
		return CheckoutResult{}, model.NewError("storage_failed", "load lock group failed")
	}
	activeLocks := make([]model.FileLock, 0, len(groupLocks))
	for _, lock := range groupLocks {
		if lock.OwnerID != actor.ID {
			return CheckoutResult{}, model.ErrForbidden
		}
	}
	for _, lock := range groupLocks {
		if lockActiveAt(lock, now) {
			activeLocks = append(activeLocks, lock)
		}
	}
	if len(activeLocks) == 0 || len(activeLocks) != len(groupLocks) {
		// Expired or partially expired groups are closed and never revived.
		return CheckoutResult{}, model.NewErrorWithDetails("not_found", "lock group is released or expired", map[string]any{"lockGroupId": groupID})
	}
	groupExpiryTime, groupExpiryText, err := lockGroupExpiry(activeLocks)
	if err != nil {
		return CheckoutResult{}, err
	}
	existingSet := map[string]struct{}{}
	for _, lock := range activeLocks {
		existingSet[lock.Path] = struct{}{}
	}

	policy, err := s.lockPolicyForProject(ctx, repo.ProjectID)
	if err != nil {
		return CheckoutResult{}, err
	}
	scope := strings.TrimSpace(groupLocks[0].Scope)
	if scope == "" {
		scope = "file"
	}
	newCandidates := make([]string, 0)
	excludedPaths := []string{}
	if scope == "repo" {
		// A repo-scope lock already covers the entire repository; appending
		// additional paths is a no-op that preserves the existing group.
	} else if scope == "dependencies" {
		roots := make([]string, 0, len(activeLocks)+len(requestedPaths))
		for _, lock := range activeLocks {
			roots = append(roots, lock.Path)
		}
		roots = append(roots, requestedPaths...)
		sort.Strings(roots)
		roots = uniqueStrings(roots)
		graph, err := s.latestDependencyGraphOptional(ctx, repo.ID)
		if err != nil {
			return CheckoutResult{}, err
		}
		expanded, excluded := resolveDependencyLockPaths(graph, roots, policy.ExcludePaths)
		excludedPaths = excluded
		for _, candidate := range expanded {
			if _, exists := existingSet[candidate]; !exists {
				newCandidates = append(newCandidates, candidate)
			}
		}
	} else {
		// File-scope groups only gain explicitly requested files; no graph
		// expansion and no dependency exclude processing.
		for _, candidate := range requestedPaths {
			if _, exists := existingSet[candidate]; !exists {
				newCandidates = append(newCandidates, candidate)
			}
		}
	}
	if len(newCandidates) > 0 {
		s.callCheckoutAppendPreStoreHook()
		var savedExpiry *string
		acquired, conflicts, err := s.store.AcquireFileLocksWithOptions(ctx, store.AcquireFileLocksParams{
			RepoID: repo.ID, OwnerID: actor.ID, LockGroupID: groupID, Branch: branch,
			Scope: scope, Paths: newCandidates, ExpiresAt: groupExpiryTime,
			Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
		}, store.AcquireLocksOptions{Partial: input.Partial, AppendToGroup: true, AppendExpiresAt: &savedExpiry})
		if err != nil {
			if model.Code(err) == "not_found" {
				return CheckoutResult{}, model.NewErrorWithDetails("not_found", "lock group is released or expired", map[string]any{"lockGroupId": groupID})
			}
			return CheckoutResult{}, err
		}
		groupExpiryText = savedExpiry
		if len(acquired) > 0 {
			acquiredPaths := make([]string, 0, len(acquired))
			for _, lock := range acquired {
				acquiredPaths = append(acquiredPaths, lock.Path)
			}
			sort.Strings(acquiredPaths)
			s.enqueueNotificationBestEffort(ctx, NotificationEvent{
				ProjectID: repo.ProjectID, RepoID: repo.ID, ActorID: actor.ID,
				EventType: "repo.lock_acquired", TargetType: "lock_group", TargetID: groupID,
				Summary: fmt.Sprintf("locked %d additional file(s) on %s", len(acquiredPaths), branch),
				Diff: map[string]any{
					"lock_group_id": groupID, "branch": branch, "scope": scope, "paths": acquiredPaths,
				},
			}, now)
		}
		if input.Partial {
			result, err := s.buildCheckoutResult(ctx, repo, actor, branch, baseCommitSHA, scope, groupID, treeFiles, now, true, conflicts, excludedPaths)
			if err != nil {
				return CheckoutResult{}, err
			}
			result.LockExpiresAt = cloneStringPtr(groupExpiryText)
			return result, nil
		}
	}
	result, err := s.buildCheckoutResult(ctx, repo, actor, branch, baseCommitSHA, scope, groupID, treeFiles, now, input.Partial, nil, excludedPaths)
	if err != nil {
		return CheckoutResult{}, err
	}
	result.LockExpiresAt = cloneStringPtr(groupExpiryText)
	return result, nil
}

func (s *Service) latestDependencyGraphOptional(ctx context.Context, repoID int64) (*model.DependencyGraph, error) {
	graph, err := s.store.GetLatestRepoDependencyGraph(ctx, repoID)
	if err != nil {
		if model.Code(err) == "dependency_graph_not_found" {
			return nil, nil
		}
		return nil, model.NewError("storage_failed", "load dependency graph failed")
	}
	return &graph, nil
}

func (s *Service) buildCheckoutResult(
	ctx context.Context,
	repo model.Repository,
	actor model.User,
	branch, baseCommitSHA, scope, lockGroupID string,
	treeFiles []gitstore.TreeFile,
	now time.Time,
	partial bool,
	conflicts []model.LockConflict,
	excludedPaths []string,
) (CheckoutResult, error) {
	activeLocks, err := s.store.ActiveLocksForRepoOwner(ctx, repo.ID, actor.ID, now)
	if err != nil {
		return CheckoutResult{}, model.NewError("storage_failed", "load active locks failed")
	}
	locksByPath := make(map[string]model.FileLock, len(activeLocks))
	var repoLock *model.FileLock
	for i, lock := range activeLocks {
		if lock.Scope == "repo" {
			captured := activeLocks[i]
			repoLock = &captured
			continue
		}
		locksByPath[lock.Path] = lock
	}
	files := make([]CheckoutFile, 0, len(treeFiles))
	for _, file := range treeFiles {
		entry := CheckoutFile{
			Path:          file.Path,
			SHA256:        file.SHA256,
			SizeBytes:     file.SizeBytes,
			BaseCommitSHA: baseCommitSHA,
			DownloadURL:   s.presignedGetURL(file.SHA256, now),
		}
		lock, ok := locksByPath[file.Path]
		if repoLock != nil {
			lock, ok = *repoLock, true
		}
		if ok {
			lockID := lock.ID
			entry.Locked = true
			entry.Writable = true
			entry.LockID = &lockID
			entry.LockGroupID = lock.LockGroupID
		}
		files = append(files, entry)
	}
	resultConflicts := conflicts
	if resultConflicts == nil {
		resultConflicts = []model.LockConflict{}
	}
	sort.Slice(resultConflicts, func(i, j int) bool { return resultConflicts[i].Path < resultConflicts[j].Path })
	resultExcluded := append([]string{}, excludedPaths...)
	sort.Strings(resultExcluded)
	return CheckoutResult{
		RepoID:        repo.ID,
		ProjectID:     repo.ProjectID,
		Branch:        branch,
		BaseCommitSHA: baseCommitSHA,
		LockScope:     scope,
		LockGroupID:   lockGroupID,
		Files:         files,
		Partial:       partial,
		Conflicts:     resultConflicts,
		ExcludedPaths: resultExcluded,
	}, nil
}

func uniqueStrings(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	unique := make([]string, 0, len(values))
	for i, value := range values {
		if i > 0 && values[i-1] == value {
			continue
		}
		unique = append(unique, value)
	}
	return unique
}

// LockHolder is the safe holder identity returned by the lock listing API.
type LockHolder struct {
	ID       int64  `json:"id"`
	Username string `json:"username"`
}

// RepositoryLock is one active repository lock with safe public fields.
type RepositoryLock struct {
	ID          int64      `json:"id"`
	LockGroupID string     `json:"lock_group_id"`
	Scope       string     `json:"scope"`
	Path        *string    `json:"path,omitempty"`
	Holder      LockHolder `json:"holder"`
	CreatedAt   string     `json:"created_at"`
	ExpiresAt   *string    `json:"expires_at"`
}

// RepositoryLocksResult is the active lock listing for one repository.
type RepositoryLocksResult struct {
	Locks []RepositoryLock `json:"locks"`
}

// ListRepositoryLocks returns active (non-expired) locks for one repository.
// It requires repository read permission and never exposes tokens, emails, or
// internal credentials.
func (s *Service) ListRepositoryLocks(ctx context.Context, actor model.User, repoID int64) (RepositoryLocksResult, error) {
	if _, err := s.authorizeRepoBrowse(ctx, actor, repoID); err != nil {
		return RepositoryLocksResult{}, err
	}
	active, err := s.store.ListActiveRepositoryLocks(ctx, repoID, time.Now().UTC())
	if err != nil {
		return RepositoryLocksResult{}, model.NewError("storage_failed", "load active repository locks failed")
	}
	locks := make([]RepositoryLock, 0, len(active))
	for _, item := range active {
		lock := item.Lock
		entry := RepositoryLock{
			ID:          lock.ID,
			LockGroupID: lock.LockGroupID,
			Scope:       lock.Scope,
			Holder:      LockHolder{ID: lock.OwnerID, Username: item.Username},
			CreatedAt:   lock.CreatedAt,
			ExpiresAt:   cloneStringPtr(lock.ExpiresAt),
		}
		if lock.Scope != "repo" {
			path := lock.Path
			entry.Path = &path
		}
		locks = append(locks, entry)
	}
	return RepositoryLocksResult{Locks: locks}, nil
}

// HeartbeatLocks extends the lease of active locks owned by the actor.
func (s *Service) HeartbeatLocks(
	ctx context.Context,
	actor model.User,
	repoID int64,
	input LockHeartbeatInput,
	meta RequestMeta,
) (LockHeartbeatResult, error) {
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return LockHeartbeatResult{}, err
	}
	decision, err := s.repoAccessDecisionForRepo(ctx, actor, repo)
	if err != nil {
		return LockHeartbeatResult{}, err
	}
	if repo.IsConfigRepo && !decision.allows(PermissionPolicyAdmin) {
		return LockHeartbeatResult{}, model.ErrForbidden
	}
	if !decision.allows(PermissionRepoCheckout) && !decision.allows(PermissionRepoWrite) {
		return LockHeartbeatResult{}, model.ErrForbidden
	}
	groupID := strings.TrimSpace(input.LockGroupID)
	if groupID != "" {
		groupLocks, err := s.store.GetLockGroup(ctx, repo.ID, groupID)
		if err != nil {
			if model.Code(err) == "not_found" {
				return LockHeartbeatResult{}, model.ErrNotFound
			}
			return LockHeartbeatResult{}, model.NewError("storage_failed", "load lock group failed")
		}
		for _, lock := range groupLocks {
			if lock.OwnerID != actor.ID {
				return LockHeartbeatResult{}, model.ErrForbidden
			}
		}
	}
	policy, err := s.lockPolicyForProject(ctx, repo.ProjectID)
	if err != nil {
		return LockHeartbeatResult{}, err
	}
	now := time.Now().UTC()
	expiry := leaseExpiry(policy, now)
	updated, err := s.store.ExtendLocksForOwner(ctx, store.ExtendLocksForOwnerParams{
		RepoID: repo.ID, OwnerID: actor.ID, LockGroupID: groupID,
		ExpiresAt: expiry, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		return LockHeartbeatResult{}, model.NewError("storage_failed", "extend locks failed")
	}
	paths := make([]string, 0, len(updated))
	for _, lock := range updated {
		paths = append(paths, lock.Path)
	}
	sort.Strings(paths)
	result := LockHeartbeatResult{RepoID: repo.ID, LockGroupID: groupID, ExtendedPaths: paths}
	if expiry != nil {
		formatted := expiry.UTC().Format(time.RFC3339Nano)
		result.ExpiresAt = &formatted
	}
	return result, nil
}

// TransferLock transfers one lock to another user with policy authority checks.
func (s *Service) TransferLock(
	ctx context.Context,
	actor model.User,
	repoID, lockID int64,
	input LockTransferInput,
	meta RequestMeta,
) (model.FileLock, error) {
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return model.FileLock{}, err
	}
	decision, err := s.repoAccessDecisionForRepo(ctx, actor, repo)
	if err != nil {
		return model.FileLock{}, err
	}
	policy, err := s.lockPolicyForProject(ctx, repo.ProjectID)
	if err != nil {
		return model.FileLock{}, err
	}
	if repo.IsConfigRepo && !decision.allows(PermissionPolicyAdmin) {
		return model.FileLock{}, model.ErrForbidden
	}
	if !decision.allows(policy.Transfer.Permission) {
		return model.FileLock{}, model.ErrForbidden
	}
	if lockID <= 0 {
		return model.FileLock{}, model.NewError("invalid_request", "lock id is required")
	}
	lock, err := s.store.GetLockByID(ctx, repo.ID, lockID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return model.FileLock{}, model.ErrNotFound
		}
		return model.FileLock{}, model.NewError("storage_failed", "load lock failed")
	}
	now := time.Now().UTC()
	if !lockActiveAt(lock, now) {
		return model.FileLock{}, model.ErrNotFound
	}

	userID := input.UserID
	username := strings.TrimSpace(input.Username)
	if userID > 0 && username != "" {
		return model.FileLock{}, model.NewError("invalid_request", "provide either user_id or username, not both")
	}
	if userID <= 0 && username == "" {
		return model.FileLock{}, model.NewError("invalid_request", "target user_id or username is required")
	}
	var target model.User
	if userID > 0 {
		target, err = s.store.GetUserByID(ctx, userID)
	} else {
		target, err = s.store.GetUserByUsername(ctx, username)
	}
	if err != nil {
		if model.Code(err) == "user_not_found" || model.Code(err) == "not_found" {
			return model.FileLock{}, model.NewErrorWithDetails("user_not_found", "user not found", map[string]any{
				"userId": input.UserID, "username": input.Username,
			})
		}
		return model.FileLock{}, model.NewError("storage_failed", "load transfer target failed")
	}
	if target.ID == lock.OwnerID {
		return model.FileLock{}, model.NewErrorWithDetails("invalid_transfer_target", "target user already owns the lock", map[string]any{
			"targetUserId": target.ID, "lockId": lock.ID,
		})
	}
	targetDecision, err := s.repoAccessDecisionForRepo(ctx, target, repo)
	if err != nil {
		return model.FileLock{}, err
	}
	if (!targetDecision.allows(PermissionRepoCheckout) && !targetDecision.allows(PermissionRepoWrite)) ||
		(repo.IsConfigRepo && !targetDecision.allows(PermissionPolicyAdmin)) {
		return model.FileLock{}, model.NewErrorWithDetails("invalid_transfer_target", "target user cannot hold repository locks", map[string]any{
			"targetUserId": target.ID,
		})
	}
	updated, err := s.store.TransferLock(ctx, store.TransferLockParams{
		RepoID: repo.ID, LockID: lock.ID, TargetUserID: target.ID, ActorID: actor.ID,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		var domainErr *model.Error
		if errors.As(err, &domainErr) {
			return model.FileLock{}, err
		}
		return model.FileLock{}, model.NewError("storage_failed", "transfer lock failed")
	}
	s.enqueueNotificationBestEffort(ctx, NotificationEvent{
		ProjectID: repo.ProjectID, RepoID: repo.ID, ActorID: actor.ID,
		EventType: "repo.lock_transferred", TargetType: "lock_group", TargetID: updated.LockGroupID,
		Summary: fmt.Sprintf("lock on %s transferred to %s", updated.Path, target.Username),
		Diff: map[string]any{
			"lock_id": updated.ID, "lock_group_id": updated.LockGroupID, "path": updated.Path,
			"from_user_id": lock.OwnerID, "to_user_id": target.ID,
		},
	}, now)
	return updated, nil
}

// IngestDependencyGraph validates and caches the dependency graph for a commit.
func (s *Service) IngestDependencyGraph(
	ctx context.Context,
	actor model.User,
	repoID int64,
	input DependencyGraphInput,
	meta RequestMeta,
) (model.DependencyGraph, error) {
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return model.DependencyGraph{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, repo, PermissionRepoWrite); err != nil {
		return model.DependencyGraph{}, err
	}
	commitSHA := strings.TrimSpace(input.CommitSHA)
	if !baseCommitPattern.MatchString(commitSHA) {
		return model.DependencyGraph{}, model.NewError("invalid_commit", "commit_sha must be a full commit object id")
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	exists, err := gitstore.CommitExists(ctx, repoDir, commitSHA)
	if err != nil {
		return model.DependencyGraph{}, model.NewError("storage_failed", "check commit failed")
	}
	if !exists {
		return model.DependencyGraph{}, model.NewError("invalid_commit", "commit does not exist in repository")
	}
	source := strings.TrimSpace(input.Source)
	if source != "local_checkin" && source != "runner_engine" {
		return model.DependencyGraph{}, model.NewErrorWithDetails("invalid_dependency_graph", "source must be local_checkin or runner_engine", map[string]any{"source": source})
	}
	seenParents := map[string]struct{}{}
	normalizedEdges := make([]model.DependencyEdge, 0, len(input.Edges))
	for i, edge := range input.Edges {
		if err := model.ValidateRepoPath(edge.Path); err != nil {
			return model.DependencyGraph{}, model.NewErrorWithDetails("invalid_dependency_graph", "graph edge path is invalid", map[string]any{
				"edgeIndex": i, "path": edge.Path,
			})
		}
		if _, exists := seenParents[edge.Path]; exists {
			return model.DependencyGraph{}, model.NewErrorWithDetails("invalid_dependency_graph", "duplicate graph edge path", map[string]any{"path": edge.Path})
		}
		seenParents[edge.Path] = struct{}{}
		seenChildren := map[string]struct{}{}
		children := make([]string, 0, len(edge.DependsOn))
		for j, child := range edge.DependsOn {
			if err := model.ValidateRepoPath(child); err != nil {
				return model.DependencyGraph{}, model.NewErrorWithDetails("invalid_dependency_graph", "graph dependency path is invalid", map[string]any{
					"edgeIndex": i, "dependencyIndex": j, "path": child,
				})
			}
			if child == edge.Path {
				return model.DependencyGraph{}, model.NewErrorWithDetails("invalid_dependency_graph", "graph edge cannot depend on itself", map[string]any{"path": edge.Path})
			}
			if _, exists := seenChildren[child]; exists {
				return model.DependencyGraph{}, model.NewErrorWithDetails("invalid_dependency_graph", "duplicate graph dependency", map[string]any{
					"path": edge.Path, "dependency": child,
				})
			}
			seenChildren[child] = struct{}{}
			children = append(children, child)
		}
		sort.Strings(children)
		if children == nil {
			children = []string{}
		}
		normalizedEdges = append(normalizedEdges, model.DependencyEdge{Path: edge.Path, DependsOn: children})
	}
	sort.Slice(normalizedEdges, func(i, j int) bool { return normalizedEdges[i].Path < normalizedEdges[j].Path })
	graph, err := s.store.UpsertRepoDependencyGraph(ctx, store.UpsertRepoDependencyGraphParams{
		RepoID: repo.ID, CommitSHA: commitSHA, Source: source, Edges: normalizedEdges,
		ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		var domainErr *model.Error
		if errors.As(err, &domainErr) {
			return model.DependencyGraph{}, err
		}
		return model.DependencyGraph{}, model.NewError("storage_failed", "persist dependency graph failed")
	}
	return graph, nil
}

// GetLatestDependencyGraph returns the latest cached graph for read access.
func (s *Service) GetLatestDependencyGraph(ctx context.Context, actor model.User, repoID int64) (model.DependencyGraph, error) {
	repo, _, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return model.DependencyGraph{}, err
	}
	if !decision.allows(PermissionRepoRead) {
		return model.DependencyGraph{}, model.ErrForbidden
	}
	graph, err := s.store.GetLatestRepoDependencyGraph(ctx, repo.ID)
	if err != nil {
		if model.Code(err) == "dependency_graph_not_found" {
			return model.DependencyGraph{}, model.ErrDependencyGraphNotFound
		}
		return model.DependencyGraph{}, model.NewError("storage_failed", "load dependency graph failed")
	}
	if graph.Edges == nil {
		graph.Edges = []model.DependencyEdge{}
	}
	return graph, nil
}

func (s *Service) extendLocksAfterCheckin(ctx context.Context, actorID int64, repo model.Repository, now time.Time, meta RequestMeta) error {
	active, err := s.store.ActiveLocksForRepoOwner(ctx, repo.ID, actorID, now)
	if err != nil {
		return model.NewError("storage_failed", "load active locks after check-in failed")
	}
	repoGroups := map[string]struct{}{}
	for _, lock := range active {
		if lock.Scope == "repo" {
			repoGroups[lock.LockGroupID] = struct{}{}
		}
	}
	groupIDs := make([]string, 0, len(repoGroups))
	for groupID := range repoGroups {
		groupIDs = append(groupIDs, groupID)
	}
	sort.Strings(groupIDs)
	for _, groupID := range groupIDs {
		if _, err := s.store.ReleaseLockGroup(ctx, store.ReleaseLockGroupParams{
			RepoID: repo.ID, OwnerID: actorID, LockGroupID: groupID,
			Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
		}); err != nil {
			if model.Code(err) == "not_found" {
				continue
			}
			return model.NewError("storage_failed", "release repo lock after check-in failed")
		}
	}
	policy, err := s.lockPolicyForProject(ctx, repo.ProjectID)
	if err != nil {
		return err
	}
	expiry := leaseExpiry(policy, now)
	if expiry == nil {
		return nil
	}
	if _, err := s.store.ExtendLocksForOwner(ctx, store.ExtendLocksForOwnerParams{
		RepoID: repo.ID, OwnerID: actorID, ExpiresAt: expiry,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	}); err != nil {
		return model.NewError("storage_failed", "extend lock leases failed")
	}
	return nil
}
