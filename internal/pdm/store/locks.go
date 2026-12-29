package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

// AcquireLocksOptions controls partial acquisition and append-to-existing-group
// behavior.
type AcquireLocksOptions struct {
	Partial       bool
	AppendToGroup bool
	// AppendExpiresAt, when non-nil, receives the group expiry preserved by an
	// append transaction (nil string means no lease).
	AppendExpiresAt **string
}

// AcquireFileLocks atomically acquires repo-global locks for all paths or none.
func (s *Store) AcquireFileLocks(ctx context.Context, params AcquireFileLocksParams) ([]model.FileLock, error) {
	locks, _, err := s.AcquireFileLocksWithOptions(ctx, params, AcquireLocksOptions{})
	return locks, err
}

// AcquireFileLocksWithOptions acquires locks (atomically or partially) and can
// append new paths to an existing lock group owned by the same actor.
func (s *Store) AcquireFileLocksWithOptions(
	ctx context.Context,
	params AcquireFileLocksParams,
	options AcquireLocksOptions,
) ([]model.FileLock, []model.LockConflict, error) {
	if params.RepoID <= 0 || params.OwnerID <= 0 {
		return nil, nil, model.NewError("invalid_request", "repository id and owner id are required")
	}
	if strings.TrimSpace(params.LockGroupID) == "" {
		return nil, nil, model.NewError("invalid_request", "lock group id is required")
	}
	scope := strings.TrimSpace(params.Scope)
	if scope == "" {
		scope = "file"
	}
	switch scope {
	case "file", "dependencies", "repo":
	default:
		return nil, nil, model.NewError("invalid_request", "lock scope must be one of file, dependencies, repo")
	}
	var paths []string
	if scope == "repo" {
		// A repo-scope lock covers the entire repository including paths not
		// present yet; it is stored as one wildcard row.
		paths = []string{model.RepoLockPath}
	} else {
		if len(params.Paths) == 0 {
			return nil, nil, model.NewError("invalid_request", "paths must not be empty")
		}
		paths = append([]string(nil), params.Paths...)
		sort.Strings(paths)
		for i, path := range paths {
			if err := model.ValidateRepoPath(path); err != nil {
				return nil, nil, err
			}
			if i > 0 && paths[i-1] == path {
				return nil, nil, model.NewError("invalid_path", "duplicate lock path")
			}
		}
	}

	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	var expiresText *string
	var expiresArg any
	if params.ExpiresAt != nil {
		formatted := formatTimestamp(params.ExpiresAt.UTC())
		expiresText = &formatted
		expiresArg = formatted
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("begin lock transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if options.AppendToGroup {
		rows, err := tx.QueryContext(ctx,
			`SELECT id, owner_id, expires_at FROM file_locks
			 WHERE repo_id = ? AND lock_group_id = ? ORDER BY path ASC, id ASC`,
			params.RepoID, params.LockGroupID,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("inspect lock group: %w", err)
		}
		groupOwnerSet := map[int64]struct{}{}
		activeCount := 0
		expiredCount := 0
		var earliestExpiry *time.Time
		earliestExpiryText := ""
		for rows.Next() {
			var id, ownerID int64
			var expires sql.NullString
			if err := rows.Scan(&id, &ownerID, &expires); err != nil {
				rows.Close()
				return nil, nil, fmt.Errorf("scan lock group row: %w", err)
			}
			groupOwnerSet[ownerID] = struct{}{}
			if lockExpired(expires, now) {
				expiredCount++
			} else {
				activeCount++
			}
			if expires.Valid && expires.String != "" {
				parsed, parseErr := time.Parse(time.RFC3339Nano, expires.String)
				if parseErr != nil {
					rows.Close()
					return nil, nil, fmt.Errorf("parse lock group expiry: %w", parseErr)
				}
				if earliestExpiry == nil || parsed.Before(*earliestExpiry) ||
					(parsed.Equal(*earliestExpiry) && (earliestExpiryText == "" || expires.String < earliestExpiryText)) {
					candidate := parsed
					earliestExpiry = &candidate
					earliestExpiryText = expires.String
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("iterate lock group rows: %w", err)
		}
		rows.Close()
		if activeCount == 0 || expiredCount > 0 {
			// Released groups have no rows; expired groups must never be
			// revived by appending new locks to the old group id.
			return nil, nil, model.ErrNotFound
		}
		if len(groupOwnerSet) != 1 {
			return nil, nil, model.ErrForbidden
		}
		if _, owner := groupOwnerSet[params.OwnerID]; !owner {
			return nil, nil, model.ErrForbidden
		}
		// Read the current group expiry inside the transaction so a heartbeat
		// that committed after the caller's read is preserved; never overwrite
		// the whole group with a stale caller-provided expiry.
		if earliestExpiry != nil {
			expiresText = &earliestExpiryText
			expiresArg = earliestExpiryText
		} else {
			expiresText = nil
			expiresArg = nil
		}
		if options.AppendExpiresAt != nil {
			if expiresText != nil {
				copied := *expiresText
				*options.AppendExpiresAt = &copied
			} else {
				*options.AppendExpiresAt = nil
			}
		}
		// Keep every lock in the group on one shared expiry.
		if _, err := tx.ExecContext(ctx,
			`UPDATE file_locks SET expires_at = ? WHERE repo_id = ? AND lock_group_id = ?`,
			expiresArg, params.RepoID, params.LockGroupID,
		); err != nil {
			return nil, nil, fmt.Errorf("normalize lock group expiry: %w", err)
		}
	}

	if scope == "repo" {
		rows, err := tx.QueryContext(ctx,
			`SELECT id, owner_id, lock_group_id, scope, path, expires_at FROM file_locks
			 WHERE repo_id = ? ORDER BY path ASC, id ASC`, params.RepoID,
		)
		if err != nil {
			return nil, nil, fmt.Errorf("inspect repository locks: %w", err)
		}
		var conflict *model.LockConflict
		var conflictScope string
		for rows.Next() {
			var id, ownerID int64
			var groupID, rowScope, path string
			var expires sql.NullString
			if err := rows.Scan(&id, &ownerID, &groupID, &rowScope, &path, &expires); err != nil {
				rows.Close()
				return nil, nil, fmt.Errorf("scan repository lock: %w", err)
			}
			if lockExpired(expires, now) || ownerID == params.OwnerID {
				continue
			}
			conflict = &model.LockConflict{Path: path, OwnerID: ownerID, LockGroupID: groupID}
			if expires.Valid {
				value := expires.String
				conflict.ExpiresAt = &value
			}
			conflictScope = rowScope
			break
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("iterate repository locks: %w", err)
		}
		rows.Close()
		if conflict != nil {
			details := map[string]any{
				"path": conflict.Path, "ownerId": conflict.OwnerID,
				"lockGroupId": conflict.LockGroupID, "scope": conflictScope,
			}
			if conflict.ExpiresAt != nil {
				details["expiresAt"] = *conflict.ExpiresAt
			}
			return nil, nil, model.NewErrorWithDetails("lock_conflict", "repository is locked", details)
		}
	} else {
		var repoOwnerID int64
		var repoGroupID string
		var repoExpires sql.NullString
		err := tx.QueryRowContext(ctx,
			`SELECT owner_id, lock_group_id, expires_at FROM file_locks
			 WHERE repo_id = ? AND scope = 'repo' ORDER BY id ASC LIMIT 1`, params.RepoID,
		).Scan(&repoOwnerID, &repoGroupID, &repoExpires)
		if err == nil && !lockExpired(repoExpires, now) && repoOwnerID != params.OwnerID {
			details := map[string]any{
				"path": paths[0], "ownerId": repoOwnerID,
				"lockGroupId": repoGroupID, "scope": "repo",
			}
			if repoExpires.Valid {
				details["expiresAt"] = repoExpires.String
			}
			return nil, nil, model.NewErrorWithDetails("lock_conflict", "repository is locked", details)
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("inspect repository lock: %w", err)
		}
	}

	createdAt := formatTimestamp(now)
	locks := make([]model.FileLock, 0, len(paths))
	conflicts := make([]model.LockConflict, 0)
	for _, path := range paths {
		var existingID, existingOwner int64
		var existingGroup string
		var existingExpires sql.NullString
		err := tx.QueryRowContext(ctx,
			`SELECT id, owner_id, lock_group_id, expires_at FROM file_locks WHERE repo_id = ? AND path = ?`,
			params.RepoID, path,
		).Scan(&existingID, &existingOwner, &existingGroup, &existingExpires)
		if err == nil {
			if lockExpired(existingExpires, now) {
				if _, err := tx.ExecContext(ctx, `DELETE FROM file_locks WHERE id = ?`, existingID); err != nil {
					return nil, nil, fmt.Errorf("reclaim expired lock: %w", err)
				}
				expiredValue := ""
				if existingExpires.Valid {
					expiredValue = existingExpires.String
				}
				if err := audit.Record(ctx, tx, audit.Event{
					Action:    "repo.lock_expired",
					ScopeType: audit.ScopeRepo,
					ScopeID:   audit.Ptr(params.RepoID),
					Origin:    origin,
					IPAddress: params.IPAddress,
					Metadata: map[string]any{
						"path":        path,
						"ownerId":     existingOwner,
						"lockGroupId": existingGroup,
						"expiresAt":   expiredValue,
						"reclaimedBy": params.OwnerID,
					},
					CreatedAt: now,
				}); err != nil {
					return nil, nil, err
				}
			} else {
				if options.AppendToGroup && existingOwner == params.OwnerID && existingGroup == params.LockGroupID {
					// Duplicate path already in this group is already satisfied;
					// never create a second row.
					continue
				}
				conflict := model.LockConflict{Path: path, OwnerID: existingOwner, LockGroupID: existingGroup}
				if existingExpires.Valid {
					value := existingExpires.String
					conflict.ExpiresAt = &value
				}
				if options.Partial {
					conflicts = append(conflicts, conflict)
					continue
				}
				details := map[string]any{
					"path":        path,
					"ownerId":     existingOwner,
					"lockGroupId": existingGroup,
				}
				if existingExpires.Valid {
					details["expiresAt"] = existingExpires.String
				}
				return nil, nil, model.NewErrorWithDetails("lock_conflict", "path is already locked", details)
			}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, fmt.Errorf("check existing lock: %w", err)
		}

		result, err := tx.ExecContext(ctx,
			`INSERT INTO file_locks (repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			params.RepoID, params.OwnerID, params.LockGroupID, scope, path, expiresArg, createdAt,
		)
		if err != nil {
			if isUniqueConstraint(err) {
				return nil, nil, model.NewErrorWithDetails("lock_conflict", "path is already locked", map[string]any{"path": path})
			}
			return nil, nil, fmt.Errorf("insert file lock: %w", err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			return nil, nil, fmt.Errorf("resolve lock id: %w", err)
		}
		locks = append(locks, model.FileLock{
			ID:          id,
			RepoID:      params.RepoID,
			OwnerID:     params.OwnerID,
			LockGroupID: params.LockGroupID,
			Scope:       scope,
			Path:        path,
			ExpiresAt:   expiresText,
			CreatedAt:   createdAt,
		})
	}
	sort.Slice(conflicts, func(i, j int) bool { return conflicts[i].Path < conflicts[j].Path })

	if len(locks) > 0 {
		acquiredPaths := make([]string, 0, len(locks))
		for _, lock := range locks {
			acquiredPaths = append(acquiredPaths, lock.Path)
		}
		sort.Strings(acquiredPaths)
		metadata := map[string]any{
			"lockGroupId": params.LockGroupID,
			"scope":       scope,
			"branch":      params.Branch,
			"paths":       acquiredPaths,
		}
		if len(conflicts) > 0 {
			conflictPaths := make([]string, 0, len(conflicts))
			for _, conflict := range conflicts {
				conflictPaths = append(conflictPaths, conflict.Path)
			}
			metadata["conflictPaths"] = conflictPaths
		}
		if options.AppendToGroup {
			metadata["append"] = true
		}
		if err := audit.Record(ctx, tx, audit.Event{
			Action:    "repo.lock_acquired",
			ActorID:   audit.Ptr(params.OwnerID),
			ScopeType: audit.ScopeRepo,
			ScopeID:   audit.Ptr(params.RepoID),
			Origin:    origin,
			IPAddress: params.IPAddress,
			Metadata:  metadata,
			CreatedAt: now,
		}); err != nil {
			return nil, nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, nil, fmt.Errorf("commit lock acquisition: %w", err)
	}
	return locks, conflicts, nil
}

// ActiveLockWithHolder is one active repository lock with its holder's
// username (safe identity fields only).
type ActiveLockWithHolder struct {
	Lock     model.FileLock
	Username string
}

// ListActiveRepositoryLocks returns active (non-expired) locks for a
// repository in deterministic path/id order with holder usernames.
func (s *Store) ListActiveRepositoryLocks(ctx context.Context, repoID int64, now time.Time) ([]ActiveLockWithHolder, error) {
	if now.IsZero() {
		now = timeNow()
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT l.id, l.repo_id, l.owner_id, l.lock_group_id, l.scope, l.path, l.expires_at, l.created_at, u.username
		 FROM file_locks l JOIN users u ON u.id = l.owner_id
		 WHERE l.repo_id = ? ORDER BY l.path ASC, l.id ASC`, repoID,
	)
	if err != nil {
		return nil, fmt.Errorf("list active repository locks: %w", err)
	}
	defer rows.Close()
	locks := make([]ActiveLockWithHolder, 0)
	for rows.Next() {
		var lock model.FileLock
		var expires sql.NullString
		var username string
		if err := rows.Scan(
			&lock.ID, &lock.RepoID, &lock.OwnerID, &lock.LockGroupID,
			&lock.Scope, &lock.Path, &expires, &lock.CreatedAt, &username,
		); err != nil {
			return nil, fmt.Errorf("scan active repository lock: %w", err)
		}
		if expires.Valid {
			value := expires.String
			lock.ExpiresAt = &value
		}
		if lockExpired(expires, now) {
			continue
		}
		locks = append(locks, ActiveLockWithHolder{Lock: lock, Username: username})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active repository locks: %w", err)
	}
	return locks, nil
}

// GetLockGroup loads all locks in one repository lock group ordered by path.
func (s *Store) GetLockGroup(ctx context.Context, repoID int64, lockGroupID string) ([]model.FileLock, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at
		 FROM file_locks WHERE repo_id = ? AND lock_group_id = ? ORDER BY path ASC`,
		repoID, lockGroupID,
	)
	if err != nil {
		return nil, fmt.Errorf("load lock group: %w", err)
	}
	defer rows.Close()
	locks := make([]model.FileLock, 0)
	for rows.Next() {
		lock, err := scanFileLock(rows)
		if err != nil {
			return nil, fmt.Errorf("scan lock group: %w", err)
		}
		locks = append(locks, lock)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate lock group: %w", err)
	}
	if len(locks) == 0 {
		return nil, model.ErrNotFound
	}
	return locks, nil
}

// GetLockByID loads one lock row in a repository.
func (s *Store) GetLockByID(ctx context.Context, repoID, lockID int64) (model.FileLock, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at
		 FROM file_locks WHERE repo_id = ? AND id = ?`, repoID, lockID,
	)
	lock, err := scanFileLock(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.FileLock{}, model.ErrNotFound
		}
		return model.FileLock{}, fmt.Errorf("load lock: %w", err)
	}
	return lock, nil
}

// ForceReleaseLockGroupParams carries inputs for privileged group deletion.
type ForceReleaseLockGroupParams struct {
	RepoID      int64
	LockGroupID string
	ActorID     int64
	Origin      audit.Origin
	IPAddress   string
	Now         time.Time
}

// ForceReleaseLockGroup deletes a lock group regardless of owner and records
// repo.lock_force_unlocked with previous owner inventory.
func (s *Store) ForceReleaseLockGroup(ctx context.Context, params ForceReleaseLockGroupParams) ([]model.FileLock, error) {
	if params.RepoID <= 0 || strings.TrimSpace(params.LockGroupID) == "" {
		return nil, model.NewError("invalid_request", "repository id and lock group id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin force unlock transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	locks, err := loadLockGroupTx(ctx, tx, params.RepoID, params.LockGroupID)
	if err != nil {
		return nil, err
	}
	if len(locks) == 0 {
		return nil, model.ErrNotFound
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM file_locks WHERE repo_id = ? AND lock_group_id = ?`, params.RepoID, params.LockGroupID,
	); err != nil {
		return nil, fmt.Errorf("delete lock group: %w", err)
	}
	paths := make([]string, 0, len(locks))
	ownerSet := map[int64]struct{}{}
	for _, lock := range locks {
		paths = append(paths, lock.Path)
		ownerSet[lock.OwnerID] = struct{}{}
	}
	sort.Strings(paths)
	ownerIDs := make([]int64, 0, len(ownerSet))
	for id := range ownerSet {
		ownerIDs = append(ownerIDs, id)
	}
	sort.Slice(ownerIDs, func(i, j int) bool { return ownerIDs[i] < ownerIDs[j] })
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "repo.lock_force_unlocked",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(params.RepoID),
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"lockGroupId": params.LockGroupID,
			"paths":       paths,
			"ownerIds":    ownerIDs,
		},
		CreatedAt: now,
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit force unlock: %w", err)
	}
	return locks, nil
}

// ExtendLocksForOwnerParams carries inputs for heartbeat lease extension.
type ExtendLocksForOwnerParams struct {
	RepoID      int64
	OwnerID     int64
	LockGroupID string
	ExpiresAt   *time.Time
	Origin      audit.Origin
	IPAddress   string
	Now         time.Time
}

// ExtendLocksForOwner updates expires_at for all active locks owned by OwnerID
// (optionally limited to one lock group) and returns the updated lock rows.
func (s *Store) ExtendLocksForOwner(ctx context.Context, params ExtendLocksForOwnerParams) ([]model.FileLock, error) {
	if params.RepoID <= 0 || params.OwnerID <= 0 {
		return nil, model.NewError("invalid_request", "repository id and owner id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	query := `SELECT id, repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at
		FROM file_locks WHERE repo_id = ? AND owner_id = ?`
	args := []any{params.RepoID, params.OwnerID}
	if strings.TrimSpace(params.LockGroupID) != "" {
		query += ` AND lock_group_id = ?`
		args = append(args, params.LockGroupID)
	}
	query += ` ORDER BY path ASC`
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin heartbeat transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("load active locks for heartbeat: %w", err)
	}
	active := make([]model.FileLock, 0)
	for rows.Next() {
		lock, err := scanFileLock(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan active lock: %w", err)
		}
		if lock.ExpiresAt != nil {
			parsed, parseErr := time.Parse(time.RFC3339Nano, *lock.ExpiresAt)
			if parseErr != nil {
				rows.Close()
				return nil, fmt.Errorf("parse lock expiry: %w", parseErr)
			}
			if !parsed.After(now) {
				continue
			}
		}
		active = append(active, lock)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate active locks: %w", err)
	}
	rows.Close()

	var expiresText *string
	var expiresArg any
	if params.ExpiresAt != nil {
		formatted := formatTimestamp(params.ExpiresAt.UTC())
		expiresText = &formatted
		expiresArg = formatted
	}
	updated := make([]model.FileLock, 0, len(active))
	for _, lock := range active {
		if _, err := tx.ExecContext(ctx,
			`UPDATE file_locks SET expires_at = ? WHERE id = ?`, expiresArg, lock.ID,
		); err != nil {
			return nil, fmt.Errorf("extend lock lease: %w", err)
		}
		lock.ExpiresAt = expiresText
		updated = append(updated, lock)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit heartbeat: %w", err)
	}
	return updated, nil
}

// TransferLockParams carries inputs for transferring one lock to another user.
type TransferLockParams struct {
	RepoID       int64
	LockID       int64
	TargetUserID int64
	ActorID      int64
	Origin       audit.Origin
	IPAddress    string
	Now          time.Time
}

// TransferLock changes one lock's owner and records repo.lock_transferred.
func (s *Store) TransferLock(ctx context.Context, params TransferLockParams) (model.FileLock, error) {
	if params.RepoID <= 0 || params.LockID <= 0 || params.TargetUserID <= 0 {
		return model.FileLock{}, model.NewError("invalid_request", "repository id, lock id, and target user id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.FileLock{}, fmt.Errorf("begin transfer transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx,
		`SELECT id, repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at
		 FROM file_locks WHERE repo_id = ? AND id = ?`, params.RepoID, params.LockID,
	)
	lock, err := scanFileLock(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.FileLock{}, model.ErrNotFound
		}
		return model.FileLock{}, fmt.Errorf("load lock for transfer: %w", err)
	}
	var found int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM users WHERE id = ?`, params.TargetUserID).Scan(&found); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.FileLock{}, model.ErrUserNotFound
		}
		return model.FileLock{}, fmt.Errorf("check transfer target: %w", err)
	}
	fromUserID := lock.OwnerID
	if _, err := tx.ExecContext(ctx, `UPDATE file_locks SET owner_id = ? WHERE id = ?`, params.TargetUserID, lock.ID); err != nil {
		return model.FileLock{}, fmt.Errorf("update lock owner: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "repo.lock_transferred",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(params.RepoID),
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"lockId":      lock.ID,
			"path":        lock.Path,
			"lockGroupId": lock.LockGroupID,
			"fromUserId":  fromUserID,
			"toUserId":    params.TargetUserID,
		},
		CreatedAt: now,
	}); err != nil {
		return model.FileLock{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.FileLock{}, fmt.Errorf("commit lock transfer: %w", err)
	}
	lock.OwnerID = params.TargetUserID
	return lock, nil
}

// ReleaseExpiredLocks removes expired lock rows, audit-logs each expiration,
// and returns the removed count.
func (s *Store) ReleaseExpiredLocks(ctx context.Context, now time.Time) (int, error) {
	locks, err := s.ReleaseExpiredLocksWithDetails(ctx, now)
	return len(locks), err
}

// ReleaseExpiredLocksWithDetails removes expired lock rows, audit-logs each
// expiration, and returns the removed lock rows ordered deterministically.
func (s *Store) ReleaseExpiredLocksWithDetails(ctx context.Context, now time.Time) ([]model.FileLock, error) {
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin expired lock transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx,
		`SELECT id, repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at
		 FROM file_locks WHERE expires_at IS NOT NULL ORDER BY id ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("load expiring locks: %w", err)
	}
	expired := make([]model.FileLock, 0)
	for rows.Next() {
		lock, err := scanFileLock(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan expiring lock: %w", err)
		}
		if lock.ExpiresAt == nil {
			continue
		}
		parsed, err := time.Parse(time.RFC3339Nano, *lock.ExpiresAt)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("parse lock expiry: %w", err)
		}
		if !parsed.After(now) {
			expired = append(expired, lock)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate expiring locks: %w", err)
	}
	rows.Close()
	for _, lock := range expired {
		if _, err := tx.ExecContext(ctx, `DELETE FROM file_locks WHERE id = ?`, lock.ID); err != nil {
			return nil, fmt.Errorf("delete expired lock: %w", err)
		}
		if err := audit.Record(ctx, tx, audit.Event{
			Action:    "repo.lock_expired",
			ScopeType: audit.ScopeRepo,
			ScopeID:   audit.Ptr(lock.RepoID),
			Origin:    audit.OriginAPI,
			Metadata: map[string]any{
				"path":        lock.Path,
				"ownerId":     lock.OwnerID,
				"lockGroupId": lock.LockGroupID,
				"expiresAt":   lock.ExpiresAt,
			},
			CreatedAt: now,
		}); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit expired locks: %w", err)
	}
	return expired, nil
}

func loadLockGroupTx(ctx context.Context, tx *sql.Tx, repoID int64, lockGroupID string) ([]model.FileLock, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT id, repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at
		 FROM file_locks WHERE repo_id = ? AND lock_group_id = ? ORDER BY path ASC`,
		repoID, lockGroupID,
	)
	if err != nil {
		return nil, fmt.Errorf("load lock group: %w", err)
	}
	defer rows.Close()
	locks := make([]model.FileLock, 0)
	for rows.Next() {
		lock, err := scanFileLock(rows)
		if err != nil {
			return nil, fmt.Errorf("scan lock group: %w", err)
		}
		locks = append(locks, lock)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate lock group: %w", err)
	}
	return locks, nil
}
