package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"parametron/internal/pdm/model"
)

// GetRepoLiveSummaries returns active lock, latest job, and open-PR summaries
// for the requested repository ids in deterministic map lookup form.
func (s *Store) GetRepoLiveSummaries(ctx context.Context, repoIDs []int64, now time.Time) (map[int64]model.ViewLiveSummary, error) {
	result := map[int64]model.ViewLiveSummary{}
	if len(repoIDs) == 0 {
		return result, nil
	}
	if now.IsZero() {
		now = timeNow()
	}
	unique := map[int64]struct{}{}
	ids := make([]int64, 0, len(repoIDs))
	for _, id := range repoIDs {
		if _, ok := unique[id]; ok {
			continue
		}
		unique[id] = struct{}{}
		ids = append(ids, id)
		result[id] = model.ViewLiveSummary{}
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	in := "(" + strings.Join(placeholders, ",") + ")"
	lockRows, err := s.db.QueryContext(ctx,
		`SELECT repo_id, expires_at FROM file_locks WHERE repo_id IN `+in+` ORDER BY repo_id ASC, id ASC`, args...)
	if err != nil {
		return nil, fmt.Errorf("load view active locks: %w", err)
	}
	for lockRows.Next() {
		var repoID int64
		var expires sql.NullString
		if err := lockRows.Scan(&repoID, &expires); err != nil {
			lockRows.Close()
			return nil, fmt.Errorf("scan view lock: %w", err)
		}
		if lockExpired(expires, now) {
			continue
		}
		summary := result[repoID]
		summary.ActiveLocks++
		result[repoID] = summary
	}
	if err := lockRows.Err(); err != nil {
		lockRows.Close()
		return nil, fmt.Errorf("iterate view locks: %w", err)
	}
	lockRows.Close()

	jobRows, err := s.db.QueryContext(ctx,
		`SELECT repo_id, id, status FROM jobs WHERE repo_id IN `+in+` ORDER BY id ASC`, args...)
	if err != nil {
		return nil, fmt.Errorf("load view jobs: %w", err)
	}
	for jobRows.Next() {
		var repoID, jobID int64
		var status string
		if err := jobRows.Scan(&repoID, &jobID, &status); err != nil {
			jobRows.Close()
			return nil, fmt.Errorf("scan view job: %w", err)
		}
		summary := result[repoID]
		summary.LatestJobID = &jobID
		summary.LatestJobStatus = status
		result[repoID] = summary
	}
	if err := jobRows.Err(); err != nil {
		jobRows.Close()
		return nil, fmt.Errorf("iterate view jobs: %w", err)
	}
	jobRows.Close()

	prRows, err := s.db.QueryContext(ctx,
		`SELECT repo_id, COUNT(*) FROM work_items WHERE kind = 'pr' AND state = 'open' AND repo_id IN `+in+` GROUP BY repo_id ORDER BY repo_id ASC`, args...)
	if err != nil {
		return nil, fmt.Errorf("load view open PRs: %w", err)
	}
	for prRows.Next() {
		var repoID int64
		var count int
		if err := prRows.Scan(&repoID, &count); err != nil {
			prRows.Close()
			return nil, fmt.Errorf("scan view PR count: %w", err)
		}
		summary := result[repoID]
		summary.OpenPullRequests = count
		result[repoID] = summary
	}
	if err := prRows.Err(); err != nil {
		prRows.Close()
		return nil, fmt.Errorf("iterate view PR counts: %w", err)
	}
	prRows.Close()
	return result, nil
}

// ListWorkItemsByRepoIDs lists hydrated core rows? Kept simple: callers use
// ListWorkItems per visible repo; this helper only returns raw rows in
// deterministic repo-id/number order when needed.
func (s *Store) ListWorkItemsByRepoIDs(ctx context.Context, repoIDs []int64) ([]model.WorkItem, error) {
	if len(repoIDs) == 0 {
		return []model.WorkItem{}, nil
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+workItemColumns+` FROM work_items WHERE repo_id IN (`+strings.TrimRight(strings.Repeat("?,", len(repoIDs)), ",")+`) ORDER BY repo_id ASC, number ASC`, int64Args(repoIDs)...)
	if err != nil {
		return nil, fmt.Errorf("list view work items: %w", err)
	}
	defer rows.Close()
	items := make([]model.WorkItem, 0)
	for rows.Next() {
		item, err := scanWorkItem(rows)
		if err != nil {
			return nil, fmt.Errorf("scan view work item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate view work items: %w", err)
	}
	return items, nil
}

func int64Args(ids []int64) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}
