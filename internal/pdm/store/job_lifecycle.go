package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

func releaseArtifactQuotaReservationsTx(ctx context.Context, tx *sql.Tx, jobID int64) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM storage_quota_reservations WHERE owner_key = ?`, fmt.Sprintf("artifact-job:%d", jobID)); err != nil {
		return fmt.Errorf("release job artifact quota reservations: %w", err)
	}
	return nil
}

// CancelJobParams carries authorized job cancellation inputs.
type CancelJobParams struct {
	JobID     int64
	ActorID   int64
	Reason    string
	Origin    audit.Origin
	IPAddress string
	Now       time.Time
}

// CancelJob transitions a queued or running job to canceled, invalidates job
// tokens, releases artifact quota reservations, and records job.canceled.
func (s *Store) CancelJob(ctx context.Context, params CancelJobParams) (model.Job, error) {
	if params.JobID <= 0 || params.ActorID <= 0 {
		return model.Job{}, model.NewError("invalid_request", "job id and actor id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	timestamp := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Job{}, fmt.Errorf("begin job cancellation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	job, err := getJob(ctx, tx, params.JobID)
	if err != nil {
		return model.Job{}, err
	}
	if job.Status != model.JobQueued && job.Status != model.JobRunning {
		return model.Job{}, model.ErrInvalidJobState
	}
	reason := strings.TrimSpace(params.Reason)
	if len(reason) > 512 || strings.ContainsAny(reason, "\r\n\x00") {
		return model.Job{}, model.NewError("invalid_request", "cancel reason is invalid")
	}
	failure := model.JobFailure{Code: "canceled", Message: "job canceled"}
	if reason != "" {
		failure.Message = "job canceled: " + reason
	}
	failureJSON, _ := json.Marshal(failure)
	cancelResult, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status = 'canceled', failure_json = ?, finished_at = ? WHERE id = ? AND status IN ('queued', 'running')`,
		string(failureJSON), timestamp, params.JobID)
	if err != nil {
		return model.Job{}, fmt.Errorf("cancel job: %w", err)
	}
	if affected, _ := cancelResult.RowsAffected(); affected != 1 {
		return model.Job{}, model.ErrInvalidJobState
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_tokens WHERE job_id = ?`, params.JobID); err != nil {
		return model.Job{}, fmt.Errorf("invalidate canceled job tokens: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM artifacts WHERE job_id = ?`, params.JobID); err != nil {
		return model.Job{}, fmt.Errorf("clear canceled job artifacts: %w", err)
	}
	if err := releaseArtifactQuotaReservationsTx(ctx, tx, params.JobID); err != nil {
		return model.Job{}, err
	}
	metadata := map[string]any{
		"jobId": params.JobID, "previousStatus": string(job.Status),
		"workflowName": job.WorkflowName, "executor": job.Executor, "reason": reason,
	}
	if job.RunnerID != nil {
		metadata["runnerId"] = *job.RunnerID
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "job.canceled",
		ActorID:   audit.Ptr(params.ActorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(job.RepoID),
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata:  metadata,
		CreatedAt: now,
	}); err != nil {
		return model.Job{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Job{}, fmt.Errorf("commit job cancellation: %w", err)
	}
	return s.GetJob(ctx, params.JobID)
}

// RetryJobParams carries authorized failed/canceled requeue inputs.
type RetryJobParams struct {
	JobID     int64
	ActorID   int64
	Reason    string
	Origin    audit.Origin
	IPAddress string
	Now       time.Time
}

// RetryJob requeues a failed or canceled job, clears runner/lease/result state,
// increments attempt_count, invalidates tokens, and records job.requeued.
func (s *Store) RetryJob(ctx context.Context, params RetryJobParams) (model.Job, error) {
	if params.JobID <= 0 || params.ActorID <= 0 {
		return model.Job{}, model.NewError("invalid_request", "job id and actor id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	reason := strings.TrimSpace(params.Reason)
	if len(reason) > 512 || strings.ContainsAny(reason, "\r\n\x00") {
		return model.Job{}, model.NewError("invalid_request", "retry reason is invalid")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Job{}, fmt.Errorf("begin job retry: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	job, err := getJob(ctx, tx, params.JobID)
	if err != nil {
		return model.Job{}, err
	}
	if job.Status != model.JobFailed && job.Status != model.JobCanceled {
		return model.Job{}, model.ErrInvalidJobState
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE jobs SET status = 'queued', runner_id = NULL, started_at = NULL, finished_at = NULL,
		        failure_json = NULL, exit_code = NULL, normalized_record_json = NULL,
		        attempt_count = attempt_count + 1, queued_at = ?
		 WHERE id = ? AND status IN ('failed', 'canceled')`, formatTimestamp(now), params.JobID)
	if err != nil {
		return model.Job{}, fmt.Errorf("requeue job: %w", err)
	}
	affected, _ := result.RowsAffected()
	if affected != 1 {
		return model.Job{}, model.ErrInvalidJobState
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM job_tokens WHERE job_id = ?`, params.JobID); err != nil {
		return model.Job{}, fmt.Errorf("invalidate retried job tokens: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM artifacts WHERE job_id = ?`, params.JobID); err != nil {
		return model.Job{}, fmt.Errorf("clear retried job artifacts: %w", err)
	}
	if err := releaseArtifactQuotaReservationsTx(ctx, tx, params.JobID); err != nil {
		return model.Job{}, err
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "job.requeued",
		ActorID:   audit.Ptr(params.ActorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(job.RepoID),
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"jobId": params.JobID, "previousStatus": string(job.Status),
			"previousAttemptCount": job.AttemptCount, "attemptCount": job.AttemptCount + 1,
			"workflowName": job.WorkflowName, "executor": job.Executor, "reason": reason,
		},
		CreatedAt: now,
	}); err != nil {
		return model.Job{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Job{}, fmt.Errorf("commit job retry: %w", err)
	}
	return s.GetJob(ctx, params.JobID)
}

// StaleJobPolicy selects how stale-runner/expired-lease running jobs recover.
type StaleJobPolicy string

const (
	StaleJobPolicyRequeue StaleJobPolicy = "requeue"
	StaleJobPolicyFail    StaleJobPolicy = "fail"
)

// RecoverStaleJobsParams controls one stale job recovery pass.
type RecoverStaleJobsParams struct {
	Now           time.Time
	LeaseDuration time.Duration
	Policy        string
}

// RecoverStaleJobsResult reports requeued/failed stale running jobs.
type RecoverStaleJobsResult struct {
	RequeuedJobs int
	FailedJobs   int
	FailedJobIDs []int64
}

// RecoverStaleJobs recovers running jobs assigned to stale/offline/revoked/
// missing runners or whose lease/token expired, according to the explicit
// requeue|fail policy. Tokens are invalidated and audit events are written.
func (s *Store) RecoverStaleJobs(ctx context.Context, params RecoverStaleJobsParams) (RecoverStaleJobsResult, error) {
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	lease := params.LeaseDuration
	if lease <= 0 {
		lease = 30 * time.Minute
	}
	policy := strings.ToLower(strings.TrimSpace(params.Policy))
	if policy == "" {
		policy = string(StaleJobPolicyRequeue)
	}
	if policy != string(StaleJobPolicyRequeue) && policy != string(StaleJobPolicyFail) {
		return RecoverStaleJobsResult{}, model.NewError("invalid_request", "stale job policy must be requeue or fail")
	}
	result := RecoverStaleJobsResult{}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("begin stale job recovery: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx,
		`SELECT j.id, j.repo_id, j.runner_id, j.started_at, j.attempt_count, j.workflow_name, j.executor,
		        COALESCE(r.state, 'offline'), COALESCE(r.name, ''),
		        (SELECT MIN(t.expires_at) FROM job_tokens t WHERE t.job_id = j.id)
		 FROM jobs j LEFT JOIN runners r ON r.id = j.runner_id
		 WHERE j.status = 'running'
		 ORDER BY j.id ASC`)
	if err != nil {
		return result, fmt.Errorf("load running jobs for recovery: %w", err)
	}
	type runningJob struct {
		id           int64
		repoID       int64
		runnerID     sql.NullInt64
		startedAt    sql.NullString
		attemptCount int
		workflowName string
		executor     string
		runnerState  string
		runnerName   string
		tokenExpires sql.NullString
	}
	jobs := make([]runningJob, 0)
	for rows.Next() {
		var job runningJob
		if err := rows.Scan(&job.id, &job.repoID, &job.runnerID, &job.startedAt, &job.attemptCount,
			&job.workflowName, &job.executor, &job.runnerState, &job.runnerName, &job.tokenExpires); err != nil {
			rows.Close()
			return result, fmt.Errorf("scan running job for recovery: %w", err)
		}
		jobs = append(jobs, job)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return result, fmt.Errorf("iterate running jobs for recovery: %w", err)
	}
	rows.Close()
	nowText := formatTimestamp(now)
	for _, job := range jobs {
		reason := staleJobReason(job.runnerID, job.runnerState, job.startedAt, job.tokenExpires, lease, now)
		if reason == "" {
			continue
		}
		_ = releaseArtifactQuotaReservationsTx(ctx, tx, job.id)
		if _, err := tx.ExecContext(ctx, `DELETE FROM job_tokens WHERE job_id = ?`, job.id); err != nil {
			return result, fmt.Errorf("invalidate recovered job tokens: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM artifacts WHERE job_id = ?`, job.id); err != nil {
			return result, fmt.Errorf("clear recovered job artifacts: %w", err)
		}
		metadata := map[string]any{
			"jobId": job.id, "previousStatus": string(model.JobRunning), "reason": reason,
			"workflowName": job.workflowName, "executor": job.executor,
			"previousAttemptCount": job.attemptCount, "recovered": true,
		}
		actorCredential := ""
		if job.runnerID.Valid {
			metadata["runnerId"] = job.runnerID.Int64
			actorCredential = fmt.Sprintf("runner:%d", job.runnerID.Int64)
		}
		switch policy {
		case string(StaleJobPolicyFail):
			failure := model.JobFailure{Code: reason, Message: "job failed during stale recovery: " + reason}
			failureJSON, _ := json.Marshal(failure)
			if _, err := tx.ExecContext(ctx,
				`UPDATE jobs SET status = 'failed', failure_json = ?, exit_code = NULL, finished_at = ?
				 WHERE id = ? AND status = 'running'`, string(failureJSON), nowText, job.id); err != nil {
				return result, fmt.Errorf("fail stale job: %w", err)
			}
			if err := audit.Record(ctx, tx, audit.Event{
				Action: "job.failed", ActorCredential: actorCredential, ScopeType: audit.ScopeRepo,
				ScopeID: audit.Ptr(job.repoID), Origin: audit.OriginAPI,
				Metadata: metadata, CreatedAt: now,
			}); err != nil {
				return result, err
			}
			result.FailedJobs++
			result.FailedJobIDs = append(result.FailedJobIDs, job.id)
		default:
			newAttempt := job.attemptCount + 1
			if _, err := tx.ExecContext(ctx,
				`UPDATE jobs SET status = 'queued', runner_id = NULL, started_at = NULL, finished_at = NULL,
				        failure_json = NULL, exit_code = NULL, normalized_record_json = NULL,
				        attempt_count = ?, queued_at = ?
				 WHERE id = ? AND status = 'running'`, newAttempt, nowText, job.id); err != nil {
				return result, fmt.Errorf("requeue stale job: %w", err)
			}
			metadata["attemptCount"] = newAttempt
			if err := audit.Record(ctx, tx, audit.Event{
				Action: "job.requeued", ActorCredential: actorCredential, ScopeType: audit.ScopeRepo,
				ScopeID: audit.Ptr(job.repoID), Origin: audit.OriginAPI,
				Metadata: metadata, CreatedAt: now,
			}); err != nil {
				return result, err
			}
			result.RequeuedJobs++
		}
	}
	if err := tx.Commit(); err != nil {
		return result, fmt.Errorf("commit stale job recovery: %w", err)
	}
	return result, nil
}

func staleJobReason(runnerID sql.NullInt64, runnerState string, startedAt, tokenExpires sql.NullString, lease time.Duration, now time.Time) string {
	if !runnerID.Valid {
		return "runner_missing"
	}
	switch runnerState {
	case model.RunnerStatusRevoked:
		return "runner_revoked"
	case model.RunnerStatusStale:
		return "runner_stale"
	case model.RunnerStatusOffline:
		return "runner_offline"
	}
	if startedAt.Valid {
		if started, err := time.Parse(time.RFC3339Nano, startedAt.String); err == nil && !started.Add(lease).After(now) {
			return "lease_expired"
		}
	}
	if tokenExpires.Valid {
		if expires, err := time.Parse(time.RFC3339Nano, tokenExpires.String); err == nil && !expires.After(now) {
			return "lease_expired"
		}
	}
	return ""
}
