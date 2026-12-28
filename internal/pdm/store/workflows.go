package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"parametron/internal/pdm/model"
)

// HasActiveLocks reports whether the repository has any active non-expired
// locks, optionally excluding locks owned by excludeOwnerID.
func (s *Store) HasActiveLocks(ctx context.Context, repoID, excludeOwnerID int64, now time.Time) (bool, error) {
	locks, err := s.ListActiveLocks(ctx, repoID, excludeOwnerID, now)
	if err != nil {
		return false, err
	}
	return len(locks) > 0, nil
}

// ListActiveLocks returns active non-expired locks in deterministic path/id
// order, optionally excluding locks owned by excludeOwnerID.
func (s *Store) ListActiveLocks(ctx context.Context, repoID, excludeOwnerID int64, now time.Time) ([]model.FileLock, error) {
	if now.IsZero() {
		now = timeNow()
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at
		 FROM file_locks WHERE repo_id = ? ORDER BY path ASC, id ASC`, repoID,
	)
	if err != nil {
		return nil, fmt.Errorf("list active locks: %w", err)
	}
	defer rows.Close()
	locks := make([]model.FileLock, 0)
	for rows.Next() {
		var lock model.FileLock
		var expires sql.NullString
		if err := rows.Scan(&lock.ID, &lock.RepoID, &lock.OwnerID, &lock.LockGroupID, &lock.Scope, &lock.Path, &expires, &lock.CreatedAt); err != nil {
			return nil, fmt.Errorf("scan active lock: %w", err)
		}
		if excludeOwnerID > 0 && lock.OwnerID == excludeOwnerID {
			continue
		}
		if lockExpired(expires, now) {
			continue
		}
		if expires.Valid && expires.String != "" {
			value := expires.String
			lock.ExpiresAt = &value
		}
		locks = append(locks, lock)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active locks: %w", err)
	}
	return locks, nil
}

// LatestJobStatus returns the status of the newest job for a repository or a
// specific work item (when workItemID > 0 and at least one job references it).
func (s *Store) LatestJobStatus(ctx context.Context, repoID, workItemID int64) (string, bool, error) {
	var row *sql.Row
	if workItemID > 0 {
		row = s.db.QueryRowContext(ctx,
			`SELECT status FROM jobs WHERE repo_id = ? AND work_item_id = ? ORDER BY id DESC LIMIT 1`,
			repoID, workItemID,
		)
	} else {
		row = s.db.QueryRowContext(ctx,
			`SELECT status FROM jobs WHERE repo_id = ? ORDER BY id DESC LIMIT 1`, repoID,
		)
	}
	var status string
	if err := row.Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			if workItemID > 0 {
				// Fall back to the latest repository job when no PR-scoped job exists.
				return s.LatestJobStatus(ctx, repoID, 0)
			}
			return "", false, nil
		}
		return "", false, fmt.Errorf("load latest job status: %w", err)
	}
	return status, true, nil
}

// CountRepoCheckins returns how many repo.checkin audit events were recorded
// for a repository.
func (s *Store) CountRepoCheckins(ctx context.Context, repoID int64) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'repo.checkin' AND scope_type = 'repo' AND scope_id = ?`,
		repoID,
	).Scan(&count); err != nil {
		return 0, fmt.Errorf("count repository checkins: %w", err)
	}
	return count, nil
}

// RelatedWorkItem describes one work item relation endpoint and the related
// item's core state.
type RelatedWorkItem struct {
	RelationID   int64
	RelationType string
	Direction    string // outgoing (src=item) or incoming (dst=item)
	ItemID       int64
	Number       int
	Kind         string
	State        string
}

// ListRelatedWorkItems returns deterministic relation endpoints touching one
// work item ordered by relation type, related number, related id, relation id.
func (s *Store) ListRelatedWorkItems(ctx context.Context, workItemID int64) ([]RelatedWorkItem, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT r.id, r.relation_type,
		        CASE WHEN r.src_item_id = ? THEN 'outgoing' ELSE 'incoming' END,
		        other.id, other.number, other.kind, other.state
		 FROM work_item_relations r
		 JOIN work_items other ON other.id = CASE WHEN r.src_item_id = ? THEN r.dst_item_id ELSE r.src_item_id END
		 WHERE r.src_item_id = ? OR r.dst_item_id = ?
		 ORDER BY r.relation_type ASC, other.number ASC, other.id ASC, r.id ASC`,
		workItemID, workItemID, workItemID, workItemID,
	)
	if err != nil {
		return nil, fmt.Errorf("list related work items: %w", err)
	}
	defer rows.Close()
	related := make([]RelatedWorkItem, 0)
	for rows.Next() {
		var item RelatedWorkItem
		if err := rows.Scan(&item.RelationID, &item.RelationType, &item.Direction, &item.ItemID, &item.Number, &item.Kind, &item.State); err != nil {
			return nil, fmt.Errorf("scan related work item: %w", err)
		}
		related = append(related, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate related work items: %w", err)
	}
	return related, nil
}
