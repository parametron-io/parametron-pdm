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

// GetRepositoryByID loads one repository by database id.
func (s *Store) GetRepositoryByID(ctx context.Context, id int64) (model.Repository, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+repositoryColumns+` FROM repositories WHERE id = ? AND deleted_at IS NULL`, id,
	)
	repository, err := scanRepository(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Repository{}, model.ErrNotFound
		}
		return model.Repository{}, fmt.Errorf("load repository %d: %w", id, err)
	}
	return repository, nil
}

// AcquireFileLocksParams carries the inputs for an atomic file-lock acquisition.
type AcquireFileLocksParams struct {
	RepoID      int64
	OwnerID     int64
	LockGroupID string
	Branch      string
	Scope       string
	Paths       []string
	ExpiresAt   *time.Time
	Origin      audit.Origin
	IPAddress   string
	Now         time.Time
}

// ActiveLocksForRepoOwner returns active (non-expired) locks owned by ownerID,
// ordered deterministically by path.
func (s *Store) ActiveLocksForRepoOwner(ctx context.Context, repoID, ownerID int64, now time.Time) ([]model.FileLock, error) {
	if now.IsZero() {
		now = timeNow()
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at
		 FROM file_locks WHERE repo_id = ? AND owner_id = ? ORDER BY path ASC`, repoID, ownerID,
	)
	if err != nil {
		return nil, fmt.Errorf("list active locks: %w", err)
	}
	defer rows.Close()

	locks := make([]model.FileLock, 0)
	for rows.Next() {
		lock, err := scanFileLock(rows)
		if err != nil {
			return nil, fmt.Errorf("scan file lock: %w", err)
		}
		if lock.ExpiresAt != nil {
			parsed, err := time.Parse(time.RFC3339Nano, *lock.ExpiresAt)
			if err != nil {
				return nil, fmt.Errorf("parse lock expiry: %w", err)
			}
			if !parsed.After(now) {
				continue
			}
		}
		locks = append(locks, lock)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate active locks: %w", err)
	}
	return locks, nil
}

// ReleaseLockGroupParams carries the inputs for releasing one lock group.
type ReleaseLockGroupParams struct {
	RepoID      int64
	OwnerID     int64
	LockGroupID string
	Origin      audit.Origin
	IPAddress   string
	Now         time.Time
}

// ReleaseLockGroup releases all locks in a group owned by OwnerID. Releasing a
// group owned by a different actor returns forbidden; a missing group returns
// not_found.
func (s *Store) ReleaseLockGroup(ctx context.Context, params ReleaseLockGroupParams) ([]model.FileLock, error) {
	if params.RepoID <= 0 || params.OwnerID <= 0 || strings.TrimSpace(params.LockGroupID) == "" {
		return nil, model.NewError("invalid_request", "repository id, owner id, and lock group id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin lock release transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT id, repo_id, owner_id, lock_group_id, scope, path, expires_at, created_at
		 FROM file_locks WHERE repo_id = ? AND lock_group_id = ? ORDER BY path ASC`,
		params.RepoID, params.LockGroupID,
	)
	if err != nil {
		return nil, fmt.Errorf("load lock group: %w", err)
	}
	locks := make([]model.FileLock, 0)
	for rows.Next() {
		lock, err := scanFileLock(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan lock group: %w", err)
		}
		locks = append(locks, lock)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate lock group: %w", err)
	}
	rows.Close()
	if len(locks) == 0 {
		return nil, model.ErrNotFound
	}
	for _, lock := range locks {
		if lock.OwnerID != params.OwnerID {
			return nil, model.ErrForbidden
		}
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM file_locks WHERE repo_id = ? AND lock_group_id = ? AND owner_id = ?`,
		params.RepoID, params.LockGroupID, params.OwnerID,
	); err != nil {
		return nil, fmt.Errorf("delete lock group: %w", err)
	}

	paths := make([]string, 0, len(locks))
	for _, lock := range locks {
		paths = append(paths, lock.Path)
	}
	sort.Strings(paths)
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "repo.lock_released",
		ActorID:   audit.Ptr(params.OwnerID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(params.RepoID),
		Origin:    params.Origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"lockGroupId": params.LockGroupID,
			"paths":       paths,
		},
		CreatedAt: now,
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit lock release: %w", err)
	}
	return locks, nil
}

func lockExpired(expires sql.NullString, now time.Time) bool {
	if !expires.Valid {
		return false
	}
	parsed, err := time.Parse(time.RFC3339Nano, expires.String)
	if err != nil {
		return false
	}
	return !parsed.After(now)
}

func scanFileLock(row scanner) (model.FileLock, error) {
	var lock model.FileLock
	var expires sql.NullString
	if err := row.Scan(
		&lock.ID, &lock.RepoID, &lock.OwnerID, &lock.LockGroupID,
		&lock.Scope, &lock.Path, &expires, &lock.CreatedAt,
	); err != nil {
		return model.FileLock{}, err
	}
	if expires.Valid {
		value := expires.String
		lock.ExpiresAt = &value
	}
	return lock, nil
}

// CreateCheckinIntentParams carries the inputs for the Prepare phase.
type CreateCheckinIntentParams struct {
	IdempotencyKey string
	RepoID         int64
	Branch         string
	RequestHash    string
	BaseCommitSHA  string
	ChangesJSON    string
	Changes        []model.CheckinChange
	ActorID        int64
	Origin         audit.Origin
	IPAddress      string
	Now            time.Time
}

// CreateCheckinIntent writes a prepared write-ahead intent in one transaction
// after verifying that the actor currently holds active locks for every change
// path.
func (s *Store) CreateCheckinIntent(ctx context.Context, params CreateCheckinIntentParams) error {
	if strings.TrimSpace(params.IdempotencyKey) == "" || params.RepoID <= 0 || params.ActorID <= 0 {
		return model.NewError("invalid_request", "idempotency key, repository id, and actor id are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin check-in intent transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	for _, change := range params.Changes {
		if err := verifyLockHeld(ctx, tx, params.RepoID, params.ActorID, change.Path, now); err != nil {
			return err
		}
	}
	createdAt := formatTimestamp(now)
	branch := strings.TrimSpace(params.Branch)
	if branch == "" {
		defaultBranch, err := repositoryDefaultBranch(ctx, tx, params.RepoID)
		if err != nil {
			return model.NewError("storage_failed", "load repository default branch failed")
		}
		branch = defaultBranch
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO checkin_intents
			(idempotency_key, repo_id, branch, request_hash, base_commit_sha, changes_json, status, actor_id, origin, ip_address, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, 'prepared', ?, ?, ?, ?, ?)`,
		params.IdempotencyKey, params.RepoID, branch, params.RequestHash, params.BaseCommitSHA, params.ChangesJSON,
		params.ActorID, string(params.Origin), params.IPAddress, createdAt, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.NewError("idempotency_conflict", "check-in intent already exists")
		}
		return fmt.Errorf("insert check-in intent: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit check-in intent: %w", err)
	}
	return nil
}

func verifyLockHeld(ctx context.Context, tx *sql.Tx, repoID, ownerID int64, path string, now time.Time) error {
	// A path is covered by either an exact path lock or an active repo-scope
	// wildcard lock. Repo locks also cover files that do not exist yet.
	rows, err := tx.QueryContext(ctx,
		`SELECT owner_id, lock_group_id, scope, path, expires_at FROM file_locks
		 WHERE repo_id = ? AND (path = ? OR scope = 'repo')
		 ORDER BY CASE WHEN scope = 'repo' THEN 0 ELSE 1 END, id ASC`,
		repoID, path,
	)
	if err != nil {
		return fmt.Errorf("check path lock: %w", err)
	}
	defer rows.Close()
	anyRow := false
	actorActive := false
	for rows.Next() {
		var lockOwner int64
		var groupID, scope, lockPath string
		var expires sql.NullString
		if err := rows.Scan(&lockOwner, &groupID, &scope, &lockPath, &expires); err != nil {
			return fmt.Errorf("scan path lock: %w", err)
		}
		anyRow = true
		if lockExpired(expires, now) {
			continue
		}
		if lockOwner != ownerID {
			details := map[string]any{
				"path": path, "ownerId": lockOwner, "lockGroupId": groupID, "scope": scope,
			}
			if scope == "repo" {
				details["lockPath"] = lockPath
			}
			return model.NewErrorWithDetails("lock_conflict", "path is locked by another owner", details)
		}
		actorActive = true
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate path locks: %w", err)
	}
	if actorActive {
		return nil
	}
	if anyRow {
		return model.NewErrorWithDetails("lock_not_held", "path lock has expired", map[string]any{"path": path})
	}
	return model.NewErrorWithDetails("lock_not_held", "path is not locked by actor", map[string]any{"path": path})
}

// GetCheckinIntent loads one intent by idempotency key.
func (s *Store) GetCheckinIntent(ctx context.Context, idempotencyKey string) (model.CheckinIntent, error) {
	return getCheckinIntent(ctx, s.db, idempotencyKey)
}

type queryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func getCheckinIntent(ctx context.Context, db queryRower, idempotencyKey string) (model.CheckinIntent, error) {
	row := db.QueryRowContext(ctx,
		`SELECT idempotency_key, repo_id, branch, request_hash, base_commit_sha, commit_sha, changes_json, status,
		        actor_id, origin, ip_address, created_at, updated_at
		 FROM checkin_intents WHERE idempotency_key = ?`, idempotencyKey,
	)
	var intent model.CheckinIntent
	var commitSHA sql.NullString
	var actorID sql.NullInt64
	var origin sql.NullString
	var ipAddress sql.NullString
	err := row.Scan(
		&intent.IdempotencyKey, &intent.RepoID, &intent.Branch, &intent.RequestHash, &intent.BaseCommitSHA,
		&commitSHA, &intent.ChangesJSON, &intent.Status, &actorID, &origin, &ipAddress,
		&intent.CreatedAt, &intent.UpdatedAt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.CheckinIntent{}, model.ErrNotFound
		}
		return model.CheckinIntent{}, fmt.Errorf("load check-in intent: %w", err)
	}
	intent.CommitSHA = commitSHA.String
	if actorID.Valid {
		value := actorID.Int64
		intent.ActorID = &value
	}
	intent.Origin = origin.String
	intent.IPAddress = ipAddress.String
	return intent, nil
}

// ListPreparedIntents lists all prepared intents ordered deterministically.
func (s *Store) ListPreparedIntents(ctx context.Context) ([]model.CheckinIntent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT idempotency_key, repo_id, branch, request_hash, base_commit_sha, commit_sha, changes_json, status,
		        actor_id, origin, ip_address, created_at, updated_at
		 FROM checkin_intents WHERE status = 'prepared' ORDER BY created_at ASC, idempotency_key ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("list prepared intents: %w", err)
	}
	defer rows.Close()

	intents := make([]model.CheckinIntent, 0)
	for rows.Next() {
		var intent model.CheckinIntent
		var commitSHA sql.NullString
		var actorID sql.NullInt64
		var origin sql.NullString
		var ipAddress sql.NullString
		if err := rows.Scan(
			&intent.IdempotencyKey, &intent.RepoID, &intent.Branch, &intent.RequestHash, &intent.BaseCommitSHA,
			&commitSHA, &intent.ChangesJSON, &intent.Status, &actorID, &origin, &ipAddress,
			&intent.CreatedAt, &intent.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan prepared intent: %w", err)
		}
		intent.CommitSHA = commitSHA.String
		if actorID.Valid {
			value := actorID.Int64
			intent.ActorID = &value
		}
		intent.Origin = origin.String
		intent.IPAddress = ipAddress.String
		intents = append(intents, intent)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate prepared intents: %w", err)
	}
	return intents, nil
}

// FailCheckinIntent marks a prepared intent as failed when no Git commit exists.
func (s *Store) FailCheckinIntent(ctx context.Context, idempotencyKey string, now time.Time) error {
	if now.IsZero() {
		now = timeNow()
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE checkin_intents SET status = 'failed', updated_at = ? WHERE idempotency_key = ? AND status = 'prepared'`,
		formatTimestamp(now), idempotencyKey,
	)
	if err != nil {
		return fmt.Errorf("fail check-in intent: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve affected intents: %w", err)
	}
	if affected == 0 {
		return model.ErrNotFound
	}
	return nil
}

// CheckinObject references one content-addressed object to associate with a repo.
type CheckinObject struct {
	SHA256    string
	SizeBytes int64
}

// FinalizeCheckinParams carries the inputs for the Finalize phase.
type FinalizeCheckinParams struct {
	IdempotencyKey string
	RepoID         int64
	CommitSHA      string
	Branch         string
	Changes        []model.CheckinChange
	Objects        []CheckinObject
	GitSizeBytes   int64
	ActorID        int64
	Origin         audit.Origin
	IPAddress      string
	Now            time.Time
}

// FinalizeCheckin atomically records lfs_objects for changed content, writes
// the repo.checkin audit event, and marks the intent committed. A repeated
// finalize for an already-committed intent with the same commit SHA is a no-op.
func (s *Store) FinalizeCheckin(ctx context.Context, params FinalizeCheckinParams) error {
	if strings.TrimSpace(params.IdempotencyKey) == "" || params.RepoID <= 0 || params.CommitSHA == "" {
		return model.NewError("invalid_request", "idempotency key, repository id, and commit sha are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin check-in finalize transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	intent, err := getCheckinIntent(ctx, tx, params.IdempotencyKey)
	if err != nil {
		return err
	}
	if intent.RepoID != params.RepoID {
		return model.NewError("idempotency_conflict", "check-in intent belongs to another repository")
	}
	if intent.Status == "committed" {
		if intent.CommitSHA == params.CommitSHA {
			return nil
		}
		return model.NewError("idempotency_conflict", "check-in intent already committed with a different commit")
	}
	if intent.Status != "prepared" {
		return model.NewError("idempotency_conflict", "check-in intent is not prepared")
	}

	createdAt := formatTimestamp(now)
	quotaObjects := make([]QuotaObject, 0, len(params.Objects))
	for _, object := range params.Objects {
		quotaObjects = append(quotaObjects, QuotaObject{SHA256: object.SHA256, SizeBytes: object.SizeBytes})
	}
	projectID, quotaInfo, quotaErr := s.quotaTxCheck(ctx, tx, params.RepoID, quotaObjects, "checkin", params.ActorID, "", params.Origin, params.IPAddress, now)
	if quotaErr != nil {
		return quotaErr
	}
	if quotaInfo != nil {
		_ = tx.Rollback()
		s.recordQuotaRejection(ctx, *quotaInfo, params.ActorID, "", params.Origin, params.IPAddress, now)
		return quotaInfo.err()
	}
	for _, object := range params.Objects {
		if err := model.ValidateSHA256(object.SHA256); err != nil {
			return err
		}
		storageKey := object.SHA256[:2] + "/" + object.SHA256
		if _, err := tx.ExecContext(ctx,
			`INSERT OR IGNORE INTO lfs_objects (repo_id, sha256, size_bytes, storage_key, created_at)
			 VALUES (?, ?, ?, ?, ?)`,
			params.RepoID, object.SHA256, object.SizeBytes, storageKey, createdAt,
		); err != nil {
			return fmt.Errorf("insert lfs object: %w", err)
		}
	}

	paths := make([]string, 0, len(params.Changes))
	seen := make(map[string]struct{}, len(params.Changes))
	for _, change := range params.Changes {
		if _, ok := seen[change.Path]; ok {
			continue
		}
		seen[change.Path] = struct{}{}
		paths = append(paths, change.Path)
	}
	sort.Strings(paths)

	branch := strings.TrimSpace(params.Branch)
	if branch == "" {
		branch = intent.Branch
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "repo.checkin",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(params.RepoID),
		Origin:    params.Origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"commitSha":      params.CommitSHA,
			"baseCommitSha":  intent.BaseCommitSHA,
			"branch":         branch,
			"idempotencyKey": params.IdempotencyKey,
			"paths":          paths,
		},
		CreatedAt: now,
	}); err != nil {
		return err
	}

	if err := releaseQuotaReservationsForObjectsTx(ctx, tx, projectID, quotaObjects); err != nil {
		return err
	}
	if err := updateRepositorySizeTx(ctx, tx, params.RepoID, params.GitSizeBytes, true, createdAt); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE checkin_intents SET status = 'committed', commit_sha = ?, updated_at = ?
		 WHERE idempotency_key = ? AND status = 'prepared'`,
		params.CommitSHA, createdAt, params.IdempotencyKey,
	); err != nil {
		return fmt.Errorf("finalize check-in intent: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit check-in finalize: %w", err)
	}
	return nil
}

func optionalActorID(actorID int64) *int64 {
	if actorID <= 0 {
		return nil
	}
	return audit.Ptr(actorID)
}

func repositoryDefaultBranch(ctx context.Context, queryer rowQueryer, repoID int64) (string, error) {
	var branch string
	if err := queryer.QueryRowContext(ctx, `SELECT default_branch FROM repositories WHERE id = ? AND deleted_at IS NULL`, repoID).Scan(&branch); err != nil {
		return "", err
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		branch = "main"
	}
	return branch, nil
}

// LastCheckinActorID returns the actor id recorded by PDM for the most recent
// committed check-in on one repository branch. It intentionally reads the
// check-in intent record (not Git author metadata) and returns ok=false when
// no committed actor-attributed check-in exists for the branch.
func (s *Store) LastCheckinActorID(ctx context.Context, repoID int64, branch string) (actorID int64, ok bool, err error) {
	if repoID <= 0 {
		return 0, false, model.NewError("invalid_request", "repository id is required")
	}
	branch = strings.TrimSpace(branch)
	if branch == "" {
		defaultBranch, err := repositoryDefaultBranch(ctx, s.db, repoID)
		if err != nil {
			return 0, false, model.NewError("storage_failed", "load repository default branch failed")
		}
		branch = defaultBranch
	}
	err = s.db.QueryRowContext(ctx,
		`SELECT actor_id FROM checkin_intents
		 WHERE repo_id = ? AND branch = ? AND status = 'committed' AND actor_id IS NOT NULL
		 ORDER BY updated_at DESC, rowid DESC LIMIT 1`, repoID, branch,
	).Scan(&actorID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("load last check-in actor: %w", err)
	}
	return actorID, true, nil
}

// ListReferencedObjectSHAs returns content digests that must be retained:
// lfs_objects rows plus objects referenced by prepared intents.
func (s *Store) ListReferencedObjectSHAs(ctx context.Context) (map[string]struct{}, error) {
	referenced := make(map[string]struct{})

	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT sha256 FROM lfs_objects`)
	if err != nil {
		return nil, fmt.Errorf("list lfs object references: %w", err)
	}
	for rows.Next() {
		var digest string
		if err := rows.Scan(&digest); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan lfs object reference: %w", err)
		}
		referenced[digest] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate lfs object references: %w", err)
	}
	rows.Close()

	artifactRows, err := s.db.QueryContext(ctx, `SELECT DISTINCT sha256 FROM artifacts`)
	if err != nil {
		return nil, fmt.Errorf("list artifact object references: %w", err)
	}
	for artifactRows.Next() {
		var digest string
		if err := artifactRows.Scan(&digest); err != nil {
			artifactRows.Close()
			return nil, fmt.Errorf("scan artifact object reference: %w", err)
		}
		referenced[digest] = struct{}{}
	}
	if err := artifactRows.Err(); err != nil {
		artifactRows.Close()
		return nil, fmt.Errorf("iterate artifact object references: %w", err)
	}
	artifactRows.Close()

	for _, query := range []string{
		`SELECT DISTINCT manifest_sha256 FROM record_packages`,
		`SELECT DISTINCT payload_sha256 FROM normalized_records`,
		`SELECT DISTINCT sha256 FROM record_package_raw_evidence`,
		`SELECT DISTINCT sha256 FROM record_package_artifact_files`,
		`SELECT DISTINCT sha256 FROM work_item_attachments`,
	} {
		rows, queryErr := s.db.QueryContext(ctx, query)
		if queryErr != nil {
			return nil, fmt.Errorf("list record package object references: %w", queryErr)
		}
		for rows.Next() {
			var digest string
			if scanErr := rows.Scan(&digest); scanErr != nil {
				rows.Close()
				return nil, fmt.Errorf("scan record package object reference: %w", scanErr)
			}
			referenced[digest] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("iterate record package object references: %w", err)
		}
		rows.Close()
	}

	// Merge intents reserve their merged content objects until the intent is
	// completed or cancelled so orphan cleanup never deletes three-way merged
	// objects before ReleaseWorkItem inserts lfs_objects references.
	mergeIntentRows, err := s.db.QueryContext(ctx,
		`SELECT objects_json FROM merge_intents WHERE status IN ('prepared', 'completed')`,
	)
	if err != nil {
		return nil, fmt.Errorf("list merge intent object references: %w", err)
	}
	for mergeIntentRows.Next() {
		var objectsJSON string
		if err := mergeIntentRows.Scan(&objectsJSON); err != nil {
			mergeIntentRows.Close()
			return nil, fmt.Errorf("scan merge intent objects: %w", err)
		}
		var objects []CheckinObject
		if err := json.Unmarshal([]byte(objectsJSON), &objects); err != nil {
			mergeIntentRows.Close()
			return nil, fmt.Errorf("decode merge intent objects: %w", err)
		}
		for _, object := range objects {
			if object.SHA256 != "" {
				referenced[object.SHA256] = struct{}{}
			}
		}
	}
	if err := mergeIntentRows.Err(); err != nil {
		mergeIntentRows.Close()
		return nil, fmt.Errorf("iterate merge intent object references: %w", err)
	}
	mergeIntentRows.Close()

	intentRows, err := s.db.QueryContext(ctx, `SELECT changes_json FROM checkin_intents WHERE status = 'prepared'`)
	if err != nil {
		return nil, fmt.Errorf("list prepared intent references: %w", err)
	}
	defer intentRows.Close()
	for intentRows.Next() {
		var changesJSON string
		if err := intentRows.Scan(&changesJSON); err != nil {
			return nil, fmt.Errorf("scan prepared intent changes: %w", err)
		}
		var changes []model.CheckinChange
		if err := json.Unmarshal([]byte(changesJSON), &changes); err != nil {
			return nil, fmt.Errorf("decode prepared intent changes: %w", err)
		}
		for _, change := range changes {
			if change.SHA256 != "" {
				referenced[change.SHA256] = struct{}{}
			}
		}
	}
	if err := intentRows.Err(); err != nil {
		return nil, fmt.Errorf("iterate prepared intent references: %w", err)
	}
	return referenced, nil
}

// HasPreparedCheckinIntentForBranch reports whether a prepared check-in intent
// exists for the repository and branch.
func (s *Store) HasPreparedCheckinIntentForBranch(ctx context.Context, repoID int64, branch string) (bool, error) {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		defaultBranch, err := repositoryDefaultBranch(ctx, s.db, repoID)
		if err != nil {
			return false, model.NewError("storage_failed", "load repository default branch failed")
		}
		branch = defaultBranch
	}
	var count int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM checkin_intents WHERE repo_id = ? AND branch = ? AND status = 'prepared'`,
		repoID, branch,
	).Scan(&count); err != nil {
		return false, fmt.Errorf("check prepared intents for branch: %w", err)
	}
	return count > 0, nil
}
