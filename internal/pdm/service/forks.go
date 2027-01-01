package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

// ForkRepositoryInput is the API input for creating an independent hard fork.
type ForkRepositoryInput struct {
	Project    string `json:"project,omitempty"`
	Slug       string `json:"slug"`
	Visibility string `json:"visibility,omitempty"`
	Label      string `json:"label,omitempty"`
}

// SyncPreviewInput is the stage-1 sync preview input.
type SyncPreviewInput struct {
	SourceBranch string `json:"source_branch,omitempty"`
	TargetBranch string `json:"target_branch,omitempty"`
}

// SyncApplyInput is the stage-2 explicit confirmation input.
type SyncApplyInput struct {
	PlanID     int64  `json:"plan_id"`
	Confirm    bool   `json:"confirm"`
	Resolution string `json:"resolution,omitempty"`
}

// SyncApplyResult is the stage-2 apply response.
type SyncApplyResult struct {
	Plan        model.RepoSyncPlan `json:"plan"`
	PullRequest model.WorkItem     `json:"pull_request"`
}

func forkProvenanceTagName(sourceProjectSlug, sourceRepoSlug string) string {
	return "forked-from/" + sourceProjectSlug + "/" + sourceRepoSlug
}

func syncSnapshotTagName(planHash string) string {
	short := planHash
	if len(short) > 12 {
		short = short[:12]
	}
	return "sync-snapshot-" + short
}

// ForkRepository creates an independent hard fork with provenance and copies
// source Git refs/objects plus durable lfs/artifact/record-package state.
func (s *Service) ForkRepository(ctx context.Context, actor model.User, sourceRepoID int64, input ForkRepositoryInput, meta RequestMeta) (model.Repository, error) {
	sourceRepo, err := s.store.GetRepositoryByID(ctx, sourceRepoID)
	if err != nil {
		return model.Repository{}, err
	}
	if sourceRepo.IsConfigRepo {
		return model.Repository{}, model.ErrConfigRepoForkProhibited
	}
	sourceProject, err := s.store.GetProjectByID(ctx, sourceRepo.ProjectID)
	if err != nil {
		return model.Repository{}, model.NewError("storage_failed", "load source project failed")
	}
	sourceDecision, err := s.evaluateRepoAccess(ctx, actor, sourceRepo, sourceProject)
	if err != nil {
		return model.Repository{}, err
	}
	if !sourceDecision.Visible || !sourceDecision.ReadAllowed {
		return model.Repository{}, model.ErrForbidden
	}
	targetProjectSlug := strings.TrimSpace(input.Project)
	if targetProjectSlug == "" {
		targetProjectSlug = sourceProject.Slug
	}
	targetProject, targetAccess, err := s.getProjectForActor(ctx, actor, targetProjectSlug)
	if err != nil {
		return model.Repository{}, err
	}
	if targetAccess.Archived {
		return model.Repository{}, model.ErrProjectArchived
	}
	if !targetAccess.Visible || !targetAccess.allows(PermissionRepoAdmin) {
		return model.Repository{}, model.ErrForbidden
	}
	targetVisibility := sourceRepo.Visibility
	if strings.TrimSpace(input.Visibility) != "" {
		targetVisibility, err = model.ParseVisibility(strings.TrimSpace(input.Visibility))
		if err != nil {
			return model.Repository{}, err
		}
	}
	if sourceRepo.Visibility == model.VisibilityPrivate && targetVisibility != model.VisibilityPrivate {
		return model.Repository{}, model.ErrForkVisibilityExceedsSource
	}
	if err := model.ValidateVisibilityCeiling(targetProject.Visibility, targetVisibility); err != nil {
		return model.Repository{}, err
	}
	label := strings.TrimSpace(input.Label)
	if label == "" {
		label = sourceProject.Slug + "/" + sourceRepo.Slug
	}
	if len(label) > 256 {
		return model.Repository{}, model.NewError("invalid_request", "label must be at most 256 characters")
	}
	sourceDir := gitstore.BarePath(s.gitRoot, sourceRepo.ID)
	sourceHead, exists, err := gitstore.Head(ctx, sourceDir, sourceRepo.DefaultBranch)
	if err != nil {
		return model.Repository{}, model.NewError("storage_failed", "read source default branch failed")
	}
	if !exists || sourceHead == "" {
		return model.Repository{}, model.NewError("invalid_request", "source repository has no commits on its default branch")
	}
	provenanceTag := forkProvenanceTagName(sourceProject.Slug, sourceRepo.Slug)
	now := time.Now().UTC()
	repository, err := s.store.CreateForkRepository(ctx, store.CreateForkRepositoryParams{
		ProjectSlug: targetProject.Slug, Slug: strings.TrimSpace(input.Slug),
		DefaultBranch: sourceRepo.DefaultBranch, Visibility: targetVisibility,
		VisibilityFollowsProject: false,
		MaxFileBytes:             s.defaultMaxFileBytes(),
		DeleteMergedBranch:       s.defaultDeleteMergedBranch(),
		SourceRepoID:             sourceRepo.ID, SourceLabel: label, SourceSHA: sourceHead,
		ProvenanceTag: provenanceTag, ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	}, func(targetRepoID int64) error {
		targetDir, cloneErr := gitstore.CloneBare(ctx, s.gitRoot, targetRepoID, sourceDir)
		if cloneErr != nil {
			return model.NewError("storage_failed", "clone source repository failed")
		}
		if tagErr := gitstore.CreateTag(ctx, targetDir, provenanceTag, sourceHead, ""); tagErr != nil {
			_ = os.RemoveAll(targetDir)
			return model.NewError("storage_failed", "create fork provenance tag failed")
		}
		return nil
	})
	if err != nil {
		return model.Repository{}, wrapQuotaStorageError(err)
	}
	gitSize, err := s.repositoryGitSize(ctx, repository.ID)
	if err != nil {
		return model.Repository{}, model.NewError("storage_failed", "measure repository size failed")
	}
	if err := s.syncRepositorySize(ctx, repository.ID, gitSize, false, now); err != nil {
		return model.Repository{}, err
	}
	s.enqueueNotificationBestEffort(ctx, NotificationEvent{
		ProjectID: repository.ProjectID, RepoID: repository.ID, ActorID: actor.ID,
		EventType: "repo.created", TargetType: "repository", TargetID: fmt.Sprintf("%d", repository.ID),
		Summary: fmt.Sprintf("forked repository %s from %s/%s", repository.Slug, sourceProject.Slug, sourceRepo.Slug),
		Diff: map[string]any{
			"slug": repository.Slug, "visibility": string(repository.Visibility), "defaultBranch": repository.DefaultBranch,
			"forkedFromRepoId": sourceRepo.ID, "forkedFromLabel": label, "forkedFromSha": sourceHead,
		},
	}, now)
	return repository, nil
}

// PreviewRepoSync builds and stores a deterministic stage-1 sync plan for a
// fork repository from its source repository.
func (s *Service) PreviewRepoSync(ctx context.Context, actor model.User, forkRepoID int64, input SyncPreviewInput, meta RequestMeta) (model.RepoSyncPlan, error) {
	forkRepo, err := s.store.GetRepositoryByID(ctx, forkRepoID)
	if err != nil {
		return model.RepoSyncPlan{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, forkRepo, PermissionRepoWrite); err != nil {
		return model.RepoSyncPlan{}, err
	}
	if forkRepo.ForkedFromRepoID == nil || *forkRepo.ForkedFromRepoID <= 0 {
		return model.RepoSyncPlan{}, model.ErrNotAFork
	}
	sourceRepo, _, err := s.loadForkSourceRepo(ctx, actor, forkRepo)
	if err != nil {
		return model.RepoSyncPlan{}, err
	}
	sourceBranch := strings.TrimSpace(input.SourceBranch)
	if sourceBranch == "" {
		sourceBranch = sourceRepo.DefaultBranch
	}
	targetBranch := strings.TrimSpace(input.TargetBranch)
	if targetBranch == "" {
		targetBranch = forkRepo.DefaultBranch
	}
	if err := model.ValidateBranchName(sourceBranch); err != nil {
		return model.RepoSyncPlan{}, err
	}
	if err := model.ValidateBranchName(targetBranch); err != nil {
		return model.RepoSyncPlan{}, err
	}
	sourceDir := gitstore.BarePath(s.gitRoot, sourceRepo.ID)
	forkDir := gitstore.BarePath(s.gitRoot, forkRepo.ID)
	targetHead, targetExists, err := gitstore.Head(ctx, forkDir, targetBranch)
	if err != nil {
		return model.RepoSyncPlan{}, model.NewError("storage_failed", "read fork target branch failed")
	}
	if !targetExists || targetHead == "" {
		return model.RepoSyncPlan{}, model.NewErrorWithDetails("branch_not_found", "fork target branch does not exist or has no commits", map[string]any{"branch": targetBranch})
	}
	baseSHA, found, err := s.store.GetLatestAppliedSyncSourceSHA(ctx, forkRepo.ID, sourceBranch, targetBranch)
	if err != nil {
		return model.RepoSyncPlan{}, model.NewError("storage_failed", "load previous sync base failed")
	}
	if !found {
		baseSHA = forkRepo.ForkedFromSHA
	}
	if baseSHA == "" {
		return model.RepoSyncPlan{}, model.ErrNotAFork
	}
	sourceHeadBefore, sourceExists, err := gitstore.Head(ctx, sourceDir, sourceBranch)
	if err != nil {
		return model.RepoSyncPlan{}, model.NewError("storage_failed", "read source branch failed")
	}
	if !sourceExists || sourceHeadBefore == "" {
		return model.RepoSyncPlan{}, model.NewErrorWithDetails("branch_not_found", "source branch does not exist or has no commits", map[string]any{"branch": sourceBranch})
	}
	// Fetch source objects into the fork bare repo to compute hybrid merge preview.
	sourceSHA, err := gitstore.FetchBranch(ctx, forkDir, sourceDir, sourceBranch)
	if err != nil {
		return model.RepoSyncPlan{}, model.NewError("storage_failed", "fetch source branch failed")
	}
	if sourceSHA != sourceHeadBefore {
		// Source moved during preview; the fetched commit is this plan's deterministic snapshot.
		_ = sourceHeadBefore
	}
	baseExists, err := gitstore.CommitExists(ctx, sourceDir, baseSHA)
	if err != nil || !baseExists {
		return model.RepoSyncPlan{}, model.NewErrorWithDetails("sync_base_invalid", "sync base commit is missing from source repository", map[string]any{"baseSha": baseSHA})
	}
	ancestor, err := gitstore.IsAncestor(ctx, sourceDir, baseSHA, sourceSHA)
	if err != nil || !ancestor {
		return model.RepoSyncPlan{}, model.NewErrorWithDetails("sync_base_invalid", "sync base is not an ancestor of source branch", map[string]any{"baseSha": baseSHA, "sourceSha": sourceSHA})
	}
	// Ensure base exists in fork history as well for hybrid merge; fetch branch objects already cover ancestors.
	if exists, err := gitstore.CommitExists(ctx, forkDir, baseSHA); err != nil || !exists {
		return model.RepoSyncPlan{}, model.NewErrorWithDetails("sync_base_invalid", "sync base commit is missing from fork repository", map[string]any{"baseSha": baseSHA})
	}
	commits, err := gitstore.CommitsBetween(ctx, sourceDir, baseSHA, sourceSHA)
	if err != nil {
		return model.RepoSyncPlan{}, model.NewError("storage_failed", "list source commits failed")
	}
	changedFiles, err := s.buildSyncChangedFiles(ctx, sourceDir, baseSHA, sourceSHA)
	if err != nil {
		return model.RepoSyncPlan{}, err
	}
	conflicts := []model.MergeConflict{}
	if len(changedFiles) > 0 || len(commits) > 0 {
		_, _, conflicts, err = s.planHybridMerge(ctx, forkDir, baseSHA, targetHead, sourceSHA, "", false)
		if err != nil {
			return model.RepoSyncPlan{}, err
		}
	}
	recordPackages, err := s.collectSyncRecordPackages(ctx, sourceRepo.ID, commits)
	if err != nil {
		return model.RepoSyncPlan{}, err
	}
	planHash, err := syncPlanHash(forkRepo.ID, sourceRepo.ID, sourceBranch, targetBranch, baseSHA, sourceSHA, targetHead, commits, changedFiles, conflicts, recordPackages)
	if err != nil {
		return model.RepoSyncPlan{}, model.NewError("storage_failed", "compute sync plan hash failed")
	}
	now := time.Now().UTC()
	plan, err := s.store.CreateRepoSyncPlan(ctx, store.CreateRepoSyncPlanParams{
		RepoID: forkRepo.ID, SourceRepoID: sourceRepo.ID, SourceBranch: sourceBranch, TargetBranch: targetBranch,
		BaseSHA: baseSHA, SourceSHA: sourceSHA, TargetSHA: targetHead, PlanHash: planHash,
		Commits: commits, ChangedFiles: changedFiles, Conflicts: conflicts, RecordPackages: recordPackages,
		CreatedBy: actor.ID, Now: now,
	})
	if err != nil {
		return model.RepoSyncPlan{}, model.NewError("storage_failed", "store sync plan failed")
	}
	plan.UpToDate = sourceSHA == baseSHA || (len(commits) == 0 && len(changedFiles) == 0)
	return plan, nil
}

func (s *Service) loadForkSourceRepo(ctx context.Context, actor model.User, forkRepo model.Repository) (model.Repository, model.Project, error) {
	sourceRepo, err := s.store.GetRepositoryByID(ctx, *forkRepo.ForkedFromRepoID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return model.Repository{}, model.Project{}, model.ErrForkSourceNotFound
		}
		return model.Repository{}, model.Project{}, model.NewError("storage_failed", "load fork source repository failed")
	}
	if sourceRepo.IsConfigRepo {
		return model.Repository{}, model.Project{}, model.ErrConfigRepoForkProhibited
	}
	sourceProject, err := s.store.GetProjectByID(ctx, sourceRepo.ProjectID)
	if err != nil {
		return model.Repository{}, model.Project{}, model.NewError("storage_failed", "load fork source project failed")
	}
	decision, err := s.evaluateRepoAccess(ctx, actor, sourceRepo, sourceProject)
	if err != nil {
		return model.Repository{}, model.Project{}, err
	}
	if !decision.Visible || !decision.ReadAllowed {
		return model.Repository{}, model.Project{}, model.ErrForbidden
	}
	return sourceRepo, sourceProject, nil
}

func (s *Service) buildSyncChangedFiles(ctx context.Context, sourceDir, baseSHA, sourceSHA string) ([]model.SyncFileChange, error) {
	paths, err := gitstore.ChangedPaths(ctx, sourceDir, baseSHA, sourceSHA)
	if err != nil {
		return nil, model.NewError("storage_failed", "compute source changed paths failed")
	}
	baseFiles, err := gitstore.ListTreeFiles(ctx, sourceDir, baseSHA)
	if err != nil {
		return nil, model.NewError("storage_failed", "read sync base tree failed")
	}
	sourceFiles, err := gitstore.ListTreeFiles(ctx, sourceDir, sourceSHA)
	if err != nil {
		return nil, model.NewError("storage_failed", "read source tree failed")
	}
	baseMap := map[string]gitstore.TreeFile{}
	for _, file := range baseFiles {
		baseMap[file.Path] = file
	}
	sourceMap := map[string]gitstore.TreeFile{}
	for _, file := range sourceFiles {
		sourceMap[file.Path] = file
	}
	changes := make([]model.SyncFileChange, 0, len(paths))
	for _, path := range paths {
		baseFile, baseExists := baseMap[path]
		sourceFile, sourceExists := sourceMap[path]
		switch {
		case !baseExists && sourceExists:
			changes = append(changes, model.SyncFileChange{Path: path, Action: "add", SHA256: sourceFile.SHA256, SizeBytes: sourceFile.SizeBytes})
		case baseExists && !sourceExists:
			changes = append(changes, model.SyncFileChange{Path: path, Action: "delete"})
		case baseExists && sourceExists && (baseFile.SHA256 != sourceFile.SHA256 || baseFile.SizeBytes != sourceFile.SizeBytes):
			changes = append(changes, model.SyncFileChange{Path: path, Action: "modify", SHA256: sourceFile.SHA256, SizeBytes: sourceFile.SizeBytes})
		}
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].Path < changes[j].Path })
	return changes, nil
}

func (s *Service) collectSyncRecordPackages(ctx context.Context, sourceRepoID int64, commits []string) ([]model.SyncRecordPackageRef, error) {
	refs := make([]model.SyncRecordPackageRef, 0)
	seen := map[int64]struct{}{}
	for _, commit := range commits {
		packages, _, err := s.store.ListRecordPackages(ctx, store.RecordPackageListFilter{
			RepoIDs: []int64{sourceRepoID}, CommitSHA: commit, Limit: 200,
		})
		if err != nil {
			return nil, model.NewError("storage_failed", "load source record packages failed")
		}
		for _, pkg := range packages {
			if _, ok := seen[pkg.ID]; ok {
				continue
			}
			seen[pkg.ID] = struct{}{}
			refs = append(refs, model.SyncRecordPackageRef{
				ID: pkg.ID, CommitSHA: pkg.CommitSHA, PackageKey: pkg.PackageKey,
				RecordCount: pkg.RecordCount, RawCount: pkg.RawEvidenceCount, ArtifactFiles: pkg.ArtifactFileCount,
			})
		}
	}
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].CommitSHA != refs[j].CommitSHA {
			return refs[i].CommitSHA < refs[j].CommitSHA
		}
		return refs[i].ID < refs[j].ID
	})
	return refs, nil
}

func syncPlanHash(repoID, sourceRepoID int64, sourceBranch, targetBranch, baseSHA, sourceSHA, targetSHA string, commits []string, changes []model.SyncFileChange, conflicts []model.MergeConflict, packages []model.SyncRecordPackageRef) (string, error) {
	payload := struct {
		RepoID         int64                        `json:"repo_id"`
		SourceRepoID   int64                        `json:"source_repo_id"`
		SourceBranch   string                       `json:"source_branch"`
		TargetBranch   string                       `json:"target_branch"`
		BaseSHA        string                       `json:"base_sha"`
		SourceSHA      string                       `json:"source_sha"`
		TargetSHA      string                       `json:"target_sha"`
		Commits        []string                     `json:"commits"`
		ChangedFiles   []model.SyncFileChange       `json:"changed_files"`
		Conflicts      []model.MergeConflict        `json:"conflicts"`
		RecordPackages []model.SyncRecordPackageRef `json:"record_packages"`
	}{
		RepoID: repoID, SourceRepoID: sourceRepoID, SourceBranch: sourceBranch, TargetBranch: targetBranch,
		BaseSHA: baseSHA, SourceSHA: sourceSHA, TargetSHA: targetSHA, Commits: commits,
		ChangedFiles: changes, Conflicts: conflicts, RecordPackages: packages,
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// ApplyRepoSync explicitly confirms and applies a previewed sync plan.
func (s *Service) ApplyRepoSync(ctx context.Context, actor model.User, forkRepoID int64, input SyncApplyInput, meta RequestMeta) (SyncApplyResult, error) {
	if !input.Confirm {
		return SyncApplyResult{}, model.ErrSyncConfirmationRequired
	}
	resolution := strings.TrimSpace(input.Resolution)
	if resolution != "" && resolution != "source" && resolution != "target" {
		return SyncApplyResult{}, model.NewErrorWithDetails("invalid_resolution", "resolution must be source or target", map[string]any{"resolution": resolution})
	}
	forkRepo, err := s.store.GetRepositoryByID(ctx, forkRepoID)
	if err != nil {
		return SyncApplyResult{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, forkRepo, PermissionRepoWrite); err != nil {
		return SyncApplyResult{}, err
	}
	if forkRepo.ForkedFromRepoID == nil || *forkRepo.ForkedFromRepoID <= 0 {
		return SyncApplyResult{}, model.ErrNotAFork
	}
	if _, err := s.loadWorkItemContext(ctx, actor, forkRepo.ID, PermissionWorkItemsWrite); err != nil {
		return SyncApplyResult{}, err
	}
	if input.PlanID <= 0 {
		return SyncApplyResult{}, model.ErrSyncPlanNotFound
	}
	plan, err := s.store.GetRepoSyncPlan(ctx, forkRepo.ID, input.PlanID)
	if err != nil {
		if model.Code(err) == "sync_plan_not_found" {
			return SyncApplyResult{}, model.ErrSyncPlanNotFound
		}
		return SyncApplyResult{}, model.NewError("storage_failed", "load sync plan failed")
	}
	if plan.Status == "applied" {
		// Idempotent replay returns the persisted plan and PR.
		var pr model.WorkItem
		if plan.ResultPRNumber != nil {
			if loaded, loadErr := s.GetWorkItem(ctx, actor, forkRepo.ID, *plan.ResultPRNumber); loadErr == nil {
				pr = loaded
			}
		}
		return SyncApplyResult{Plan: plan, PullRequest: pr}, nil
	}
	if plan.Status != "previewed" {
		return SyncApplyResult{}, model.ErrSyncPlanNotPending
	}
	sourceRepo, sourceProject, err := s.loadForkSourceRepo(ctx, actor, forkRepo)
	if err != nil {
		return SyncApplyResult{}, err
	}
	if plan.UpToDate || plan.SourceSHA == plan.BaseSHA || len(plan.Commits) == 0 {
		return SyncApplyResult{}, model.ErrSyncUpToDate
	}
	forkDir := gitstore.BarePath(s.gitRoot, forkRepo.ID)
	sourceDir := gitstore.BarePath(s.gitRoot, sourceRepo.ID)
	syncBranch := fmt.Sprintf("sync/%s-%d", sourceRepo.Slug, plan.ID)
	if err := model.ValidateBranchName(syncBranch); err != nil {
		return SyncApplyResult{}, model.NewError("invalid_request", "derived sync branch name is invalid")
	}
	snapshotTag := syncSnapshotTagName(plan.PlanHash)
	now := time.Now().UTC()
	lockKeys := []string{
		fmt.Sprintf("%d/%s", forkRepo.ID, plan.TargetBranch),
		fmt.Sprintf("%d/%s", forkRepo.ID, syncBranch),
	}
	sort.Strings(lockKeys)
	unlocks := make([]func(), 0, len(lockKeys))
	for _, key := range lockKeys {
		unlocks = append(unlocks, s.locks.lock(key))
	}
	defer func() {
		for i := len(unlocks) - 1; i >= 0; i-- {
			unlocks[i]()
		}
	}()
	targetHead, targetExists, err := gitstore.Head(ctx, forkDir, plan.TargetBranch)
	if err != nil || !targetExists || targetHead != plan.TargetSHA {
		s.markSyncStale(ctx, forkRepo.ID, plan.ID, actor.ID, meta, now, map[string]any{
			"reason": "target_branch_moved", "expectedTargetSha": plan.TargetSHA,
		})
		return SyncApplyResult{}, model.ErrSyncPlanStale
	}
	sourceHead, sourceExists, err := gitstore.Head(ctx, sourceDir, plan.SourceBranch)
	if err != nil || !sourceExists || sourceHead != plan.SourceSHA {
		s.markSyncStale(ctx, forkRepo.ID, plan.ID, actor.ID, meta, now, map[string]any{
			"reason": "source_branch_moved", "expectedSourceSha": plan.SourceSHA,
		})
		return SyncApplyResult{}, model.ErrSyncPlanStale
	}
	if _, exists, err := gitstore.Head(ctx, forkDir, syncBranch); err != nil {
		return SyncApplyResult{}, model.NewError("storage_failed", "read sync branch failed")
	} else if exists {
		return SyncApplyResult{}, model.ErrBranchExists
	}
	fetchedSHA, err := gitstore.FetchBranch(ctx, forkDir, sourceDir, plan.SourceBranch)
	if err != nil {
		return SyncApplyResult{}, model.NewError("storage_failed", "fetch source branch failed")
	}
	if fetchedSHA != plan.SourceSHA {
		s.markSyncStale(ctx, forkRepo.ID, plan.ID, actor.ID, meta, now, map[string]any{
			"reason": "source_branch_moved", "expectedSourceSha": plan.SourceSHA, "actualSourceSha": fetchedSHA,
		})
		return SyncApplyResult{}, model.ErrSyncPlanStale
	}
	quotaObjects, err := s.store.ListRepoCopyQuotaObjects(ctx, sourceRepo.ID, plan.Commits, false)
	if err != nil {
		return SyncApplyResult{}, model.NewError("storage_failed", "list sync quota objects failed")
	}
	quotaOwnerKey := fmt.Sprintf("sync:%d", plan.ID)
	if err := s.store.ReserveProjectQuota(ctx, store.ReserveProjectQuotaParams{
		ProjectID: forkRepo.ProjectID, RepoID: forkRepo.ID, Objects: quotaObjects,
		OwnerKind: "fork", OwnerKey: quotaOwnerKey, ActorID: actor.ID,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Operation: "fork_sync", Now: now,
	}); err != nil {
		return SyncApplyResult{}, wrapQuotaStorageError(err)
	}
	releaseQuota := func() {
		_ = s.store.ReleaseProjectQuotaReservations(ctx, forkRepo.ProjectID, quotaOwnerKey)
	}
	if len(plan.Conflicts) > 0 && resolution == "" {
		releaseQuota()
		s.store.RecordRepoSyncRejection(ctx, "repo.sync_conflict", forkRepo.ID, plan.ID, actor.ID, meta.Origin, meta.IPAddress, map[string]any{
			"conflicts": plan.Conflicts,
		}, now)
		return SyncApplyResult{}, model.NewErrorWithDetails("sync_conflict", "sync has conflicts; provide resolution source or target", map[string]any{
			"plan_id": plan.ID, "conflicts": plan.Conflicts,
		})
	}
	changes, _, conflicts, err := s.planHybridMerge(ctx, forkDir, plan.BaseSHA, plan.TargetSHA, plan.SourceSHA, resolution, true)
	if err != nil {
		releaseQuota()
		return SyncApplyResult{}, err
	}
	if len(conflicts) > 0 {
		releaseQuota()
		s.store.RecordRepoSyncRejection(ctx, "repo.sync_conflict", forkRepo.ID, plan.ID, actor.ID, meta.Origin, meta.IPAddress, map[string]any{
			"conflicts": conflicts,
		}, now)
		return SyncApplyResult{}, model.NewErrorWithDetails("sync_conflict", "sync has conflicts; provide resolution source or target", map[string]any{
			"plan_id": plan.ID, "conflicts": conflicts,
		})
	}
	if len(changes) == 0 {
		releaseQuota()
		return SyncApplyResult{}, model.ErrSyncUpToDate
	}
	if err := gitstore.CreateTag(ctx, forkDir, snapshotTag, targetHead, ""); err != nil {
		releaseQuota()
		return SyncApplyResult{}, model.NewError("storage_failed", "create sync snapshot tag failed")
	}
	commitSHA, _, err := gitstore.BuildCommit(ctx, gitstore.BuildCommitParams{
		RepoDir: forkDir, Parents: []string{targetHead, plan.SourceSHA},
		IdempotencyKey: fmt.Sprintf("sync-%d", plan.ID),
		Message:        fmt.Sprintf("sync: source %s/%s plan #%d", sourceProject.Slug, sourceRepo.Slug, plan.ID),
		AuthorDate:     now, Changes: changes,
	})
	if err != nil {
		_ = gitstore.DeleteTagCAS(ctx, forkDir, snapshotTag, targetHead)
		releaseQuota()
		if errors.Is(err, gitstore.ErrContentDigestMismatch) {
			return SyncApplyResult{}, model.NewError("storage_failed", "read merge content failed")
		}
		return SyncApplyResult{}, model.NewError("storage_failed", "construct sync commit failed")
	}
	if err := gitstore.UpdateRefCAS(ctx, forkDir, syncBranch, commitSHA, ""); err != nil {
		_ = gitstore.DeleteTagCAS(ctx, forkDir, snapshotTag, targetHead)
		releaseQuota()
		return SyncApplyResult{}, model.NewError("storage_failed", "create sync branch failed")
	}
	pr, err := s.CreatePullRequest(ctx, actor, forkRepo.ID, CreatePullRequestInput{
		Title:        fmt.Sprintf("Sync from %s/%s", sourceProject.Slug, sourceRepo.Slug),
		Body:         fmt.Sprintf("Intentional fork sync plan #%d from %s/%s@%s.", plan.ID, sourceProject.Slug, sourceRepo.Slug, plan.SourceBranch),
		SourceBranch: syncBranch, TargetBranch: plan.TargetBranch,
	}, meta)
	if err != nil {
		_ = gitstore.DeleteRefCAS(ctx, forkDir, syncBranch, commitSHA)
		_ = gitstore.DeleteTagCAS(ctx, forkDir, snapshotTag, targetHead)
		releaseQuota()
		return SyncApplyResult{}, err
	}
	applied, err := s.store.ApplyRepoSyncPlan(ctx, store.ApplyRepoSyncPlanParams{
		PlanID: plan.ID, RepoID: forkRepo.ID, SourceRepoID: sourceRepo.ID,
		SourceBranch: plan.SourceBranch, TargetBranch: plan.TargetBranch,
		BaseSHA: plan.BaseSHA, SourceSHA: plan.SourceSHA, TargetSHA: plan.TargetSHA,
		Commits: plan.Commits, ResultBranch: syncBranch, ResultCommitSHA: commitSHA,
		SnapshotRef: snapshotTag, ResultPRNumber: pr.Number, Resolution: resolution,
		ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		releaseQuota()
		return SyncApplyResult{}, model.NewError("storage_failed", "apply sync plan failed")
	}
	releaseQuota()
	return SyncApplyResult{Plan: applied, PullRequest: pr}, nil
}

func (s *Service) markSyncStale(ctx context.Context, repoID, planID, actorID int64, meta RequestMeta, now time.Time, metadata map[string]any) {
	_ = s.store.MarkRepoSyncPlanStale(ctx, repoID, planID)
	_ = metadata
	s.store.RecordRepoSyncRejection(ctx, "repo.sync_stale", repoID, planID, actorID, meta.Origin, meta.IPAddress, metadata, now)
}

// GetRepoSyncPlan loads one plan for a fork repository.
func (s *Service) GetRepoSyncPlan(ctx context.Context, actor model.User, forkRepoID, planID int64) (model.RepoSyncPlan, error) {
	forkRepo, err := s.store.GetRepositoryByID(ctx, forkRepoID)
	if err != nil {
		return model.RepoSyncPlan{}, err
	}
	if _, err := s.requireLoadedRepoPermission(ctx, actor, forkRepo, PermissionRepoRead); err != nil {
		return model.RepoSyncPlan{}, err
	}
	plan, err := s.store.GetRepoSyncPlan(ctx, forkRepo.ID, planID)
	if err != nil {
		if model.Code(err) == "sync_plan_not_found" {
			return model.RepoSyncPlan{}, model.ErrSyncPlanNotFound
		}
		return model.RepoSyncPlan{}, model.NewError("storage_failed", "load sync plan failed")
	}
	return plan, nil
}
