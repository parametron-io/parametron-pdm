package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

func recordRunnerHeartbeatTx(ctx context.Context, tx *sql.Tx, runner model.Runner, now time.Time, origin audit.Origin, ipAddress, actorCredential string) error {
	nowText := formatTimestamp(now)
	if _, err := tx.ExecContext(ctx,
		`UPDATE runners SET status = 'online', state = 'online', last_heartbeat_at = ?,
		        state_changed_at = CASE WHEN state != 'online' THEN ? ELSE state_changed_at END
		 WHERE id = ?`, nowText, nowText, runner.ID,
	); err != nil {
		return fmt.Errorf("update runner heartbeat: %w", err)
	}
	if runner.Status != "" && runner.Status != model.RunnerStatusOnline {
		if err := audit.Record(ctx, tx, audit.Event{
			Action:          "runner.online",
			ScopeType:       audit.ScopeSystem,
			Origin:          normalizeOrigin(origin),
			IPAddress:       ipAddress,
			ActorCredential: actorCredential,
			Metadata: map[string]any{
				"runnerId": runner.ID, "name": runner.Name,
				"previousState": runner.Status, "state": model.RunnerStatusOnline,
			},
			CreatedAt: now,
		}); err != nil {
			return err
		}
	}
	return nil
}

// UpdateRunnerHeartbeat records an authenticated per-runner heartbeat and
// transitions stale/offline runners back online with audit evidence.
func (s *Store) UpdateRunnerHeartbeat(ctx context.Context, runnerID int64, now time.Time, origin audit.Origin, ipAddress, actorCredential string) (model.Runner, error) {
	return s.UpdateRunnerHeartbeatWithCheck(ctx, runnerID, nil, now, origin, ipAddress, actorCredential)
}

// UpdateRunnerHeartbeatWithCheck records an authenticated per-runner heartbeat,
// optionally updates its self-check report (clearing check_requested on
// passed/failed), and transitions stale/offline runners back online.
func (s *Store) UpdateRunnerHeartbeatWithCheck(ctx context.Context, runnerID int64, check *model.RunnerCheck, now time.Time, origin audit.Origin, ipAddress, actorCredential string) (model.Runner, error) {
	if err := model.ValidateRunnerCheck(check); err != nil {
		return model.Runner{}, err
	}
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Runner{}, fmt.Errorf("begin runner heartbeat transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	runner, err := getRunnerTx(ctx, tx, runnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if runner.Status == model.RunnerStatusRevoked {
		return model.Runner{}, model.ErrRunnerRevoked
	}
	if err := recordRunnerHeartbeatTx(ctx, tx, runner, now, origin, ipAddress, actorCredential); err != nil {
		return model.Runner{}, err
	}
	if check != nil {
		if err := updateRunnerCheckTx(ctx, tx, runnerID, check); err != nil {
			return model.Runner{}, err
		}
	}
	updated, err := getRunnerTx(ctx, tx, runnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Runner{}, fmt.Errorf("commit runner heartbeat: %w", err)
	}
	return updated, nil
}

const runnerCredentialColumns = `id, runner_id, label, token_prefix, created_at, expires_at, revoked_at, last_used_at`

func scanRunnerCredential(row scanner) (model.RunnerCredential, error) {
	var credential model.RunnerCredential
	var expiresAt, revokedAt, lastUsedAt sql.NullString
	if err := row.Scan(&credential.ID, &credential.RunnerID, &credential.Label, &credential.Prefix,
		&credential.CreatedAt, &expiresAt, &revokedAt, &lastUsedAt); err != nil {
		return model.RunnerCredential{}, err
	}
	if expiresAt.Valid {
		value := expiresAt.String
		credential.ExpiresAt = &value
	}
	if revokedAt.Valid {
		value := revokedAt.String
		credential.RevokedAt = &value
	}
	if lastUsedAt.Valid {
		value := lastUsedAt.String
		credential.LastUsedAt = &value
	}
	return credential, nil
}

// ResolveRunnerCredential resolves an active, unexpired per-runner credential
// hash to its runner metadata and credential.
func (s *Store) ResolveRunnerCredential(ctx context.Context, tokenHash string, now time.Time) (model.Runner, model.RunnerCredential, error) {
	if strings.TrimSpace(tokenHash) == "" {
		return model.Runner{}, model.RunnerCredential{}, model.ErrNotFound
	}
	if now.IsZero() {
		now = timeNow()
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+runnerCredentialColumns+` FROM runner_credentials WHERE token_hash = ?`, tokenHash)
	credential, err := scanRunnerCredential(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Runner{}, model.RunnerCredential{}, model.ErrNotFound
		}
		return model.Runner{}, model.RunnerCredential{}, fmt.Errorf("load runner credential: %w", err)
	}
	if credential.RevokedAt != nil {
		return model.Runner{}, model.RunnerCredential{}, model.ErrNotFound
	}
	if credential.ExpiresAt != nil {
		expires, parseErr := time.Parse(time.RFC3339Nano, *credential.ExpiresAt)
		if parseErr != nil || !expires.After(now) {
			return model.Runner{}, model.RunnerCredential{}, model.ErrNotFound
		}
	}
	runner, err := s.GetRunner(ctx, credential.RunnerID)
	if err != nil {
		return model.Runner{}, model.RunnerCredential{}, err
	}
	if runner.Status == model.RunnerStatusRevoked || runner.RevokedAt != nil {
		return model.Runner{}, model.RunnerCredential{}, model.ErrNotFound
	}
	nowText := formatTimestamp(now)
	if _, err := s.db.ExecContext(ctx, `UPDATE runner_credentials SET last_used_at = ? WHERE id = ?`, nowText, credential.ID); err != nil {
		return model.Runner{}, model.RunnerCredential{}, fmt.Errorf("update runner credential last used: %w", err)
	}
	credential.LastUsedAt = &nowText
	return runner, credential, nil
}

// ListRunnerCredentials lists runner credential metadata in ascending id order.
func (s *Store) ListRunnerCredentials(ctx context.Context, runnerID int64) ([]model.RunnerCredential, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runnerCredentialColumns+` FROM runner_credentials WHERE runner_id = ? ORDER BY id ASC`, runnerID)
	if err != nil {
		return nil, fmt.Errorf("list runner credentials: %w", err)
	}
	defer rows.Close()
	credentials := make([]model.RunnerCredential, 0)
	for rows.Next() {
		credential, err := scanRunnerCredential(rows)
		if err != nil {
			return nil, fmt.Errorf("scan runner credential: %w", err)
		}
		credentials = append(credentials, credential)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate runner credentials: %w", err)
	}
	return credentials, nil
}

// CreateRunnerCredentialParams carries one credential issue/rotation input.
type CreateRunnerCredentialParams struct {
	RunnerID       int64
	TokenHash      string
	Prefix         string
	Label          string
	RevokeExisting bool
	AuditAction    string
	ActorID        int64
	Origin         audit.Origin
	IPAddress      string
	Now            time.Time
}

// CreateRunnerCredential inserts a hashed per-runner credential and optionally
// revokes all active credentials for that runner in one transaction.
func (s *Store) CreateRunnerCredential(ctx context.Context, params CreateRunnerCredentialParams) (model.RunnerCredential, error) {
	if params.RunnerID <= 0 || strings.TrimSpace(params.TokenHash) == "" || strings.TrimSpace(params.Prefix) == "" {
		return model.RunnerCredential{}, model.NewError("invalid_request", "runner id, token hash, and prefix are required")
	}
	if now := params.Now; now.IsZero() {
		params.Now = timeNow()
	}
	if params.Origin == "" {
		params.Origin = audit.OriginAPI
	}
	if strings.TrimSpace(params.AuditAction) == "" {
		params.AuditAction = "runner.credential_issued"
	}
	now := params.Now
	timestamp := formatTimestamp(now)
	label := strings.TrimSpace(params.Label)
	if len(label) > 128 || strings.ContainsAny(label, "\r\n\x00") {
		return model.RunnerCredential{}, model.NewError("invalid_request", "runner credential label is invalid")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.RunnerCredential{}, fmt.Errorf("begin runner credential transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	runner, err := getRunnerTx(ctx, tx, params.RunnerID)
	if err != nil {
		return model.RunnerCredential{}, err
	}
	if runner.Status == model.RunnerStatusRevoked || runner.RevokedAt != nil {
		return model.RunnerCredential{}, model.ErrRunnerRevoked
	}
	revokedCount := int64(0)
	if params.RevokeExisting {
		result, err := tx.ExecContext(ctx,
			`UPDATE runner_credentials SET revoked_at = ? WHERE runner_id = ? AND revoked_at IS NULL`, timestamp, params.RunnerID)
		if err != nil {
			return model.RunnerCredential{}, fmt.Errorf("revoke active runner credentials: %w", err)
		}
		revokedCount, _ = result.RowsAffected()
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO runner_credentials (runner_id, token_hash, token_prefix, label, created_at)
		 VALUES (?, ?, ?, ?, ?)`, params.RunnerID, params.TokenHash, params.Prefix, label, timestamp)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.RunnerCredential{}, model.NewError("conflict", "runner credential token collision")
		}
		return model.RunnerCredential{}, fmt.Errorf("insert runner credential: %w", err)
	}
	credentialID, err := result.LastInsertId()
	if err != nil {
		return model.RunnerCredential{}, fmt.Errorf("resolve runner credential id: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    params.AuditAction,
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeSystem,
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"runnerId": params.RunnerID, "name": runner.Name, "credentialId": credentialID, "prefix": params.Prefix,
			"label": label, "revokedExisting": revokedCount,
		},
		CreatedAt: now,
	}); err != nil {
		return model.RunnerCredential{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.RunnerCredential{}, fmt.Errorf("commit runner credential: %w", err)
	}
	return model.RunnerCredential{
		ID: credentialID, RunnerID: params.RunnerID, Label: label, Prefix: params.Prefix, CreatedAt: timestamp,
	}, nil
}

// RevokeRunnerCredentials revokes all active credentials for one runner.
func (s *Store) RevokeRunnerCredentials(ctx context.Context, runnerID, actorID int64, origin audit.Origin, ipAddress string, now time.Time) (int, error) {
	if runnerID <= 0 {
		return 0, model.ErrNotFound
	}
	if now.IsZero() {
		now = timeNow()
	}
	timestamp := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin runner credential revocation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	runner, err := getRunnerTx(ctx, tx, runnerID)
	if err != nil {
		return 0, err
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE runner_credentials SET revoked_at = ? WHERE runner_id = ? AND revoked_at IS NULL`, timestamp, runnerID)
	if err != nil {
		return 0, fmt.Errorf("revoke runner credentials: %w", err)
	}
	count, _ := result.RowsAffected()
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "runner.credential_revoked",
		ActorID:   optionalActorID(actorID),
		ScopeType: audit.ScopeSystem,
		Origin:    normalizeOrigin(origin),
		IPAddress: ipAddress,
		Metadata:  map[string]any{"runnerId": runnerID, "name": runner.Name, "revokedCount": count},
		CreatedAt: now,
	}); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit runner credential revocation: %w", err)
	}
	return int(count), nil
}

// RevokeRunner marks a runner revoked, clears its legacy shared-token hash, and
// revokes all active per-runner credentials.
func (s *Store) RevokeRunner(ctx context.Context, runnerID, actorID int64, origin audit.Origin, ipAddress string, now time.Time) (model.Runner, error) {
	if runnerID <= 0 {
		return model.Runner{}, model.ErrNotFound
	}
	if now.IsZero() {
		now = timeNow()
	}
	timestamp := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Runner{}, fmt.Errorf("begin runner revocation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	runner, err := getRunnerTx(ctx, tx, runnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if runner.Status == model.RunnerStatusRevoked {
		return runner, nil
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE runner_credentials SET revoked_at = ? WHERE runner_id = ? AND revoked_at IS NULL`, timestamp, runnerID)
	if err != nil {
		return model.Runner{}, fmt.Errorf("revoke credentials on runner revocation: %w", err)
	}
	revokedCredentials, _ := result.RowsAffected()
	if _, err := tx.ExecContext(ctx,
		`UPDATE runners SET status = 'offline', state = 'revoked', revoked_at = ?, state_changed_at = ?, token_hash = '', join_key_hash = '', join_token_hash = '' WHERE id = ?`,
		timestamp, timestamp, runnerID); err != nil {
		return model.Runner{}, fmt.Errorf("mark runner revoked: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "runner.revoked",
		ActorID:   optionalActorID(actorID),
		ScopeType: audit.ScopeSystem,
		Origin:    normalizeOrigin(origin),
		IPAddress: ipAddress,
		Metadata: map[string]any{
			"runnerId": runner.ID, "name": runner.Name,
			"previousState": runner.Status, "state": model.RunnerStatusRevoked,
			"revokedCredentials": revokedCredentials,
		},
		CreatedAt: now,
	}); err != nil {
		return model.Runner{}, err
	}
	updated, err := getRunnerTx(ctx, tx, runnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Runner{}, fmt.Errorf("commit runner revocation: %w", err)
	}
	return updated, nil
}

// ListRunners returns bounded runners in deterministic ascending id order.
func (s *Store) ListRunners(ctx context.Context, limit, offset int) ([]model.Runner, int, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM runners WHERE state != 'revoked'`).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count runners: %w", err)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+runnerColumns+` FROM runners WHERE state != 'revoked' ORDER BY id ASC LIMIT ? OFFSET ?`, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("list runners: %w", err)
	}
	defer rows.Close()
	runners := make([]model.Runner, 0)
	for rows.Next() {
		runner, err := scanRunner(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan runner: %w", err)
		}
		runners = append(runners, runner)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate runners: %w", err)
	}
	return runners, total, nil
}

// CreateRunnerEnrollment creates a new runner in offline state for strict-mode
// admin enrollment. Name conflicts return ErrRunnerExists.
func (s *Store) CreateRunnerEnrollment(ctx context.Context, params RegisterRunnerParams) (model.Runner, error) {
	if err := model.ValidateRunnerName(params.Name); err != nil {
		return model.Runner{}, err
	}
	if strings.TrimSpace(params.OS) == "" || strings.TrimSpace(params.EngineVersion) == "" {
		return model.Runner{}, model.NewError("invalid_request", "runner os and engine_version are required")
	}
	if params.LicenseSlots < 1 {
		return model.Runner{}, model.NewError("invalid_request", "license_slots must be at least 1")
	}
	adapters := normalizeAdapterList(params.Adapters)
	adaptersJSON, err := json.Marshal(adapters)
	if err != nil {
		return model.Runner{}, err
	}
	capabilities := normalizeAdapterList(params.Capabilities)
	if len(capabilities) == 0 {
		capabilities = []string{"engine"}
	}
	capabilitiesJSON, err := json.Marshal(capabilities)
	if err != nil {
		return model.Runner{}, err
	}
	licenseSlotsJSON, err := json.Marshal(map[string]int{"limit": params.LicenseSlots})
	if err != nil {
		return model.Runner{}, err
	}
	if params.Now.IsZero() {
		params.Now = timeNow()
	}
	timestamp := formatTimestamp(params.Now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Runner{}, fmt.Errorf("begin runner enrollment transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if params.ProjectID != nil {
		exists, err := slugExists(ctx, tx, `SELECT 1 FROM projects WHERE id = ?`, *params.ProjectID)
		if err != nil {
			return model.Runner{}, fmt.Errorf("check runner project scope: %w", err)
		}
		if !exists {
			return model.Runner{}, model.ErrNotFound
		}
	}
	var projectArg any
	if params.ProjectID != nil {
		projectArg = *params.ProjectID
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO runners (project_id, name, token_hash, os, engine_version, adapters_json, capabilities_json, license_slots_json,
		                     status, state, last_heartbeat_at, state_changed_at, created_at)
		 VALUES (?, ?, '', ?, ?, ?, ?, ?, 'offline', 'offline', NULL, ?, ?)`,
		projectArg, params.Name, params.OS, params.EngineVersion,
		string(adaptersJSON), string(capabilitiesJSON), string(licenseSlotsJSON), timestamp, timestamp)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.Runner{}, model.ErrRunnerExists
		}
		return model.Runner{}, fmt.Errorf("insert runner enrollment: %w", err)
	}
	runnerID, err := result.LastInsertId()
	if err != nil {
		return model.Runner{}, fmt.Errorf("resolve runner enrollment id: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "runner.registered",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeSystem,
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"runnerId": runnerID, "name": params.Name, "engineVersion": params.EngineVersion,
			"adapters": adapters, "capabilities": capabilities, "licenseSlots": params.LicenseSlots,
			"enrolled": true,
		},
		CreatedAt: params.Now,
	}); err != nil {
		return model.Runner{}, err
	}
	runner, err := getRunnerTx(ctx, tx, runnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Runner{}, fmt.Errorf("commit runner enrollment: %w", err)
	}
	return runner, nil
}

// RunnerStateTransition describes one stale/offline/online transition.
type RunnerStateTransition struct {
	RunnerID      int64
	Name          string
	PreviousState string
	NewState      string
}

// ReconcileRunnerParams controls deterministic runner state reconciliation.
type ReconcileRunnerParams struct {
	Now          time.Time
	StaleAfter   time.Duration
	OfflineAfter time.Duration
}

// ReconcileRunnerStates transitions runner states based on heartbeat age and
// records runner.stale/runner.offline/runner.online audit events.
func (s *Store) ReconcileRunnerStates(ctx context.Context, params ReconcileRunnerParams) ([]RunnerStateTransition, error) {
	if params.Now.IsZero() {
		params.Now = timeNow()
	}
	if params.StaleAfter <= 0 {
		params.StaleAfter = 90 * time.Second
	}
	if params.OfflineAfter <= 0 {
		params.OfflineAfter = 5 * time.Minute
	}
	if params.OfflineAfter < params.StaleAfter {
		params.OfflineAfter = params.StaleAfter
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin runner reconciliation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	rows, err := tx.QueryContext(ctx,
		`SELECT id, name, state, last_heartbeat_at FROM runners
		 WHERE state != 'revoked' AND last_heartbeat_at IS NOT NULL AND last_heartbeat_at != ''
		 ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("load runners for reconciliation: %w", err)
	}
	type rowState struct {
		id       int64
		name     string
		state    string
		lastSeen time.Time
	}
	runnerRows := make([]rowState, 0)
	for rows.Next() {
		var id int64
		var name, state, lastSeenRaw string
		if err := rows.Scan(&id, &name, &state, &lastSeenRaw); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan runner reconciliation row: %w", err)
		}
		lastSeen, parseErr := time.Parse(time.RFC3339Nano, lastSeenRaw)
		if parseErr != nil {
			rows.Close()
			return nil, fmt.Errorf("parse runner heartbeat timestamp: %w", parseErr)
		}
		runnerRows = append(runnerRows, rowState{id: id, name: name, state: state, lastSeen: lastSeen})
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("iterate runner reconciliation rows: %w", err)
	}
	rows.Close()
	transitions := make([]RunnerStateTransition, 0)
	nowText := formatTimestamp(params.Now)
	for _, row := range runnerRows {
		id := row.id
		age := params.Now.Sub(row.lastSeen)
		if age < 0 {
			age = 0
		}
		desired := model.RunnerStatusOnline
		if age >= params.OfflineAfter {
			desired = model.RunnerStatusOffline
		} else if age >= params.StaleAfter {
			desired = model.RunnerStatusStale
		}
		if desired == row.state {
			continue
		}
		legacyStatus := "online"
		if desired != model.RunnerStatusOnline {
			legacyStatus = "offline"
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE runners SET status = ?, state = ?, state_changed_at = ? WHERE id = ?`,
			legacyStatus, desired, nowText, id); err != nil {
			return nil, fmt.Errorf("update runner state: %w", err)
		}
		if err := audit.Record(ctx, tx, audit.Event{
			Action:    "runner." + desired,
			ScopeType: audit.ScopeSystem,
			Origin:    audit.OriginAPI,
			Metadata: map[string]any{
				"runnerId": id, "name": row.name, "previousState": row.state, "state": desired,
				"lastHeartbeatAt": row.lastSeen.UTC().Format(time.RFC3339Nano),
			},
			CreatedAt: params.Now,
		}); err != nil {
			return nil, err
		}
		transitions = append(transitions, RunnerStateTransition{RunnerID: id, Name: row.name, PreviousState: row.state, NewState: desired})
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit runner reconciliation: %w", err)
	}
	return transitions, nil
}
