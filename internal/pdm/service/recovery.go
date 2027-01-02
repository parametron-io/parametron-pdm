package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/backuppin"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/store"
)

// RecoveryOptions controls one recovery pass.
type RecoveryOptions struct {
	Now              time.Time
	IntentStaleAfter time.Duration
	OrphanGrace      time.Duration
}

func (o RecoveryOptions) normalized() RecoveryOptions {
	if o.Now.IsZero() {
		o.Now = time.Now().UTC()
	}
	if o.IntentStaleAfter < 0 {
		o.IntentStaleAfter = 0
	}
	if o.OrphanGrace < 0 {
		o.OrphanGrace = 0
	}
	return o
}

// RecoveryResult reports what one recovery pass reconciled.
type RecoveryResult struct {
	ExpiredLocks         int `json:"expired_locks"`
	IntentsCommitted     int `json:"intents_committed"`
	IntentsFailed        int `json:"intents_failed"`
	OrphanObjectsDeleted int `json:"orphan_objects_deleted"`
	RunnersMarkedStale   int `json:"runners_marked_stale"`
	RunnersMarkedOffline int `json:"runners_marked_offline"`
	JobsRequeued         int `json:"jobs_requeued"`
	JobsFailed           int `json:"jobs_failed"`
	MergesRecovered      int `json:"merges_recovered"`
	MergesCancelled      int `json:"merges_cancelled"`
	MergesFailed         int `json:"merges_failed"`
}

// RunRecovery releases expired locks, resolves stale prepared check-in intents
// against Git (idempotent Finalize when the commit exists, failed otherwise),
// and deletes unreferenced object-store content older than the grace period.
func (s *Service) RunRecovery(ctx context.Context, opts RecoveryOptions) (RecoveryResult, error) {
	opts = opts.normalized()
	result := RecoveryResult{}

	staleAfter, offlineAfter, stalePolicy := s.effectiveRunnerPolicies()
	transitions, err := s.store.ReconcileRunnerStates(ctx, store.ReconcileRunnerParams{
		Now: opts.Now, StaleAfter: staleAfter, OfflineAfter: offlineAfter,
	})
	if err != nil {
		return result, model.NewError("storage_failed", "reconcile runner states failed")
	}
	for _, transition := range transitions {
		switch transition.NewState {
		case model.RunnerStatusStale:
			result.RunnersMarkedStale++
		case model.RunnerStatusOffline:
			result.RunnersMarkedOffline++
		}
	}
	recovered, err := s.store.RecoverStaleJobs(ctx, store.RecoverStaleJobsParams{
		Now: opts.Now, LeaseDuration: s.effectiveJobLease(), Policy: stalePolicy,
	})
	if err != nil {
		return result, model.NewError("storage_failed", "recover stale runner jobs failed")
	}
	result.JobsRequeued = recovered.RequeuedJobs
	result.JobsFailed = recovered.FailedJobs
	for _, jobID := range recovered.FailedJobIDs {
		s.enqueueServerWebhookJobFailed(ctx, jobID, opts.Now)
	}

	expired, err := s.store.ReleaseExpiredLocksWithDetails(ctx, opts.Now)
	if err != nil {
		return result, err
	}
	result.ExpiredLocks = len(expired)
	s.enqueueExpiredLockNotifications(ctx, expired, opts.Now)
	if _, err := s.store.DeleteExpiredQuotaReservations(ctx, opts.Now); err != nil {
		return result, model.NewError("storage_failed", "cleanup expired quota reservations failed")
	}

	intents, err := s.store.ListPreparedIntents(ctx)
	if err != nil {
		return result, err
	}
	for _, intent := range intents {
		updatedAt, err := time.Parse(time.RFC3339Nano, intent.UpdatedAt)
		if err != nil {
			return result, fmt.Errorf("parse intent updated_at: %w", err)
		}
		if updatedAt.Add(opts.IntentStaleAfter).After(opts.Now) {
			continue
		}
		repo, err := s.store.GetRepositoryByID(ctx, intent.RepoID)
		if err != nil {
			if model.Code(err) == "not_found" {
				continue
			}
			return result, err
		}
		branch := intent.Branch
		if branch == "" {
			branch = repo.DefaultBranch
		}
		repoDir := gitstore.BarePath(s.gitRoot, repo.ID)
		commit, err := gitstore.FindCommitByIntent(ctx, repoDir, branch, intent.IdempotencyKey)
		if err != nil {
			return result, fmt.Errorf("find commit for prepared intent: %w", err)
		}
		if commit == "" {
			if err := s.store.FailCheckinIntent(ctx, intent.IdempotencyKey, opts.Now); err != nil {
				if model.Code(err) == "not_found" {
					continue
				}
				return result, err
			}
			result.IntentsFailed++
			continue
		}
		var changes []model.CheckinChange
		if err := json.Unmarshal([]byte(intent.ChangesJSON), &changes); err != nil {
			return result, fmt.Errorf("decode prepared intent changes: %w", err)
		}
		actorID := int64(0)
		if intent.ActorID != nil {
			actorID = *intent.ActorID
		}
		origin := auditOrigin(intent.Origin)
		unlock := s.locks.lock(fmt.Sprintf("%d/%s", repo.ID, branch))
		err = s.finalizeFromCommit(ctx, repo, intent, commit, changes, actorID, origin, intent.IPAddress, opts.Now)
		unlock()
		if err != nil {
			if model.Code(err) == "idempotency_conflict" {
				continue
			}
			return result, err
		}
		result.IntentsCommitted++
	}

	mergesRecovered, mergesCancelled, mergesFailed, err := s.recoverMergeIntents(ctx, opts)
	if err != nil {
		return result, err
	}
	result.MergesRecovered = mergesRecovered
	result.MergesCancelled = mergesCancelled
	result.MergesFailed = mergesFailed

	referenced, err := s.store.ListReferencedObjectSHAs(ctx)
	if err != nil {
		return result, err
	}
	// An online backup pins objects from just before its snapshot; skip the
	// orphan delete step while it runs, leaving the rest of recovery intact.
	if backuppin.Active(filepath.Dir(s.gitRoot)) {
		return result, nil
	}
	objects, err := s.objects.List(ctx)
	if err != nil {
		return result, err
	}
	cutoff := opts.Now.Add(-opts.OrphanGrace)
	for _, info := range objects {
		if _, ok := referenced[info.SHA256]; ok {
			continue
		}
		if info.ModTime.After(cutoff) {
			continue
		}
		if err := s.objects.Delete(ctx, info.SHA256); err != nil {
			if errors.Is(err, objstore.ErrObjectNotFound) {
				continue
			}
			return result, err
		}
		result.OrphanObjectsDeleted++
	}
	return result, nil
}

func auditOrigin(value string) audit.Origin {
	switch audit.Origin(value) {
	case audit.OriginStudio, audit.OriginRunner, audit.OriginAPI:
		return audit.Origin(value)
	default:
		return audit.OriginAPI
	}
}

func (s *Service) enqueueExpiredLockNotifications(ctx context.Context, expired []model.FileLock, now time.Time) {
	if len(expired) == 0 {
		return
	}
	type lockGroup struct {
		repoID    int64
		lockGroup string
		ownerID   int64
		paths     []string
	}
	groups := map[string]*lockGroup{}
	for _, lock := range expired {
		key := strconv.FormatInt(lock.RepoID, 10) + "/" + lock.LockGroupID
		group := groups[key]
		if group == nil {
			group = &lockGroup{repoID: lock.RepoID, lockGroup: lock.LockGroupID, ownerID: lock.OwnerID}
			groups[key] = group
		}
		group.paths = append(group.paths, lock.Path)
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		group := groups[key]
		repo, err := s.store.GetRepositoryByID(ctx, group.repoID)
		if err != nil {
			continue
		}
		sort.Strings(group.paths)
		s.enqueueNotificationBestEffort(ctx, NotificationEvent{
			ProjectID: repo.ProjectID, RepoID: repo.ID, ActorID: group.ownerID,
			EventType: "repo.lock_expired", TargetType: "lock_group", TargetID: group.lockGroup,
			Summary: fmt.Sprintf("%d lock(s) expired", len(group.paths)),
			Diff: map[string]any{
				"lock_group_id": group.lockGroup, "paths": group.paths,
				"expired_count": len(group.paths), "owner_id": group.ownerID,
			},
		}, now)
	}
}
