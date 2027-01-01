package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/store"
)

type branchLocker struct {
	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func newBranchLocker() *branchLocker {
	return &branchLocker{locks: make(map[string]*sync.Mutex)}
}

func (l *branchLocker) lock(key string) func() {
	l.mu.Lock()
	mutex, ok := l.locks[key]
	if !ok {
		mutex = &sync.Mutex{}
		l.locks[key] = mutex
	}
	l.mu.Unlock()
	mutex.Lock()
	return mutex.Unlock
}

// CheckoutInput is the API input for checkout.
type CheckoutInput struct {
	Scope        string   `json:"scope"`
	Branch       string   `json:"branch,omitempty"`
	Paths        []string `json:"paths"`
	Partial      bool     `json:"partial,omitempty"`
	CreateBranch bool     `json:"create_branch,omitempty"`
	StartPoint   string   `json:"start_point,omitempty"`
}

// CheckoutFile describes one repository file in the checkout response.
type CheckoutFile struct {
	Path          string `json:"path"`
	SHA256        string `json:"sha256"`
	SizeBytes     int64  `json:"size_bytes"`
	BaseCommitSHA string `json:"base_commit_sha"`
	Locked        bool   `json:"locked"`
	Writable      bool   `json:"writable"`
	LockID        *int64 `json:"lock_id,omitempty"`
	LockGroupID   string `json:"lock_group_id,omitempty"`
	DownloadURL   string `json:"download_url"`
}

// CheckoutResult is the checkout response.
type CheckoutResult struct {
	RepoID        int64                `json:"repo_id"`
	ProjectID     int64                `json:"project_id"`
	Branch        string               `json:"branch"`
	BaseCommitSHA string               `json:"base_commit_sha"`
	LockScope     string               `json:"lock_scope"`
	LockGroupID   string               `json:"lock_group_id"`
	LockExpiresAt *string              `json:"lock_expires_at"`
	Files         []CheckoutFile       `json:"files"`
	Partial       bool                 `json:"partial,omitempty"`
	Conflicts     []model.LockConflict `json:"conflicts,omitempty"`
	ExcludedPaths []string             `json:"excluded_paths,omitempty"`
}

// CheckinInput is the API input for check-in.
type CheckinInput struct {
	Branch         string                `json:"branch,omitempty"`
	BaseCommitSHA  string                `json:"base_commit_sha"`
	IdempotencyKey string                `json:"idempotency_key"`
	RequestHash    string                `json:"request_hash"`
	Message        string                `json:"message,omitempty"`
	Changes        []model.CheckinChange `json:"changes"`
}

// CheckinResult is the check-in response shared by fresh and idempotent runs.
type CheckinResult struct {
	RepoID         int64    `json:"repo_id"`
	Branch         string   `json:"branch"`
	BaseCommitSHA  string   `json:"base_commit_sha"`
	CommitSHA      string   `json:"commit_sha"`
	RequestHash    string   `json:"request_hash"`
	IdempotencyKey string   `json:"idempotency_key"`
	ChangedPaths   []string `json:"changed_paths"`
}

// LockReleaseResult is the lock-release response.
type LockReleaseResult struct {
	RepoID        int64    `json:"repo_id"`
	LockGroupID   string   `json:"lock_group_id"`
	ReleasedPaths []string `json:"released_paths"`
}

var idempotencyKeyPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
var baseCommitPattern = regexp.MustCompile(`^[0-9a-f]{40}(?:[0-9a-f]{24})?$`)

func (s *Service) resolveBranchSelection(ctx context.Context, repo model.Repository, requested string) (branch, head string, exists bool, err error) {
	branch = strings.TrimSpace(requested)
	if branch == "" {
		branch = repo.DefaultBranch
	}
	if err := model.ValidateBranchName(branch); err != nil {
		return "", "", false, err
	}
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	head, exists, err = gitstore.Head(ctx, repoDir, branch)
	if err != nil {
		return "", "", false, model.NewError("storage_failed", "read repository head failed")
	}
	if !exists && branch != repo.DefaultBranch {
		return "", "", false, model.ErrBranchNotFound
	}
	return branch, head, exists, nil
}

func (s *Service) releaseCheckoutLocksBestEffort(
	ctx context.Context,
	actorID, repoID int64,
	lockGroupID string,
	meta RequestMeta,
	now time.Time,
) {
	if lockGroupID == "" {
		return
	}
	_, _ = s.store.ReleaseLockGroup(context.WithoutCancel(ctx), store.ReleaseLockGroupParams{
		RepoID: repoID, OwnerID: actorID, LockGroupID: lockGroupID,
		Origin: normalizeMetaOrigin(meta), IPAddress: meta.IPAddress, Now: now,
	})
}

func (s *Service) rollbackCheckoutBranch(ctx context.Context, repoDir, branch, startCommit string) error {
	head, exists, err := gitstore.Head(ctx, repoDir, branch)
	if err != nil {
		return model.NewError("storage_failed", "read checkout branch head failed")
	}
	if !exists {
		return nil
	}
	if head != startCommit {
		return model.NewErrorWithDetails("storage_failed", "checkout branch changed during rollback", map[string]any{
			"branch": branch, "expectedHead": startCommit, "actualHead": head,
		})
	}
	if err := gitstore.DeleteRefCAS(ctx, repoDir, branch, startCommit); err != nil {
		return model.NewError("storage_failed", "rollback checkout branch failed")
	}
	return nil
}

// Checkout validates the lock request, optionally creates a new branch (with
// repo:checkout authorization and no repo:write requirement), acquires
// repository-global locks (file or dependency scope, atomic or partial), and
// returns the repository tree with per-path lock and writable state plus
// presigned download URLs. When create_branch is true, branch creation and
// lock acquisition behave as one operation: locks are acquired first, any
// failure rolls back both the branch and locks, and lock acquisition failure
// never leaves a newly created branch behind.
func (s *Service) Checkout(
	ctx context.Context,
	actor model.User,
	repoID int64,
	input CheckoutInput,
	meta RequestMeta,
) (CheckoutResult, error) {
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return CheckoutResult{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, repo, PermissionRepoCheckout); err != nil {
		return CheckoutResult{}, err
	}

	scope := strings.TrimSpace(input.Scope)
	if scope == "" {
		scope = "file"
	}
	if scope != "file" && scope != "dependencies" && scope != "repo" {
		return CheckoutResult{}, model.ErrUnsupportedLockScope
	}
	var paths []string
	if scope == "repo" {
		// Repo-scope locks cover the whole repository and do not select files.
		paths = []string{model.RepoLockPath}
	} else {
		var pathErr error
		paths, pathErr = validateCheckoutPaths(input.Paths)
		if pathErr != nil {
			return CheckoutResult{}, pathErr
		}
	}

	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	branch := ""
	baseCommitSHA := ""
	startPoint := ""
	if input.CreateBranch {
		branch = strings.TrimSpace(input.Branch)
		if err := model.ValidateBranchName(branch); err != nil {
			return CheckoutResult{}, err
		}
		if branch == repo.DefaultBranch {
			return CheckoutResult{}, model.ErrBranchExists
		}
		unlock := s.locks.lock(fmt.Sprintf("%d/%s", repo.ID, branch))
		defer unlock()
		pendingMerge, err := s.hasPendingMergeIntentForBranchName(ctx, repo.ID, branch)
		if err != nil {
			return CheckoutResult{}, err
		}
		if pendingMerge {
			return CheckoutResult{}, model.ErrMergeInProgress
		}
		if conflicting, err := s.branchNameConflict(ctx, repoDir, branch); err != nil {
			return CheckoutResult{}, err
		} else if conflicting != "" {
			return CheckoutResult{}, branchConflictError(branch, conflicting)
		}
		startPoint = strings.TrimSpace(input.StartPoint)
		startCommit, err := s.resolveBranchStartCommit(ctx, repo, repoDir, startPoint)
		if err != nil {
			return CheckoutResult{}, err
		}
		baseCommitSHA = startCommit
	} else {
		headSHA := ""
		headExists := false
		branch, headSHA, headExists, err = s.resolveBranchSelection(ctx, repo, input.Branch)
		if err != nil {
			return CheckoutResult{}, err
		}
		if headExists {
			baseCommitSHA = headSHA
		}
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
					"path":   file.Path,
					"sha256": file.SHA256,
				})
			}
			return CheckoutResult{}, model.NewError("storage_failed", "object storage stat failed")
		}
	}

	policy, err := s.lockPolicyForProject(ctx, repo.ProjectID)
	if err != nil {
		return CheckoutResult{}, err
	}
	lockPaths := paths
	excludedPaths := []string{}
	if scope == "dependencies" {
		graph, err := s.latestDependencyGraphOptional(ctx, repo.ID)
		if err != nil {
			return CheckoutResult{}, err
		}
		lockPaths, excludedPaths = resolveDependencyLockPaths(graph, paths, policy.ExcludePaths)
	} else if scope == "repo" {
		lockPaths = []string{model.RepoLockPath}
	}
	effectivePartial := input.Partial && scope != "repo"
	if input.CreateBranch && len(lockPaths) == 0 {
		return CheckoutResult{}, model.NewErrorWithDetails("invalid_request",
			"no lockable paths remain for branch creation after exclude rules",
			map[string]any{"branch": branch, "scope": scope, "paths": paths, "excludedPaths": excludedPaths})
	}

	lockGroupID, err := newLockGroupID()
	if err != nil {
		return CheckoutResult{}, model.NewError("storage_failed", "generate lock group id failed")
	}
	conflicts := []model.LockConflict{}
	acquiredPaths := []string{}
	var groupLockExpiresAt *string
	createdBranch := false
	rollback := func(cause error) (CheckoutResult, error) {
		cleanupCtx := context.WithoutCancel(ctx)
		var rollbackErr error
		if createdBranch {
			rollbackErr = s.rollbackCheckoutBranch(cleanupCtx, repoDir, branch, baseCommitSHA)
		}
		s.releaseCheckoutLocksBestEffort(cleanupCtx, actor.ID, repo.ID, lockGroupID, meta, now)
		if rollbackErr != nil {
			return CheckoutResult{}, model.NewErrorWithDetails("storage_failed", "checkout rollback failed", map[string]any{
				"branch": branch, "cause": cause.Error(),
			})
		}
		return CheckoutResult{}, cause
	}
	if len(lockPaths) > 0 {
		expiry := leaseExpiry(policy, now)
		acquired, conflictRows, err := s.store.AcquireFileLocksWithOptions(ctx, store.AcquireFileLocksParams{
			RepoID:      repo.ID,
			OwnerID:     actor.ID,
			LockGroupID: lockGroupID,
			Branch:      branch,
			Scope:       scope,
			Paths:       lockPaths,
			ExpiresAt:   expiry,
			Origin:      meta.Origin,
			IPAddress:   meta.IPAddress,
			Now:         now,
		}, store.AcquireLocksOptions{Partial: effectivePartial})
		if err != nil {
			return CheckoutResult{}, err
		}
		conflicts = conflictRows
		for _, lock := range acquired {
			acquiredPaths = append(acquiredPaths, lock.Path)
		}
		if len(acquired) > 0 && acquired[0].ExpiresAt != nil {
			groupLockExpiresAt = cloneStringPtr(acquired[0].ExpiresAt)
		}
		if len(acquired) == 0 {
			lockGroupID = ""
		}
	} else {
		lockGroupID = ""
	}
	if input.CreateBranch && len(lockPaths) > 0 && len(acquiredPaths) == 0 {
		conflictPaths := make([]string, 0, len(conflicts))
		for _, conflict := range conflicts {
			conflictPaths = append(conflictPaths, conflict.Path)
		}
		return CheckoutResult{}, model.NewErrorWithDetails("lock_conflict",
			"no requested paths could be locked for branch creation",
			map[string]any{"branch": branch, "paths": conflictPaths, "conflicts": conflicts})
	}
	if input.CreateBranch {
		if err := s.callCheckoutBranchHook("after_locks_acquired"); err != nil {
			return rollback(err)
		}
		if err := gitstore.UpdateRefCAS(ctx, repoDir, branch, baseCommitSHA, ""); err != nil {
			if conflicting, conflictErr := s.branchNameConflict(ctx, repoDir, branch); conflictErr == nil && conflicting != "" {
				return rollback(branchConflictError(branch, conflicting))
			}
			return rollback(model.NewError("storage_failed", "create branch failed"))
		}
		createdBranch = true
	}
	result, err := s.buildCheckoutResult(ctx, repo, actor, branch, baseCommitSHA, scope, lockGroupID, treeFiles, now, effectivePartial, conflicts, excludedPaths)
	if err != nil {
		if input.CreateBranch {
			return rollback(err)
		}
		return CheckoutResult{}, err
	}
	if input.CreateBranch {
		if err := s.store.RecordAuditEvent(ctx, audit.Event{
			Action:    "repo.branch_created",
			ActorID:   audit.Ptr(actor.ID),
			ScopeType: audit.ScopeRepo,
			ScopeID:   audit.Ptr(repo.ID),
			Origin:    normalizeMetaOrigin(meta),
			IPAddress: meta.IPAddress,
			Metadata: map[string]any{
				"branch":         branch,
				"startBranch":    startPoint,
				"startCommitSha": baseCommitSHA,
				"defaultBranch":  repo.DefaultBranch,
			},
			CreatedAt: now,
		}); err != nil {
			return rollback(model.NewError("storage_failed", "record branch audit failed"))
		}
	}
	if lockGroupID != "" && len(acquiredPaths) > 0 {
		sort.Strings(acquiredPaths)
		s.enqueueNotificationBestEffort(ctx, NotificationEvent{
			ProjectID: repo.ProjectID, RepoID: repo.ID, ActorID: actor.ID,
			EventType: "repo.lock_acquired", TargetType: "lock_group", TargetID: lockGroupID,
			Summary: fmt.Sprintf("locked %d file(s) on %s", len(acquiredPaths), branch),
			Diff: map[string]any{
				"lock_group_id": lockGroupID, "branch": branch, "scope": scope, "paths": acquiredPaths,
			},
		}, now)
	}
	result.LockExpiresAt = cloneStringPtr(groupLockExpiresAt)
	return result, nil
}

// Checkin validates the request, serializes commits per (repo, branch),
// executes Prepare -> Git commit -> Finalize, and returns the deterministic
// commit identity. Reusing an idempotency key with the same request returns the
// committed result.
func (s *Service) Checkin(
	ctx context.Context,
	actor model.User,
	repoID int64,
	input CheckinInput,
	meta RequestMeta,
) (CheckinResult, error) {
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return CheckinResult{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, repo, PermissionRepoCheckin); err != nil {
		return CheckinResult{}, err
	}
	branch, headSHA, headExists, err := s.resolveBranchSelection(ctx, repo, input.Branch)
	if err != nil {
		return CheckinResult{}, err
	}
	if repo.IsConfigRepo && branch == repo.DefaultBranch {
		if _, policyErr := s.store.GetCompiledPolicy(ctx, repo.ProjectID); policyErr == nil {
			return CheckinResult{}, model.NewErrorWithDetails("config_repo_pr_required", "config repository default branch changes require a pull request", map[string]any{
				"repoId": repo.ID, "branch": branch,
			})
		} else if model.Code(policyErr) != "not_found" {
			return CheckinResult{}, model.NewError("storage_failed", "load compiled policy failed")
		}
	}
	changes, err := validateCheckinChanges(input.Changes)
	if err != nil {
		return CheckinResult{}, err
	}
	if err := validateIdempotencyKey(input.IdempotencyKey); err != nil {
		return CheckinResult{}, err
	}
	if err := validateBaseCommit(input.BaseCommitSHA); err != nil {
		return CheckinResult{}, err
	}
	commitMessage, err := normalizeCheckinMessage(input.Message)
	if err != nil {
		return CheckinResult{}, err
	}
	requestHash := requestHashFor(repo.ID, branch, input.BaseCommitSHA, changes, commitMessage)
	if input.RequestHash != "" && input.RequestHash != requestHash {
		return CheckinResult{}, model.NewError("request_hash_mismatch", "request_hash does not match the check-in request")
	}

	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	unlock := s.locks.lock(fmt.Sprintf("%d/%s", repo.ID, branch))
	defer unlock()

	pendingMerge, err := s.store.HasPendingMergeIntentForBranch(ctx, repo.ID, branch)
	if err != nil {
		return CheckinResult{}, model.NewError("storage_failed", "check pending merge intent failed")
	}
	if pendingMerge {
		return CheckinResult{}, model.ErrMergeInProgress
	}
	now := time.Now().UTC()
	if existing, err := s.store.GetCheckinIntent(ctx, input.IdempotencyKey); err == nil {
		if existing.RepoID != repo.ID || existing.RequestHash != requestHash {
			return CheckinResult{}, model.NewError("request_hash_mismatch", "idempotency key was already used with a different request")
		}
		switch existing.Status {
		case "committed":
			return checkinResultFromIntent(repo, existing), nil
		case "prepared":
			commit, findErr := gitstore.FindCommitByIntent(ctx, repoDir, branch, input.IdempotencyKey)
			if findErr != nil {
				return CheckinResult{}, model.NewError("storage_failed", "resolve prepared check-in intent failed")
			}
			if commit == "" {
				return CheckinResult{}, model.NewError("intent_prepared", "check-in intent is prepared but not finalized")
			}
			var existingChanges []model.CheckinChange
			if err := json.Unmarshal([]byte(existing.ChangesJSON), &existingChanges); err != nil {
				return CheckinResult{}, model.NewError("storage_failed", "decode prepared check-in changes failed")
			}
			actorID := actor.ID
			if existing.ActorID != nil && *existing.ActorID > 0 {
				actorID = *existing.ActorID
			}
			origin := meta.Origin
			if existing.Origin != "" {
				origin = audit.Origin(existing.Origin)
			}
			ipAddress := meta.IPAddress
			if existing.IPAddress != "" {
				ipAddress = existing.IPAddress
			}
			if err := s.finalizeFromCommit(ctx, repo, existing, commit, existingChanges, actorID, origin, ipAddress, now); err != nil {
				return CheckinResult{}, err
			}
			existing.Status = "committed"
			existing.CommitSHA = commit
			return checkinResultFromIntent(repo, existing), nil
		default:
			return CheckinResult{}, model.NewError("idempotency_conflict", "check-in intent previously failed; use a new idempotency key")
		}
	} else if model.Code(err) != "not_found" {
		return CheckinResult{}, err
	}

	headSHA, headExists, err = gitstore.Head(ctx, repoDir, branch)
	if err != nil {
		return CheckinResult{}, model.NewError("storage_failed", "read repository head failed")
	}
	if !headExists && branch != repo.DefaultBranch {
		return CheckinResult{}, model.ErrBranchNotFound
	}
	firstCheckin := !headExists && branch == repo.DefaultBranch
	if !repo.IsConfigRepo && branch == repo.DefaultBranch && !firstCheckin {
		effective, err := s.effectiveApprovalPolicyForProject(ctx, repo.ProjectID)
		if err != nil {
			return CheckinResult{}, err
		}
		if effective.Needed >= 1 {
			details := map[string]any{
				"repoId": repo.ID, "branch": branch, "defaultBranch": repo.DefaultBranch,
				"needed": effective.Needed, "defaulted": effective.Defaulted,
			}
			if effective.Reason != "" {
				details["reason"] = effective.Reason
			}
			return CheckinResult{}, model.NewErrorWithDetails(
				"default_branch_checkin_blocked",
				"direct check-in to the default branch requires a pull request when approvals are required",
				details,
			)
		}
	}
	parent := ""
	if headExists {
		switch {
		case input.BaseCommitSHA == headSHA:
			parent = headSHA
		case input.BaseCommitSHA == "":
			return CheckinResult{}, staleBaseError(headSHA, nil)
		default:
			exists, _ := gitstore.CommitExists(ctx, repoDir, input.BaseCommitSHA)
			if !exists {
				return CheckinResult{}, staleBaseError(headSHA, nil)
			}
			ancestor, err := gitstore.IsAncestor(ctx, repoDir, input.BaseCommitSHA, headSHA)
			if err != nil {
				return CheckinResult{}, model.NewError("storage_failed", "compare repository history failed")
			}
			if !ancestor {
				return CheckinResult{}, staleBaseError(headSHA, nil)
			}
			changedBetween, err := gitstore.ChangedPaths(ctx, repoDir, input.BaseCommitSHA, headSHA)
			if err != nil {
				return CheckinResult{}, model.NewError("storage_failed", "compare repository paths failed")
			}
			overlap := overlappingPaths(changes, changedBetween)
			if len(overlap) > 0 {
				return CheckinResult{}, staleBaseError(headSHA, overlap)
			}
			parent = headSHA
		}
	} else {
		if input.BaseCommitSHA != "" {
			return CheckinResult{}, staleBaseError("", nil)
		}
		parent = ""
	}

	treePaths, err := gitstore.ListTreePaths(ctx, repoDir, parent)
	if err != nil {
		return CheckinResult{}, model.NewError("storage_failed", "read repository tree paths failed")
	}
	treePathSet := make(map[string]struct{}, len(treePaths))
	for _, path := range treePaths {
		treePathSet[path] = struct{}{}
	}
	for _, change := range changes {
		_, exists := treePathSet[change.Path]
		switch model.ChangeAction(change.Action) {
		case model.ActionAdd:
			if exists {
				return CheckinResult{}, model.NewErrorWithDetails("path_exists", "path already exists in repository", map[string]any{"path": change.Path})
			}
		case model.ActionModify, model.ActionDelete:
			if !exists {
				return CheckinResult{}, model.NewErrorWithDetails("path_not_found", "path does not exist in repository", map[string]any{"path": change.Path})
			}
		}
	}

	objects := make([]store.CheckinObject, 0)
	objectSizes := make(map[string]int64)
	for _, change := range changes {
		if change.Action == string(model.ActionDelete) {
			continue
		}
		info, err := s.objects.Stat(ctx, change.SHA256)
		if err != nil {
			if errors.Is(err, objstore.ErrObjectNotFound) {
				return CheckinResult{}, model.NewErrorWithDetails("missing_object", "referenced object is not in object storage", map[string]any{
					"path":   change.Path,
					"sha256": change.SHA256,
				})
			}
			return CheckinResult{}, model.NewError("storage_failed", "object storage stat failed")
		}
		if _, seen := objectSizes[change.SHA256]; !seen {
			objectSizes[change.SHA256] = info.SizeBytes
			objects = append(objects, store.CheckinObject{SHA256: change.SHA256, SizeBytes: info.SizeBytes})
		}
		if err := enforceRepositoryFileLimit(repo, change.Path, info.SizeBytes); err != nil {
			return CheckinResult{}, err
		}
	}

	changesJSON, err := canonicalChangesJSON(changes)
	if err != nil {
		return CheckinResult{}, model.NewError("storage_failed", "encode check-in changes failed")
	}
	quotaOwnerKey := "checkin:" + input.IdempotencyKey
	quotaObjects := make([]store.QuotaObject, 0, len(objects))
	for _, object := range objects {
		quotaObjects = append(quotaObjects, store.QuotaObject{SHA256: object.SHA256, SizeBytes: object.SizeBytes})
	}
	if err := s.store.ReserveProjectQuota(ctx, store.ReserveProjectQuotaParams{
		ProjectID: repo.ProjectID, RepoID: repo.ID, Objects: quotaObjects,
		OwnerKind: "checkin", OwnerKey: quotaOwnerKey,
		ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress,
		Operation: "checkin", Now: now,
	}); err != nil {
		return CheckinResult{}, wrapQuotaStorageError(err)
	}
	releaseQuota := func() {
		_ = s.store.ReleaseProjectQuotaReservations(ctx, repo.ProjectID, quotaOwnerKey)
	}
	if err := s.store.CreateCheckinIntent(ctx, store.CreateCheckinIntentParams{
		IdempotencyKey: input.IdempotencyKey,
		RepoID:         repo.ID,
		Branch:         branch,
		RequestHash:    requestHash,
		BaseCommitSHA:  input.BaseCommitSHA,
		ChangesJSON:    changesJSON,
		Changes:        changes,
		ActorID:        actor.ID,
		Origin:         meta.Origin,
		IPAddress:      meta.IPAddress,
		Now:            now,
	}); err != nil {
		releaseQuota()
		return CheckinResult{}, err
	}

	commitChanges := make([]gitstore.CommitChange, 0, len(changes))
	for _, change := range changes {
		commitChange := gitstore.CommitChange{
			Path:   change.Path,
			Action: change.Action,
			SHA256: change.SHA256,
		}
		if change.Action != string(model.ActionDelete) {
			info, classifyErr := s.classifyObject(ctx, change.SHA256)
			if classifyErr != nil || info.SHA256 != change.SHA256 {
				_ = s.store.FailCheckinIntent(ctx, input.IdempotencyKey, now)
				releaseQuota()
				if classifyErr != nil && errors.Is(classifyErr, objstore.ErrObjectNotFound) {
					return CheckinResult{}, model.NewErrorWithDetails("missing_object", "referenced object is not in object storage", map[string]any{
						"path":   change.Path,
						"sha256": change.SHA256,
					})
				}
				return CheckinResult{}, model.NewError("storage_failed", "read object content failed")
			}
			if info.Binary {
				commitChange.Content = gitstore.StoredBlobPointer(change.SHA256, info.SizeBytes)
			} else {
				digest := change.SHA256
				commitChange.Open = func(ctx context.Context) (io.ReadCloser, error) {
					return s.objects.Open(ctx, digest)
				}
			}
		}
		commitChanges = append(commitChanges, commitChange)
	}

	commitSHA, _, err := gitstore.BuildCommit(ctx, gitstore.BuildCommitParams{
		RepoDir:        repoDir,
		Parent:         parent,
		IdempotencyKey: input.IdempotencyKey,
		Message:        commitMessage,
		AuthorDate:     now,
		Changes:        commitChanges,
	})
	if err != nil {
		_ = s.store.FailCheckinIntent(ctx, input.IdempotencyKey, now)
		releaseQuota()
		if errors.Is(err, objstore.ErrObjectNotFound) || errors.Is(err, gitstore.ErrContentDigestMismatch) {
			return CheckinResult{}, model.NewError("storage_failed", "read object content failed")
		}
		return CheckinResult{}, model.NewError("storage_failed", "construct git commit failed")
	}
	if err := gitstore.UpdateRefCAS(ctx, repoDir, branch, commitSHA, parent); err != nil {
		_ = s.store.FailCheckinIntent(ctx, input.IdempotencyKey, now)
		releaseQuota()
		return CheckinResult{}, staleBaseError(headSHA, nil)
	}
	gitSize, err := gitstore.ReachableObjectSize(ctx, repoDir)
	if err != nil {
		releaseQuota()
		return CheckinResult{}, model.NewError("storage_failed", "measure repository size failed")
	}
	if err := s.store.FinalizeCheckin(ctx, store.FinalizeCheckinParams{
		IdempotencyKey: input.IdempotencyKey,
		RepoID:         repo.ID,
		CommitSHA:      commitSHA,
		Branch:         branch,
		Changes:        changes,
		Objects:        objects,
		GitSizeBytes:   gitSize,
		ActorID:        actor.ID,
		Origin:         meta.Origin,
		IPAddress:      meta.IPAddress,
		Now:            now,
	}); err != nil {
		releaseQuota()
		if model.Code(err) == "quota_exceeded" {
			return CheckinResult{}, err
		}
		return CheckinResult{}, model.NewError("storage_failed", "finalize check-in failed")
	}
	if repo.IsConfigRepo && branch == repo.DefaultBranch {
		if _, err := s.compileConfigRepoCommit(ctx, repo.ProjectID, repo.ID, commitSHA, actor.ID, meta); err != nil {
			return CheckinResult{}, err
		}
	}
	if err := s.extendLocksAfterCheckin(ctx, actor.ID, repo, now, meta); err != nil {
		return CheckinResult{}, err
	}
	if firstCheckin && !repo.IsConfigRepo {
		if err := s.processFirstCheckinWorkflow(ctx, repo, actor, meta, now); err != nil {
			return CheckinResult{}, err
		}
	}
	changedPaths := make([]string, 0, len(changes))
	for _, change := range changes {
		changedPaths = append(changedPaths, change.Path)
	}
	sort.Strings(changedPaths)
	s.enqueueNotificationBestEffort(ctx, NotificationEvent{
		ProjectID: repo.ProjectID, RepoID: repo.ID, ActorID: actor.ID,
		EventType: "repo.checkin", TargetType: "repository", TargetID: strconv.FormatInt(repo.ID, 10),
		Summary: fmt.Sprintf("%d file(s) checked in on %s", len(changedPaths), branch),
		Diff: map[string]any{
			"branch": branch, "commit_sha": commitSHA, "paths": changedPaths, "change_count": len(changedPaths),
		},
	}, now)

	return checkinResult(repo, branch, input.BaseCommitSHA, commitSHA, requestHash, input.IdempotencyKey, changes), nil
}

// ReleaseLockGroup releases all locks acquired in one checkout lock group.
// Owners release their own group; actors with the compiled force_unlock
// permission may force-unlock any group with audit evidence.
func (s *Service) ReleaseLockGroup(
	ctx context.Context,
	actor model.User,
	repoID int64,
	lockGroupID string,
	meta RequestMeta,
) (LockReleaseResult, error) {
	if strings.TrimSpace(lockGroupID) == "" {
		return LockReleaseResult{}, model.NewError("invalid_request", "lock group id is required")
	}
	repo, err := s.store.GetRepositoryByID(ctx, repoID)
	if err != nil {
		return LockReleaseResult{}, err
	}
	decision, err := s.repoAccessDecisionForRepo(ctx, actor, repo)
	if err != nil {
		return LockReleaseResult{}, err
	}
	policy, err := s.lockPolicyForProject(ctx, repo.ProjectID)
	if err != nil {
		return LockReleaseResult{}, err
	}
	if repo.IsConfigRepo && !decision.allows(PermissionPolicyAdmin) {
		return LockReleaseResult{}, model.ErrForbidden
	}
	canOwn := decision.allowsIgnoringReadOnly(PermissionRepoCheckout) || decision.allowsIgnoringReadOnly(PermissionRepoWrite)
	canForce := decision.allows(policy.ForceUnlock.Permission)
	if !canOwn && !canForce {
		return LockReleaseResult{}, model.ErrForbidden
	}
	locks, err := s.store.GetLockGroup(ctx, repo.ID, lockGroupID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return LockReleaseResult{}, model.ErrNotFound
		}
		return LockReleaseResult{}, model.NewError("storage_failed", "load lock group failed")
	}
	ownsAll := len(locks) > 0
	for _, lock := range locks {
		if lock.OwnerID != actor.ID {
			ownsAll = false
			break
		}
	}
	now := time.Now().UTC()
	forcedRelease := false
	if ownsAll && canOwn {
		released, err := s.store.ReleaseLockGroup(ctx, store.ReleaseLockGroupParams{
			RepoID: repo.ID, OwnerID: actor.ID, LockGroupID: lockGroupID,
			Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
		})
		if err != nil {
			return LockReleaseResult{}, err
		}
		locks = released
	} else {
		if !canForce {
			return LockReleaseResult{}, model.ErrForbidden
		}
		forcedRelease = true
		forced, err := s.store.ForceReleaseLockGroup(ctx, store.ForceReleaseLockGroupParams{
			RepoID: repo.ID, LockGroupID: lockGroupID, ActorID: actor.ID,
			Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
		})
		if err != nil {
			if model.Code(err) == "not_found" {
				return LockReleaseResult{}, model.ErrNotFound
			}
			return LockReleaseResult{}, model.NewError("storage_failed", "force unlock failed")
		}
		locks = forced
	}
	paths := make([]string, 0, len(locks))
	for _, lock := range locks {
		paths = append(paths, lock.Path)
	}
	sort.Strings(paths)
	if forcedRelease {
		s.enqueueNotificationBestEffort(ctx, NotificationEvent{
			ProjectID: repo.ProjectID, RepoID: repo.ID, ActorID: actor.ID,
			EventType: "repo.lock_force_unlocked", TargetType: "lock_group", TargetID: lockGroupID,
			Summary: fmt.Sprintf("force-unlocked %d file(s)", len(paths)),
			Diff: map[string]any{
				"lock_group_id": lockGroupID, "paths": paths, "released_count": len(paths),
			},
		}, now)
	}
	return LockReleaseResult{
		RepoID:        repo.ID,
		LockGroupID:   lockGroupID,
		ReleasedPaths: paths,
	}, nil
}

func validateCheckinChanges(changes []model.CheckinChange) ([]model.CheckinChange, error) {
	if len(changes) == 0 {
		return nil, model.NewError("invalid_change", "at least one change is required")
	}
	normalized := make([]model.CheckinChange, 0, len(changes))
	seen := make(map[string]struct{}, len(changes))
	for _, change := range changes {
		if err := model.ValidateRepoPath(change.Path); err != nil {
			return nil, err
		}
		if _, ok := seen[change.Path]; ok {
			return nil, model.NewError("invalid_change", "duplicate change path")
		}
		seen[change.Path] = struct{}{}
		action := model.ChangeAction(change.Action)
		if err := model.ValidateChangeAction(action); err != nil {
			return nil, err
		}
		switch action {
		case model.ActionAdd, model.ActionModify:
			if err := model.ValidateSHA256(change.SHA256); err != nil {
				return nil, err
			}
		case model.ActionDelete:
			if change.SHA256 != "" {
				return nil, model.NewError("invalid_change", "delete change must not carry sha256")
			}
		}
		normalized = append(normalized, model.CheckinChange{
			Path:   change.Path,
			Action: change.Action,
			SHA256: change.SHA256,
		})
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].Path < normalized[j].Path })
	return normalized, nil
}

func validateIdempotencyKey(key string) error {
	if !idempotencyKeyPattern.MatchString(key) {
		return model.NewError("invalid_idempotency_key", "idempotency_key must match ^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$")
	}
	return nil
}

const maxCheckinMessageLength = 4096

func normalizeCheckinMessage(raw string) (string, error) {
	normalized := strings.ReplaceAll(raw, "\r\n", "\n")
	if strings.TrimSpace(normalized) == "" {
		return "", nil
	}
	if !utf8.ValidString(normalized) {
		return "", model.NewErrorWithDetails("invalid_message", "check-in message must be valid UTF-8", map[string]any{
			"reason": "invalid_utf8",
		})
	}
	if utf8.RuneCountInString(normalized) > maxCheckinMessageLength {
		return "", model.NewErrorWithDetails("invalid_message", "check-in message exceeds the maximum length", map[string]any{
			"reason": "too_long", "maxLength": maxCheckinMessageLength,
		})
	}
	for _, r := range normalized {
		if r == '\n' {
			continue
		}
		if unicode.IsControl(r) {
			return "", model.NewErrorWithDetails("invalid_message", "check-in message contains control characters", map[string]any{
				"reason": "invalid_control_character",
			})
		}
	}
	for _, line := range strings.Split(normalized, "\n") {
		trimmed := strings.TrimLeftFunc(line, unicode.IsSpace)
		if strings.HasPrefix(strings.ToLower(trimmed), "parametron-intent:") {
			return "", model.NewErrorWithDetails("invalid_message", "check-in message must not contain a reserved Parametron-Intent trailer line", map[string]any{
				"reason": "reserved_trailer",
			})
		}
	}
	return normalized, nil
}

func validateBaseCommit(base string) error {
	if base == "" || baseCommitPattern.MatchString(base) {
		return nil
	}
	return model.NewError("invalid_base_commit", "base_commit_sha must be empty or a full commit object id")
}

func canonicalChangesJSON(changes []model.CheckinChange) (string, error) {
	encoded, err := json.Marshal(changes)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func requestHashFor(repoID int64, branch, baseCommitSHA string, changes []model.CheckinChange, message string) string {
	payload := struct {
		RepoID        int64                 `json:"repo_id"`
		Branch        string                `json:"branch"`
		BaseCommitSHA string                `json:"base_commit_sha"`
		Changes       []model.CheckinChange `json:"changes"`
		Message       string                `json:"message,omitempty"`
	}{
		RepoID:        repoID,
		Branch:        branch,
		BaseCommitSHA: baseCommitSHA,
		Changes:       changes,
		Message:       message,
	}
	encoded, _ := json.Marshal(payload)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func overlappingPaths(changes []model.CheckinChange, changedBetween []string) []string {
	changedSet := make(map[string]struct{}, len(changedBetween))
	for _, path := range changedBetween {
		changedSet[path] = struct{}{}
	}
	overlap := make([]string, 0)
	for _, change := range changes {
		if _, ok := changedSet[change.Path]; ok {
			overlap = append(overlap, change.Path)
		}
	}
	sort.Strings(overlap)
	return overlap
}

func staleBaseError(currentHead string, conflictingPaths []string) error {
	details := map[string]any{"current_head": currentHead}
	if len(conflictingPaths) > 0 {
		details["conflicting_paths"] = conflictingPaths
	}
	return model.NewErrorWithDetails("stale_base", "working copy base is stale; fetch latest state before check-in", details)
}

func checkinResult(repo model.Repository, branch, baseCommitSHA, commitSHA, requestHash, idempotencyKey string, changes []model.CheckinChange) CheckinResult {
	paths := make([]string, 0, len(changes))
	for _, change := range changes {
		paths = append(paths, change.Path)
	}
	sort.Strings(paths)
	return CheckinResult{
		RepoID:         repo.ID,
		Branch:         branch,
		BaseCommitSHA:  baseCommitSHA,
		CommitSHA:      commitSHA,
		RequestHash:    requestHash,
		IdempotencyKey: idempotencyKey,
		ChangedPaths:   paths,
	}
}

func checkinResultFromIntent(repo model.Repository, intent model.CheckinIntent) CheckinResult {
	var changes []model.CheckinChange
	_ = json.Unmarshal([]byte(intent.ChangesJSON), &changes)
	paths := make([]string, 0, len(changes))
	for _, change := range changes {
		paths = append(paths, change.Path)
	}
	sort.Strings(paths)
	branch := intent.Branch
	if strings.TrimSpace(branch) == "" {
		branch = repo.DefaultBranch
	}
	return CheckinResult{
		RepoID:         repo.ID,
		Branch:         branch,
		BaseCommitSHA:  intent.BaseCommitSHA,
		CommitSHA:      intent.CommitSHA,
		RequestHash:    intent.RequestHash,
		IdempotencyKey: intent.IdempotencyKey,
		ChangedPaths:   paths,
	}
}

func (s *Service) finalizeFromCommit(
	ctx context.Context,
	repo model.Repository,
	intent model.CheckinIntent,
	commitSHA string,
	changes []model.CheckinChange,
	actorID int64,
	origin audit.Origin,
	ipAddress string,
	now time.Time,
) error {
	repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
	entries, err := gitstore.ListTreeFiles(ctx, repoDir, commitSHA)
	if err != nil {
		return model.NewError("storage_failed", "read commit tree failed")
	}
	byPath := make(map[string]gitstore.TreeFile, len(entries))
	for _, entry := range entries {
		byPath[entry.Path] = entry
	}
	objects := make([]store.CheckinObject, 0)
	seen := make(map[string]struct{})
	for _, change := range changes {
		if change.Action == string(model.ActionDelete) {
			continue
		}
		entry, ok := byPath[change.Path]
		if !ok || entry.SHA256 != change.SHA256 {
			return model.NewError("storage_failed", "commit tree does not match check-in intent")
		}
		if _, ok := seen[change.SHA256]; ok {
			continue
		}
		seen[change.SHA256] = struct{}{}
		objects = append(objects, store.CheckinObject{SHA256: change.SHA256, SizeBytes: entry.SizeBytes})
	}
	if origin == "" {
		origin = audit.OriginAPI
	}
	branch := strings.TrimSpace(intent.Branch)
	if branch == "" {
		branch = repo.DefaultBranch
	}
	gitSize, err := gitstore.ReachableObjectSize(ctx, repoDir)
	if err != nil {
		return model.NewError("storage_failed", "measure repository size failed")
	}
	if err := s.store.FinalizeCheckin(ctx, store.FinalizeCheckinParams{
		IdempotencyKey: intent.IdempotencyKey,
		RepoID:         repo.ID,
		CommitSHA:      commitSHA,
		Branch:         branch,
		Changes:        changes,
		Objects:        objects,
		GitSizeBytes:   gitSize,
		ActorID:        actorID,
		Origin:         origin,
		IPAddress:      ipAddress,
		Now:            now,
	}); err != nil {
		_ = s.store.ReleaseProjectQuotaReservations(ctx, repo.ProjectID, "checkin:"+intent.IdempotencyKey)
		return err
	}
	if repo.IsConfigRepo && branch == repo.DefaultBranch {
		if _, err := s.compileConfigRepoCommit(ctx, repo.ProjectID, repo.ID, commitSHA, actorID, RequestMeta{
			Origin: origin, IPAddress: ipAddress,
		}); err != nil {
			return err
		}
	}
	if actorID > 0 {
		if err := s.extendLocksAfterCheckin(ctx, actorID, repo, now, RequestMeta{Origin: origin, IPAddress: ipAddress}); err != nil {
			return err
		}
	}
	return nil
}
