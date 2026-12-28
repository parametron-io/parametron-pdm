package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/model"
)

// CreateMergeIntentParams carries the durable write-ahead PR merge record.
type CreateMergeIntentParams struct {
	RepoID                   int64
	WorkItemID               int64
	WorkItemNumber           int
	SourceBranch             string
	TargetBranch             string
	SourceHeadSHA            string
	TargetHeadSHA            string
	BaseHeadSHA              string
	MergeCommitSHA           string
	MergeType                string
	NeedsRefUpdate           bool
	ConflictResolution       string
	ObjectsJSON              string
	SolePolicyAdminException bool
	ActorID                  int64
	Origin                   string
	IPAddress                string
	MergedAt                 string
	WorkflowOutcomeJSON      string
	RepoWorkflowApplied      bool
	RepoBeforeJSON           string
	RepoWorkingJSON          string
	RepoRuleEventsJSON       string
	Now                      time.Time
}

const mergeIntentColumns = `id, repo_id, work_item_id, work_item_number, source_branch, target_branch,
	source_head_sha, target_head_sha, base_head_sha, merge_commit_sha, merge_type,
	needs_ref_update, conflict_resolution, objects_json, sole_policy_admin_exception,
	actor_id, origin, ip_address, merged_at, workflow_outcome_json, repo_workflow_applied,
	repo_before_json, repo_working_json, repo_rule_events_json, status,
	policy_committed, metadata_committed, workflow_applied, notification_enqueued,
	created_at, updated_at, completed_at`

func scanMergeIntent(row scanner) (model.MergeIntent, error) {
	var intent model.MergeIntent
	var needsRefUpdate, soleException, repoWorkflowApplied int
	var policyCommitted, metadataCommitted, workflowApplied, notificationEnqueued int
	var completedAt sql.NullString
	if err := row.Scan(
		&intent.ID, &intent.RepoID, &intent.WorkItemID, &intent.WorkItemNumber,
		&intent.SourceBranch, &intent.TargetBranch,
		&intent.SourceHeadSHA, &intent.TargetHeadSHA, &intent.BaseHeadSHA,
		&intent.MergeCommitSHA, &intent.MergeType,
		&needsRefUpdate, &intent.ConflictResolution, &intent.ObjectsJSON, &soleException,
		&intent.ActorID, &intent.Origin, &intent.IPAddress, &intent.MergedAt,
		&intent.WorkflowOutcomeJSON, &repoWorkflowApplied,
		&intent.RepoBeforeJSON, &intent.RepoWorkingJSON, &intent.RepoRuleEventsJSON,
		&intent.Status,
		&policyCommitted, &metadataCommitted, &workflowApplied, &notificationEnqueued,
		&intent.CreatedAt, &intent.UpdatedAt, &completedAt,
	); err != nil {
		return model.MergeIntent{}, err
	}
	intent.NeedsRefUpdate = needsRefUpdate != 0
	intent.SolePolicyAdminException = soleException != 0
	intent.RepoWorkflowApplied = repoWorkflowApplied != 0
	intent.PolicyCommitted = policyCommitted != 0
	intent.MetadataCommitted = metadataCommitted != 0
	intent.WorkflowApplied = workflowApplied != 0
	intent.NotificationEnqueued = notificationEnqueued != 0
	if completedAt.Valid {
		value := completedAt.String
		intent.CompletedAt = &value
	}
	return intent, nil
}

// CreateMergeIntent inserts a prepared write-ahead PR merge record. A pending
// record already existing for the same work item returns merge_in_progress.
func (s *Store) CreateMergeIntent(ctx context.Context, params CreateMergeIntentParams) (model.MergeIntent, error) {
	if params.RepoID <= 0 || params.WorkItemID <= 0 || params.WorkItemNumber <= 0 ||
		strings.TrimSpace(params.SourceBranch) == "" || strings.TrimSpace(params.TargetBranch) == "" ||
		strings.TrimSpace(params.MergeCommitSHA) == "" || params.ActorID <= 0 {
		return model.MergeIntent{}, model.NewError("invalid_request", "merge intent fields are invalid")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	nowString := formatTimestamp(now)
	mergedAt := params.MergedAt
	if mergedAt == "" {
		mergedAt = nowString
	}
	objectsJSON := params.ObjectsJSON
	if objectsJSON == "" {
		objectsJSON = "[]"
	}
	workflowOutcomeJSON := params.WorkflowOutcomeJSON
	if workflowOutcomeJSON == "" {
		workflowOutcomeJSON = "{}"
	}
	repoBeforeJSON := params.RepoBeforeJSON
	if repoBeforeJSON == "" {
		repoBeforeJSON = "{}"
	}
	repoWorkingJSON := params.RepoWorkingJSON
	if repoWorkingJSON == "" {
		repoWorkingJSON = "{}"
	}
	repoRuleEventsJSON := params.RepoRuleEventsJSON
	if repoRuleEventsJSON == "" {
		repoRuleEventsJSON = "[]"
	}
	needsRefUpdate := 0
	if params.NeedsRefUpdate {
		needsRefUpdate = 1
	}
	soleException := 0
	if params.SolePolicyAdminException {
		soleException = 1
	}
	repoWorkflowApplied := 0
	if params.RepoWorkflowApplied {
		repoWorkflowApplied = 1
	}
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO merge_intents (
			repo_id, work_item_id, work_item_number, source_branch, target_branch,
			source_head_sha, target_head_sha, base_head_sha, merge_commit_sha, merge_type,
			needs_ref_update, conflict_resolution, objects_json, sole_policy_admin_exception,
			actor_id, origin, ip_address, merged_at, workflow_outcome_json, repo_workflow_applied,
			repo_before_json, repo_working_json, repo_rule_events_json, status,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'prepared', ?, ?)`,
		params.RepoID, params.WorkItemID, params.WorkItemNumber, params.SourceBranch, params.TargetBranch,
		params.SourceHeadSHA, params.TargetHeadSHA, params.BaseHeadSHA, params.MergeCommitSHA, params.MergeType,
		needsRefUpdate, params.ConflictResolution, objectsJSON, soleException,
		params.ActorID, params.Origin, params.IPAddress, mergedAt, workflowOutcomeJSON, repoWorkflowApplied,
		repoBeforeJSON, repoWorkingJSON, repoRuleEventsJSON, nowString, nowString,
	)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique constraint") {
			return model.MergeIntent{}, model.ErrMergeInProgress
		}
		return model.MergeIntent{}, fmt.Errorf("insert merge intent: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.MergeIntent{}, fmt.Errorf("resolve merge intent id: %w", err)
	}
	intent, err := s.GetMergeIntentByID(ctx, id)
	if err != nil {
		return model.MergeIntent{}, err
	}
	return intent, nil
}

// GetMergeIntentByID loads one merge intent by id.
func (s *Store) GetMergeIntentByID(ctx context.Context, id int64) (model.MergeIntent, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+mergeIntentColumns+` FROM merge_intents WHERE id = ?`, id)
	intent, err := scanMergeIntent(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.MergeIntent{}, model.ErrNotFound
		}
		return model.MergeIntent{}, fmt.Errorf("load merge intent %d: %w", id, err)
	}
	return intent, nil
}

// ListPendingMergeIntents returns prepared merge intents in deterministic id
// order for recovery.
func (s *Store) ListPendingMergeIntents(ctx context.Context) ([]model.MergeIntent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+mergeIntentColumns+` FROM merge_intents WHERE status = 'prepared' ORDER BY id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list pending merge intents: %w", err)
	}
	defer rows.Close()
	intents := make([]model.MergeIntent, 0)
	for rows.Next() {
		intent, err := scanMergeIntent(rows)
		if err != nil {
			return nil, fmt.Errorf("scan pending merge intent: %w", err)
		}
		intents = append(intents, intent)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending merge intents: %w", err)
	}
	return intents, nil
}

// HasPendingMergeIntentForWorkItem reports whether the work item has a pending
// (prepared) merge intent.
func (s *Store) HasPendingMergeIntentForWorkItem(ctx context.Context, workItemID int64) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM merge_intents WHERE work_item_id = ? AND status = 'prepared'`, workItemID,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("check pending merge intent for work item: %w", err)
	}
	return count > 0, nil
}

// HasPendingMergeIntentForBranch reports whether the repository source branch
// has a pending merge intent.
func (s *Store) HasPendingMergeIntentForBranch(ctx context.Context, repoID int64, branch string) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM merge_intents WHERE repo_id = ? AND source_branch = ? AND status = 'prepared'`,
		repoID, branch,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("check pending merge intent for branch: %w", err)
	}
	return count > 0, nil
}

// HasPendingMergeIntentForTargetBranch reports whether the repository target
// branch has a pending merge intent.
func (s *Store) HasPendingMergeIntentForTargetBranch(ctx context.Context, repoID int64, branch string) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM merge_intents WHERE repo_id = ? AND target_branch = ? AND status = 'prepared'`,
		repoID, branch,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("check pending merge intent for target branch: %w", err)
	}
	return count > 0, nil
}

// MarkMergeIntentStage marks one finalization stage complete on a prepared
// merge intent.
func (s *Store) MarkMergeIntentStage(ctx context.Context, id int64, stage string, now time.Time) error {
	var column string
	switch stage {
	case "policy":
		column = "policy_committed"
	case "metadata":
		column = "metadata_committed"
	case "workflow":
		column = "workflow_applied"
	case "notification":
		column = "notification_enqueued"
	default:
		return model.NewError("invalid_request", "unknown merge intent stage")
	}
	if now.IsZero() {
		now = timeNow()
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE merge_intents SET `+column+` = 1, updated_at = ? WHERE id = ? AND status = 'prepared'`,
		formatTimestamp(now), id,
	)
	if err != nil {
		return fmt.Errorf("mark merge intent stage: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve merge intent stage rows: %w", err)
	}
	if affected == 0 {
		intent, getErr := s.GetMergeIntentByID(ctx, id)
		if getErr != nil {
			return getErr
		}
		if intent.Status == "completed" || intent.Status == "cancelled" {
			return nil
		}
		return model.ErrNotFound
	}
	return nil
}

// CompleteMergeIntent transitions a prepared merge intent to completed.
func (s *Store) CompleteMergeIntent(ctx context.Context, id int64, now time.Time) error {
	if now.IsZero() {
		now = timeNow()
	}
	nowString := formatTimestamp(now)
	result, err := s.db.ExecContext(ctx,
		`UPDATE merge_intents SET status = 'completed', completed_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'prepared'`,
		nowString, nowString, id,
	)
	if err != nil {
		return fmt.Errorf("complete merge intent: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve complete merge intent rows: %w", err)
	}
	if affected == 0 {
		intent, getErr := s.GetMergeIntentByID(ctx, id)
		if getErr != nil {
			return getErr
		}
		if intent.Status == "completed" || intent.Status == "cancelled" {
			return nil
		}
		return model.ErrNotFound
	}
	return nil
}

// CancelMergeIntent transitions a prepared merge intent to cancelled when the
// target ref was never updated.
func (s *Store) CancelMergeIntent(ctx context.Context, id int64, now time.Time) error {
	if now.IsZero() {
		now = timeNow()
	}
	nowString := formatTimestamp(now)
	result, err := s.db.ExecContext(ctx,
		`UPDATE merge_intents SET status = 'cancelled', completed_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'prepared'`,
		nowString, nowString, id,
	)
	if err != nil {
		return fmt.Errorf("cancel merge intent: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve cancel merge intent rows: %w", err)
	}
	if affected == 0 {
		intent, getErr := s.GetMergeIntentByID(ctx, id)
		if getErr != nil {
			return getErr
		}
		if intent.Status == "completed" || intent.Status == "cancelled" {
			return nil
		}
		return model.ErrNotFound
	}
	return nil
}

// HasPRMergedNotification reports whether a pr.merged notification/outbox row
// already exists for the work item, preventing recovery duplicates.
func (s *Store) HasPRMergedNotification(ctx context.Context, repoID int64, number int) (bool, error) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM notifications
		 WHERE repo_id = ? AND event_type = 'pr.merged' AND target_type = 'work_item' AND target_id = ?`,
		repoID, strconv.Itoa(number),
	).Scan(&count); err != nil {
		return false, fmt.Errorf("check pr.merged notifications: %w", err)
	}
	if count > 0 {
		return true, nil
	}
	// Match this repository and PR specifically: another repository in the
	// same project can legitimately have a pr.merged notification for the same
	// PR number.
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM notification_outbox
		 WHERE project_id = (SELECT project_id FROM repositories WHERE id = ?)
		   AND event_type = 'pr.merged'
		   AND CAST(json_extract(payload_json, '$.repo_id') AS INTEGER) = ?
		   AND json_extract(payload_json, '$.target_id') = ?`,
		repoID, repoID, strconv.Itoa(number),
	).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("check pr.merged notification outbox: %w", err)
	}
	return count > 0, nil
}
