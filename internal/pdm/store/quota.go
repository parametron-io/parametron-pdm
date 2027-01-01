package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

const defaultQuotaReservationTTL = time.Hour

// QuotaObject is one content digest and size considered for quota accounting.
type QuotaObject struct {
	SHA256    string
	SizeBytes int64
}

// ReserveProjectQuotaParams carries one quota reservation request.
type ReserveProjectQuotaParams struct {
	ProjectID       int64
	RepoID          int64
	Objects         []QuotaObject
	OwnerKind       string
	OwnerKey        string
	TTL             time.Duration
	ActorID         int64
	ActorCredential string
	Origin          audit.Origin
	IPAddress       string
	Operation       string
	Now             time.Time
}

// CheckProjectQuotaParams carries one non-reserving quota check request.
type CheckProjectQuotaParams struct {
	ProjectID       int64
	RepoID          int64
	Objects         []QuotaObject
	ActorID         int64
	ActorCredential string
	Origin          audit.Origin
	IPAddress       string
	Operation       string
	Now             time.Time
}

// UpdateProjectStorageQuotaParams carries one quota configuration update.
type UpdateProjectStorageQuotaParams struct {
	ProjectID         int64
	StorageQuotaBytes *int64
	ActorID           int64
	Origin            audit.Origin
	IPAddress         string
	Now               time.Time
}

type quotaQueryer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type projectQuotaState struct {
	Quota         *int64
	Durable       map[string]int64
	Reserved      map[string]int64
	UsedBytes     int64
	ReservedBytes int64
}

type quotaExceededInfo struct {
	ProjectID      int64
	RepoID         int64
	LimitBytes     int64
	UsedBytes      int64
	ReservedBytes  int64
	RequestedBytes int64
	Additional     int64
	ProjectedBytes int64
	Objects        []QuotaObject
	Operation      string
}

func (info quotaExceededInfo) details() map[string]any {
	return map[string]any{
		"project_id":       info.ProjectID,
		"repo_id":          info.RepoID,
		"limit_bytes":      info.LimitBytes,
		"used_bytes":       info.UsedBytes,
		"reserved_bytes":   info.ReservedBytes,
		"requested_bytes":  info.RequestedBytes,
		"additional_bytes": info.Additional,
		"projected_bytes":  info.ProjectedBytes,
	}
}

func (info quotaExceededInfo) err() error {
	return model.NewErrorWithDetails("quota_exceeded", "project storage quota exceeded", info.details())
}

func quotaStateWithQuerier(ctx context.Context, q quotaQueryer, projectID int64, now time.Time) (projectQuotaState, error) {
	state := projectQuotaState{Durable: map[string]int64{}, Reserved: map[string]int64{}}
	var quota sql.NullInt64
	if err := q.QueryRowContext(ctx, `SELECT storage_quota_bytes FROM projects WHERE id = ?`, projectID).Scan(&quota); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return state, model.ErrNotFound
		}
		return state, fmt.Errorf("load project quota: %w", err)
	}
	if quota.Valid {
		value := quota.Int64
		state.Quota = &value
	}
	durableQuery := `SELECT sha256, MAX(size_bytes) FROM (
		SELECT l.sha256 AS sha256, l.size_bytes AS size_bytes
		FROM lfs_objects l JOIN repositories r ON r.id = l.repo_id
		WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
		UNION ALL
		SELECT a.sha256 AS sha256, a.size_bytes AS size_bytes
		FROM artifacts a JOIN repositories r ON r.id = a.repo_id
		WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
		UNION ALL
		SELECT p.manifest_sha256 AS sha256, length(CAST(p.manifest_json AS BLOB)) AS size_bytes
		FROM record_packages p JOIN repositories r ON r.id = p.repo_id
		WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
		UNION ALL
		SELECT n.payload_sha256 AS sha256, length(CAST(n.payload_json AS BLOB)) AS size_bytes
		FROM normalized_records n JOIN repositories r ON r.id = n.repo_id
		WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
		UNION ALL
		SELECT e.sha256 AS sha256, e.size_bytes AS size_bytes
		FROM record_package_raw_evidence e JOIN repositories r ON r.id = e.repo_id
		WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
		UNION ALL
		SELECT f.sha256 AS sha256, f.size_bytes AS size_bytes
		FROM record_package_artifact_files f
		JOIN record_packages p ON p.id = f.package_id
		JOIN repositories r ON r.id = p.repo_id
		WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
		UNION ALL
		SELECT w.sha256 AS sha256, w.size_bytes AS size_bytes
		FROM work_item_attachments w JOIN repositories r ON r.id = w.repo_id
		WHERE r.project_id = ? AND r.is_config_repo = 0 AND r.deleted_at IS NULL
	) GROUP BY sha256 ORDER BY sha256 ASC`
	rows, err := q.QueryContext(ctx, durableQuery, projectID, projectID, projectID, projectID, projectID, projectID, projectID)
	if err != nil {
		return state, fmt.Errorf("load project durable storage references: %w", err)
	}
	for rows.Next() {
		var sha string
		var size int64
		if err := rows.Scan(&sha, &size); err != nil {
			rows.Close()
			return state, fmt.Errorf("scan project durable storage reference: %w", err)
		}
		state.Durable[sha] = size
		state.UsedBytes += size
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return state, fmt.Errorf("iterate project durable storage references: %w", err)
	}
	rows.Close()

	reservationRows, err := q.QueryContext(ctx,
		`SELECT sha256, size_bytes, expires_at FROM storage_quota_reservations WHERE project_id = ? ORDER BY sha256 ASC`, projectID,
	)
	if err != nil {
		return state, fmt.Errorf("load project quota reservations: %w", err)
	}
	for reservationRows.Next() {
		var sha, expiresAt string
		var size int64
		if err := reservationRows.Scan(&sha, &size, &expiresAt); err != nil {
			reservationRows.Close()
			return state, fmt.Errorf("scan project quota reservation: %w", err)
		}
		if _, durable := state.Durable[sha]; durable {
			continue
		}
		expires, err := time.Parse(time.RFC3339Nano, expiresAt)
		if err != nil || !expires.After(now) {
			continue
		}
		if existing, ok := state.Reserved[sha]; !ok || size > existing {
			if !ok {
				state.ReservedBytes += size
			} else {
				state.ReservedBytes += size - existing
			}
			state.Reserved[sha] = size
		}
	}
	if err := reservationRows.Err(); err != nil {
		reservationRows.Close()
		return state, fmt.Errorf("iterate project quota reservations: %w", err)
	}
	reservationRows.Close()
	return state, nil
}

func normalizeQuotaObjects(objects []QuotaObject) ([]QuotaObject, error) {
	bySHA := map[string]int64{}
	for _, object := range objects {
		if err := model.ValidateSHA256(object.SHA256); err != nil {
			return nil, err
		}
		if object.SizeBytes < 0 {
			return nil, model.NewError("invalid_request", "object size_bytes must not be negative")
		}
		if existing, ok := bySHA[object.SHA256]; !ok || object.SizeBytes > existing {
			bySHA[object.SHA256] = object.SizeBytes
		}
	}
	shas := make([]string, 0, len(bySHA))
	for sha := range bySHA {
		shas = append(shas, sha)
	}
	sortStrings(shas)
	out := make([]QuotaObject, 0, len(shas))
	for _, sha := range shas {
		out = append(out, QuotaObject{SHA256: sha, SizeBytes: bySHA[sha]})
	}
	return out, nil
}

func sortStrings(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && values[j] < values[j-1]; j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

func quotaCheckInfo(state projectQuotaState, objects []QuotaObject, projectID, repoID int64, operation string) (quotaExceededInfo, bool) {
	if state.Quota == nil {
		return quotaExceededInfo{}, false
	}
	requestedBytes := int64(0)
	additional := int64(0)
	additionalObjects := []QuotaObject{}
	for _, object := range objects {
		if _, durable := state.Durable[object.SHA256]; durable {
			continue
		}
		requestedBytes += object.SizeBytes
		if _, reserved := state.Reserved[object.SHA256]; reserved {
			continue
		}
		additional += object.SizeBytes
		additionalObjects = append(additionalObjects, object)
	}
	projected := state.UsedBytes + state.ReservedBytes + additional
	if projected <= *state.Quota {
		return quotaExceededInfo{}, false
	}
	return quotaExceededInfo{
		ProjectID: projectID, RepoID: repoID, LimitBytes: *state.Quota,
		UsedBytes: state.UsedBytes, ReservedBytes: state.ReservedBytes,
		RequestedBytes: requestedBytes, Additional: additional, ProjectedBytes: projected,
		Objects: additionalObjects, Operation: operation,
	}, true
}

func (s *Store) recordQuotaRejection(ctx context.Context, info quotaExceededInfo, actorID int64, actorCredential string, origin audit.Origin, ipAddress string, now time.Time) {
	if origin == "" {
		origin = audit.OriginAPI
	}
	metadata := info.details()
	metadata["operation"] = info.Operation
	_ = s.RecordAuditEvent(ctx, audit.Event{
		Action:          "project.quota_rejected",
		ActorID:         optionalActorID(actorID),
		ActorCredential: actorCredential,
		ScopeType:       audit.ScopeProject,
		ScopeID:         audit.Ptr(info.ProjectID),
		Origin:          origin,
		IPAddress:       ipAddress,
		Metadata:        metadata,
		CreatedAt:       now,
	})
}

// ReserveProjectQuota atomically reserves quota for newly referenced object
// digests. Unlimited projects and config repositories are exempt. Rejections
// record project.quota_rejected audit evidence and return quota_exceeded.
func (s *Store) ReserveProjectQuota(ctx context.Context, params ReserveProjectQuotaParams) error {
	if params.ProjectID <= 0 || params.RepoID <= 0 {
		return model.NewError("invalid_request", "project id and repository id are required")
	}
	switch params.OwnerKind {
	case "upload", "artifact", "checkin", "fork", "restore", "attachment":
	default:
		return model.NewError("invalid_request", "invalid quota reservation owner_kind")
	}
	if strings.TrimSpace(params.OwnerKey) == "" {
		return model.NewError("invalid_request", "quota reservation owner_key is required")
	}
	objects, err := normalizeQuotaObjects(params.Objects)
	if err != nil {
		return err
	}
	if len(objects) == 0 {
		return nil
	}
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	ttl := params.TTL
	if ttl <= 0 {
		ttl = defaultQuotaReservationTTL
	}
	operation := params.Operation
	if operation == "" {
		operation = params.OwnerKind
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin quota reservation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var repoProjectID int64
	var isConfigRepo int
	if err := tx.QueryRowContext(ctx, `SELECT project_id, is_config_repo FROM repositories WHERE id = ? AND deleted_at IS NULL`, params.RepoID).
		Scan(&repoProjectID, &isConfigRepo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		return fmt.Errorf("load repository for quota: %w", err)
	}
	if repoProjectID != params.ProjectID {
		return model.NewError("invalid_request", "repository does not belong to project")
	}
	if isConfigRepo != 0 {
		return nil
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM storage_quota_reservations WHERE project_id = ? AND expires_at <= ?`,
		params.ProjectID, formatTimestamp(now),
	); err != nil {
		return fmt.Errorf("cleanup expired quota reservations: %w", err)
	}
	state, err := quotaStateWithQuerier(ctx, tx, params.ProjectID, now)
	if err != nil {
		return err
	}
	if state.Quota == nil {
		return nil
	}
	info, exceeded := quotaCheckInfo(state, objects, params.ProjectID, params.RepoID, operation)
	if exceeded {
		_ = tx.Rollback()
		s.recordQuotaRejection(ctx, info, params.ActorID, params.ActorCredential, params.Origin, params.IPAddress, now)
		return info.err()
	}
	createdAt := formatTimestamp(now)
	expiresAt := formatTimestamp(now.Add(ttl))
	for _, object := range objects {
		if _, durable := state.Durable[object.SHA256]; durable {
			continue
		}
		if _, reserved := state.Reserved[object.SHA256]; reserved {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO storage_quota_reservations (project_id, repo_id, sha256, size_bytes, owner_kind, owner_key, expires_at, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			params.ProjectID, params.RepoID, object.SHA256, object.SizeBytes, params.OwnerKind, params.OwnerKey, expiresAt, createdAt,
		); err != nil {
			if isUniqueConstraint(err) {
				return model.ErrQuotaExceeded
			}
			return fmt.Errorf("insert quota reservation: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit quota reservation: %w", err)
	}
	return nil
}

// CheckProjectStorageQuota checks quota without inserting reservations. It is
// the shared hook for storage-creating operations such as hard fork/restore.
func (s *Store) CheckProjectStorageQuota(ctx context.Context, params CheckProjectQuotaParams) error {
	if params.ProjectID <= 0 || params.RepoID <= 0 {
		return model.NewError("invalid_request", "project id and repository id are required")
	}
	objects, err := normalizeQuotaObjects(params.Objects)
	if err != nil {
		return err
	}
	if len(objects) == 0 {
		return nil
	}
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var isConfigRepo int
	if err := s.db.QueryRowContext(ctx, `SELECT is_config_repo FROM repositories WHERE id = ? AND deleted_at IS NULL`, params.RepoID).Scan(&isConfigRepo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		return fmt.Errorf("load repository for quota check: %w", err)
	}
	if isConfigRepo != 0 {
		return nil
	}
	state, err := quotaStateWithQuerier(ctx, s.db, params.ProjectID, now)
	if err != nil {
		return err
	}
	operation := params.Operation
	if operation == "" {
		operation = "check"
	}
	info, exceeded := quotaCheckInfo(state, objects, params.ProjectID, params.RepoID, operation)
	if !exceeded {
		return nil
	}
	s.recordQuotaRejection(ctx, info, params.ActorID, params.ActorCredential, params.Origin, params.IPAddress, now)
	return info.err()
}

// ReleaseProjectQuotaReservations removes reservations owned by ownerKey.
func (s *Store) ReleaseProjectQuotaReservations(ctx context.Context, projectID int64, ownerKey string) error {
	if projectID <= 0 || strings.TrimSpace(ownerKey) == "" {
		return nil
	}
	if _, err := s.db.ExecContext(ctx,
		`DELETE FROM storage_quota_reservations WHERE project_id = ? AND owner_key = ?`,
		projectID, ownerKey,
	); err != nil {
		return fmt.Errorf("release quota reservations: %w", err)
	}
	return nil
}

// DeleteExpiredQuotaReservations removes expired reservation rows and returns
// the deleted count.
func (s *Store) DeleteExpiredQuotaReservations(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM storage_quota_reservations WHERE expires_at <= ?`, formatTimestamp(now),
	)
	if err != nil {
		return 0, fmt.Errorf("delete expired quota reservations: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, err
	}
	return affected, nil
}

// GetProjectStorageUsage returns authoritative project storage accounting.
func (s *Store) GetProjectStorageUsage(ctx context.Context, projectID int64, now time.Time) (model.ProjectStorageUsage, error) {
	if projectID <= 0 {
		return model.ProjectStorageUsage{}, model.ErrNotFound
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	state, err := quotaStateWithQuerier(ctx, s.db, projectID, now)
	if err != nil {
		return model.ProjectStorageUsage{}, err
	}
	usage := model.ProjectStorageUsage{
		ProjectID: projectID, StorageQuotaBytes: state.Quota,
		UsedBytes: state.UsedBytes, ReservedBytes: state.ReservedBytes,
	}
	if state.Quota != nil {
		remaining := *state.Quota - state.UsedBytes - state.ReservedBytes
		usage.RemainingBytes = &remaining
	}
	return usage, nil
}

// UpdateProjectStorageQuota updates project storage_quota_bytes and records
// project.quota_updated audit evidence.
func (s *Store) UpdateProjectStorageQuota(ctx context.Context, params UpdateProjectStorageQuotaParams) (model.Project, error) {
	if params.ProjectID <= 0 {
		return model.Project{}, model.ErrNotFound
	}
	if params.StorageQuotaBytes != nil && *params.StorageQuotaBytes < 0 {
		return model.Project{}, model.NewError("invalid_request", "storage_quota_bytes must be null or non-negative")
	}
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Project{}, fmt.Errorf("begin quota update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	projectRow := tx.QueryRowContext(ctx, `SELECT `+projectColumns+` FROM projects WHERE id = ?`, params.ProjectID)
	project, err := scanProject(projectRow)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Project{}, model.ErrNotFound
		}
		return model.Project{}, fmt.Errorf("load project for quota update: %w", err)
	}
	if project.DeletedAt != nil {
		return model.Project{}, model.ErrNotFound
	}
	if project.ArchivedAt != nil {
		return model.Project{}, model.ErrProjectArchived
	}
	var oldQuota sql.NullInt64
	if project.StorageQuotaBytes != nil {
		oldQuota = sql.NullInt64{Int64: *project.StorageQuotaBytes, Valid: true}
	}
	var quotaArg any
	if params.StorageQuotaBytes != nil {
		quotaArg = *params.StorageQuotaBytes
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET storage_quota_bytes = ?, last_change_at = ? WHERE id = ?`, quotaArg, formatTimestamp(now), params.ProjectID); err != nil {
		return model.Project{}, fmt.Errorf("update project quota: %w", err)
	}
	usedBytes := int64(0)
	if usage, usageErr := quotaStateWithQuerier(ctx, tx, params.ProjectID, now); usageErr == nil {
		usedBytes = usage.UsedBytes
	}
	oldAny := any(nil)
	if oldQuota.Valid {
		oldAny = oldQuota.Int64
	}
	newAny := any(nil)
	if params.StorageQuotaBytes != nil {
		newAny = *params.StorageQuotaBytes
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "project.quota_updated",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeProject,
		ScopeID:   audit.Ptr(params.ProjectID),
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"oldStorageQuotaBytes": oldAny,
			"newStorageQuotaBytes": newAny,
			"usedBytes":            usedBytes,
		},
		CreatedAt: now,
	}); err != nil {
		return model.Project{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Project{}, fmt.Errorf("commit quota update: %w", err)
	}
	project.StorageQuotaBytes = params.StorageQuotaBytes
	project.LastChangeAt = formatTimestamp(now)
	return project, nil
}

func quotaObjectsForCompletion(params CompleteJobParams) []QuotaObject {
	objects := make([]QuotaObject, 0, len(params.Artifacts)+4)
	for _, artifact := range params.Artifacts {
		objects = append(objects, QuotaObject{SHA256: artifact.SHA256, SizeBytes: artifact.SizeBytes})
	}
	if params.RecordPackage != nil {
		pkg := params.RecordPackage
		if pkg.ManifestSHA256 != "" {
			objects = append(objects, QuotaObject{SHA256: pkg.ManifestSHA256, SizeBytes: int64(len(pkg.ManifestJSON))})
		}
		for _, record := range pkg.Records {
			if record.PayloadSHA256 != "" {
				objects = append(objects, QuotaObject{SHA256: record.PayloadSHA256, SizeBytes: int64(len(record.PayloadJSON))})
			}
		}
		for _, raw := range pkg.RawEvidence {
			objects = append(objects, QuotaObject{SHA256: raw.SHA256, SizeBytes: raw.SizeBytes})
		}
		for _, artifactFile := range pkg.ArtifactFiles {
			objects = append(objects, QuotaObject{SHA256: artifactFile.SHA256, SizeBytes: artifactFile.SizeBytes})
		}
	}
	return objects
}

func (s *Store) quotaTxCheck(
	ctx context.Context,
	tx *sql.Tx,
	repoID int64,
	objects []QuotaObject,
	operation string,
	actorID int64,
	actorCredential string,
	origin audit.Origin,
	ipAddress string,
	now time.Time,
) (int64, *quotaExceededInfo, error) {
	var projectID int64
	var isConfigRepo int
	if err := tx.QueryRowContext(ctx, `SELECT project_id, is_config_repo FROM repositories WHERE id = ? AND deleted_at IS NULL`, repoID).
		Scan(&projectID, &isConfigRepo); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil, model.ErrNotFound
		}
		return 0, nil, fmt.Errorf("load repository for quota: %w", err)
	}
	if isConfigRepo != 0 || len(objects) == 0 {
		return projectID, nil, nil
	}
	normalized, err := normalizeQuotaObjects(objects)
	if err != nil {
		return projectID, nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM storage_quota_reservations WHERE project_id = ? AND expires_at <= ?`,
		projectID, formatTimestamp(now),
	); err != nil {
		return projectID, nil, fmt.Errorf("cleanup expired quota reservations: %w", err)
	}
	state, err := quotaStateWithQuerier(ctx, tx, projectID, now)
	if err != nil {
		return projectID, nil, err
	}
	info, exceeded := quotaCheckInfo(state, normalized, projectID, repoID, operation)
	if !exceeded {
		return projectID, nil, nil
	}
	info.Objects = normalized
	return projectID, &info, nil
}

func releaseQuotaReservationsForObjectsTx(ctx context.Context, tx *sql.Tx, projectID int64, objects []QuotaObject) error {
	if projectID <= 0 || len(objects) == 0 {
		return nil
	}
	seen := map[string]struct{}{}
	for _, object := range objects {
		if object.SHA256 == "" {
			continue
		}
		if _, ok := seen[object.SHA256]; ok {
			continue
		}
		seen[object.SHA256] = struct{}{}
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM storage_quota_reservations WHERE project_id = ? AND sha256 = ?`,
			projectID, object.SHA256,
		); err != nil {
			return fmt.Errorf("release quota reservations: %w", err)
		}
	}
	return nil
}
