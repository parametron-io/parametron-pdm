package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

// AddWorkItemReviewParams carries inputs for creating one PR review.
type AddWorkItemReviewParams struct {
	RepoID                   int64
	WorkItemID               int64
	Number                   int
	ReviewerID               int64
	Status                   string
	CommitSHA                string
	Body                     string
	Origin                   audit.Origin
	IPAddress                string
	Now                      time.Time
	SolePolicyAdminException bool
}

// AddWorkItemReview inserts a review and audit/domain events:
// pr.review_submitted always, plus pr.approved for approved reviews.
func (s *Store) AddWorkItemReview(ctx context.Context, params AddWorkItemReviewParams) (model.WorkItemReview, error) {
	if params.WorkItemID <= 0 || params.ReviewerID <= 0 {
		return model.WorkItemReview{}, model.NewError("invalid_request", "work item id and reviewer id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	createdAt := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WorkItemReview{}, fmt.Errorf("begin review transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var found int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM work_items WHERE id = ? AND repo_id = ?`, params.WorkItemID, params.RepoID).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WorkItemReview{}, model.ErrWorkItemNotFound
		}
		return model.WorkItemReview{}, fmt.Errorf("check work item for review: %w", err)
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO work_item_reviews (work_item_id, reviewer_id, status, commit_sha, body, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		params.WorkItemID, params.ReviewerID, params.Status, params.CommitSHA, params.Body, createdAt,
	)
	if err != nil {
		return model.WorkItemReview{}, fmt.Errorf("insert review: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.WorkItemReview{}, fmt.Errorf("resolve review id: %w", err)
	}
	var username string
	if err := tx.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, params.ReviewerID).Scan(&username); err != nil {
		return model.WorkItemReview{}, fmt.Errorf("load reviewer: %w", err)
	}
	metadata := map[string]any{
		"workItemId":   params.WorkItemID,
		"number":       params.Number,
		"reviewId":     id,
		"reviewerId":   params.ReviewerID,
		"reviewStatus": params.Status,
		"commitSha":    params.CommitSHA,
	}
	if params.SolePolicyAdminException {
		metadata["solePolicyAdminException"] = true
	}
	if err := audit.Record(ctx, tx, workItemAuditEvent("pr.review_submitted", params.RepoID, params.ReviewerID,
		params.Origin, params.IPAddress, now, metadata)); err != nil {
		return model.WorkItemReview{}, err
	}
	if params.Status == "approved" {
		approvalMetadata := map[string]any{
			"workItemId": params.WorkItemID,
			"number":     params.Number,
			"reviewId":   id,
			"reviewerId": params.ReviewerID,
			"commitSha":  params.CommitSHA,
		}
		if params.SolePolicyAdminException {
			approvalMetadata["solePolicyAdminException"] = true
		}
		if err := audit.Record(ctx, tx, workItemAuditEvent("pr.approved", params.RepoID, params.ReviewerID,
			params.Origin, params.IPAddress, now, approvalMetadata)); err != nil {
			return model.WorkItemReview{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return model.WorkItemReview{}, fmt.Errorf("commit review: %w", err)
	}
	return model.WorkItemReview{
		ID: id, WorkItemID: params.WorkItemID, ReviewerID: params.ReviewerID, ReviewerUsername: username,
		Status: params.Status, CommitSHA: params.CommitSHA, Body: params.Body, CreatedAt: createdAt,
	}, nil
}

// ListWorkItemReviews lists reviews ordered by ascending id.
func (s *Store) ListWorkItemReviews(ctx context.Context, workItemID int64) ([]model.WorkItemReview, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT r.id, r.work_item_id, r.reviewer_id, u.username, r.status, r.commit_sha, r.body, r.created_at
		 FROM work_item_reviews r JOIN users u ON u.id = r.reviewer_id
		 WHERE r.work_item_id = ? ORDER BY r.id ASC`, workItemID,
	)
	if err != nil {
		return nil, fmt.Errorf("list work item reviews: %w", err)
	}
	defer rows.Close()
	reviews := make([]model.WorkItemReview, 0)
	for rows.Next() {
		var review model.WorkItemReview
		if err := rows.Scan(
			&review.ID, &review.WorkItemID, &review.ReviewerID, &review.ReviewerUsername,
			&review.Status, &review.CommitSHA, &review.Body, &review.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan work item review: %w", err)
		}
		reviews = append(reviews, review)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate work item reviews: %w", err)
	}
	return reviews, nil
}

// ReleaseWorkItemParams carries inputs for atomically marking a PR released.
type ReleaseWorkItemParams struct {
	WorkItemID               int64
	RepoID                   int64
	Number                   int
	HeadSHA                  string
	ClosedAt                 string
	UpdatedAt                time.Time
	Objects                  []CheckinObject
	GitSizeBytes             int64
	ActorID                  int64
	Origin                   audit.Origin
	IPAddress                string
	ConflictResolution       string
	MergeCommitSHA           string
	TargetBranch             string
	SourceBranch             string
	TargetHeadSHA            string
	SourceHeadSHA            string
	MergeType                string
	SolePolicyAdminException bool
	Recovered                bool
}

// ReleaseWorkItem marks an open PR released, inserts merged lfs objects, and
// records pr.merged audit metadata in one transaction.
func (s *Store) ReleaseWorkItem(ctx context.Context, params ReleaseWorkItemParams) error {
	if params.WorkItemID <= 0 || params.RepoID <= 0 {
		return model.NewError("invalid_request", "work item id and repository id are required")
	}
	now := params.UpdatedAt
	if now.IsZero() {
		now = timeNow()
	}
	updatedAt := formatTimestamp(now)
	closedAt := params.ClosedAt
	if closedAt == "" {
		closedAt = updatedAt
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin release transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`UPDATE work_items SET state = 'released', head_sha = ?, closed_at = ?, updated_at = ?
		 WHERE id = ? AND repo_id = ? AND kind = 'pr' AND state = 'open'`,
		params.HeadSHA, closedAt, updatedAt, params.WorkItemID, params.RepoID,
	)
	if err != nil {
		return fmt.Errorf("release work item: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve release rows: %w", err)
	}
	if affected == 0 {
		return model.ErrInvalidWorkItemState
	}
	for _, object := range params.Objects {
		if err := model.ValidateSHA256(object.SHA256); err != nil {
			return err
		}
		storageKey := object.SHA256[:2] + "/" + object.SHA256
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO lfs_objects (repo_id, sha256, size_bytes, storage_key, created_at)
			 VALUES (?, ?, ?, ?, ?)`,
			params.RepoID, object.SHA256, object.SizeBytes, storageKey, updatedAt,
		); err != nil {
			return fmt.Errorf("insert release lfs object: %w", err)
		}
	}
	if err := updateRepositorySizeTx(ctx, tx, params.RepoID, params.GitSizeBytes, true, updatedAt); err != nil {
		return err
	}
	metadata := map[string]any{
		"workItemId":         params.WorkItemID,
		"number":             params.Number,
		"sourceBranch":       params.SourceBranch,
		"targetBranch":       params.TargetBranch,
		"sourceHeadSha":      params.SourceHeadSHA,
		"targetHeadSha":      params.TargetHeadSHA,
		"mergeCommitSha":     params.MergeCommitSHA,
		"mergeType":          params.MergeType,
		"conflictResolution": params.ConflictResolution,
		"state":              "released",
		"closedAt":           closedAt,
	}
	if params.SolePolicyAdminException {
		metadata["solePolicyAdminException"] = true
	}
	if params.Recovered {
		metadata["recovered"] = true
	}
	if err := audit.Record(ctx, tx, workItemAuditEvent("pr.merged", params.RepoID, params.ActorID,
		params.Origin, params.IPAddress, now, metadata)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit release: %w", err)
	}
	return nil
}
