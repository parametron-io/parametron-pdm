package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

// CreateWorkItemReviewRequestParams records one author ask-to-review-again
// marker plus the exact legacy changes-requested review rows dismissed by it.
type CreateWorkItemReviewRequestParams struct {
	RepoID                        int64
	WorkItemID                    int64
	Number                        int
	RequestedBy                   int64
	SourceHead                    string
	DismissedReviewIDs            []int64
	RemainingCurrentHeadReviewIDs []int64
	Origin                        audit.Origin
	IPAddress                     string
	Now                           time.Time
}

func canonicalReviewIDsJSON(ids []int64) string {
	normalized := normalizeReviewIDs(ids)
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return "[]"
	}
	return string(encoded)
}

func normalizeReviewIDs(ids []int64) []int64 {
	seen := make(map[int64]struct{}, len(ids))
	normalized := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		normalized = append(normalized, id)
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i] < normalized[j] })
	return normalized
}

// ListWorkItemReviewDismissals returns the review ids dismissed by any prior
// ask-to-review-again request on the work item.
func (s *Store) ListWorkItemReviewDismissals(ctx context.Context, workItemID int64) (map[int64]struct{}, error) {
	if workItemID <= 0 {
		return map[int64]struct{}{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT d.review_id
		 FROM work_item_review_request_dismissals d
		 JOIN work_item_review_requests r ON r.id = d.request_id
		 WHERE r.work_item_id = ?`, workItemID,
	)
	if err != nil {
		return nil, fmt.Errorf("list review request dismissals: %w", err)
	}
	defer rows.Close()
	dismissed := make(map[int64]struct{})
	for rows.Next() {
		var reviewID int64
		if err := rows.Scan(&reviewID); err != nil {
			return nil, fmt.Errorf("scan review request dismissal: %w", err)
		}
		dismissed[reviewID] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate review request dismissals: %w", err)
	}
	return dismissed, nil
}

// GetWorkItemReviewRequestBySourceHead loads the most recent request marker
// for a work item and exact source head, if any, including its dismissed and
// remaining current-head review ids.
func (s *Store) GetWorkItemReviewRequestBySourceHead(ctx context.Context, workItemID int64, sourceHead string) (model.PullRequestReviewRequest, bool, error) {
	var request model.PullRequestReviewRequest
	var remainingJSON string
	err := s.db.QueryRowContext(ctx,
		`SELECT r.id, r.repo_id, r.work_item_id, w.number, r.requested_by, u.username,
		        r.source_head, r.remaining_current_head_review_ids_json, r.created_at
		 FROM work_item_review_requests r
		 JOIN work_items w ON w.id = r.work_item_id
		 JOIN users u ON u.id = r.requested_by
		 WHERE r.work_item_id = ? AND r.source_head = ?
		 ORDER BY r.id DESC LIMIT 1`, workItemID, sourceHead,
	).Scan(&request.ID, &request.RepoID, &request.WorkItemID, &request.PullRequestNumber,
		&request.RequestedBy, &request.RequestedByUsername, &request.SourceHead, &remainingJSON, &request.CreatedAt)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.PullRequestReviewRequest{}, false, nil
		}
		return model.PullRequestReviewRequest{}, false, fmt.Errorf("load review request by source head: %w", err)
	}
	dismissedIDs := make([]int64, 0)
	rows, err := s.db.QueryContext(ctx,
		`SELECT review_id FROM work_item_review_request_dismissals WHERE request_id = ? ORDER BY review_id ASC`, request.ID)
	if err != nil {
		return model.PullRequestReviewRequest{}, false, fmt.Errorf("load review request dismissals: %w", err)
	}
	for rows.Next() {
		var reviewID int64
		if err := rows.Scan(&reviewID); err != nil {
			rows.Close()
			return model.PullRequestReviewRequest{}, false, fmt.Errorf("scan review request dismissal: %w", err)
		}
		dismissedIDs = append(dismissedIDs, reviewID)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return model.PullRequestReviewRequest{}, false, fmt.Errorf("iterate review request dismissals: %w", err)
	}
	rows.Close()
	remainingIDs := make([]int64, 0)
	if strings.TrimSpace(remainingJSON) != "" {
		if err := json.Unmarshal([]byte(remainingJSON), &remainingIDs); err != nil {
			return model.PullRequestReviewRequest{}, false, fmt.Errorf("decode review request remaining ids: %w", err)
		}
	}
	request.DismissedReviewIDs = normalizeReviewIDs(dismissedIDs)
	request.DismissedCount = len(request.DismissedReviewIDs)
	request.RemainingCurrentHeadReviewIDs = normalizeReviewIDs(remainingIDs)
	return request, true, nil
}

// CreateWorkItemReviewRequest persists a review request marker, its review
// dismissals, and the pr.review_requested audit event atomically. Existing
// review rows are never modified or deleted.
func (s *Store) CreateWorkItemReviewRequest(ctx context.Context, params CreateWorkItemReviewRequestParams) (model.PullRequestReviewRequest, error) {
	if params.RepoID <= 0 || params.WorkItemID <= 0 || params.RequestedBy <= 0 {
		return model.PullRequestReviewRequest{}, model.NewError("invalid_request", "repository, work item, and requester ids are required")
	}
	if params.SourceHead == "" {
		return model.PullRequestReviewRequest{}, model.NewError("invalid_request", "source head is required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	createdAt := formatTimestamp(now)
	dismissedIDs := normalizeReviewIDs(params.DismissedReviewIDs)
	remainingIDs := normalizeReviewIDs(params.RemainingCurrentHeadReviewIDs)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.PullRequestReviewRequest{}, fmt.Errorf("begin review request transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var kind string
	if err := tx.QueryRowContext(ctx, `SELECT kind FROM work_items WHERE id = ? AND repo_id = ?`, params.WorkItemID, params.RepoID).Scan(&kind); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.PullRequestReviewRequest{}, model.ErrWorkItemNotFound
		}
		return model.PullRequestReviewRequest{}, fmt.Errorf("check work item for review request: %w", err)
	}
	if kind != "pr" {
		return model.PullRequestReviewRequest{}, model.NewErrorWithDetails("invalid_pull_request", "work item is not a pull request", map[string]any{"number": params.Number})
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO work_item_review_requests (repo_id, work_item_id, requested_by, source_head, remaining_current_head_review_ids_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		params.RepoID, params.WorkItemID, params.RequestedBy, params.SourceHead, canonicalReviewIDsJSON(remainingIDs), createdAt,
	)
	if err != nil {
		return model.PullRequestReviewRequest{}, fmt.Errorf("insert review request: %w", err)
	}
	requestID, err := result.LastInsertId()
	if err != nil {
		return model.PullRequestReviewRequest{}, fmt.Errorf("resolve review request id: %w", err)
	}
	for _, reviewID := range dismissedIDs {
		var found int
		if err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM work_item_reviews WHERE id = ? AND work_item_id = ?`, reviewID, params.WorkItemID,
		).Scan(&found); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return model.PullRequestReviewRequest{}, model.NewErrorWithDetails("invalid_review", "dismissed review does not belong to pull request", map[string]any{"reviewId": reviewID})
			}
			return model.PullRequestReviewRequest{}, fmt.Errorf("check dismissed review: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO work_item_review_request_dismissals (request_id, review_id) VALUES (?, ?)`,
			requestID, reviewID,
		); err != nil {
			return model.PullRequestReviewRequest{}, fmt.Errorf("insert review request dismissal: %w", err)
		}
	}
	var username string
	if err := tx.QueryRowContext(ctx, `SELECT username FROM users WHERE id = ?`, params.RequestedBy).Scan(&username); err != nil {
		return model.PullRequestReviewRequest{}, fmt.Errorf("load review requester: %w", err)
	}
	metadata := map[string]any{
		"workItemId":                      params.WorkItemID,
		"number":                          params.Number,
		"requestId":                       requestID,
		"requestedBy":                     params.RequestedBy,
		"sourceHead":                      params.SourceHead,
		"dismissedReviewIds":              dismissedIDs,
		"dismissedCount":                  len(dismissedIDs),
		"remainingCurrentHeadReviewIds":   remainingIDs,
		"remainingCurrentHeadReviewCount": len(remainingIDs),
	}
	if err := audit.Record(ctx, tx, workItemAuditEvent("pr.review_requested", params.RepoID, params.RequestedBy,
		params.Origin, params.IPAddress, now, metadata)); err != nil {
		return model.PullRequestReviewRequest{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.PullRequestReviewRequest{}, fmt.Errorf("commit review request: %w", err)
	}
	return model.PullRequestReviewRequest{
		ID: requestID, RepoID: params.RepoID, WorkItemID: params.WorkItemID, PullRequestNumber: params.Number,
		RequestedBy: params.RequestedBy, RequestedByUsername: username, SourceHead: params.SourceHead,
		DismissedReviewIDs: dismissedIDs, DismissedCount: len(dismissedIDs),
		RemainingCurrentHeadReviewIDs: remainingIDs, CreatedAt: createdAt,
	}, nil
}
