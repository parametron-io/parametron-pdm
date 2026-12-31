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

func updateRunnerOptionalMetadataTx(ctx context.Context, tx *sql.Tx, runnerID int64, protocol *int, version, cadVersion string, check *model.RunnerCheck) error {
	if protocol != nil {
		if _, err := tx.ExecContext(ctx, `UPDATE runners SET protocol = ? WHERE id = ?`, *protocol, runnerID); err != nil {
			return fmt.Errorf("update runner protocol: %w", err)
		}
	}
	if strings.TrimSpace(version) != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE runners SET version = ? WHERE id = ?`, strings.TrimSpace(version), runnerID); err != nil {
			return fmt.Errorf("update runner version: %w", err)
		}
	}
	if strings.TrimSpace(cadVersion) != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE runners SET cad_version = ? WHERE id = ?`, strings.TrimSpace(cadVersion), runnerID); err != nil {
			return fmt.Errorf("update runner cad_version: %w", err)
		}
	}
	if check != nil {
		if err := updateRunnerCheckTx(ctx, tx, runnerID, check); err != nil {
			return err
		}
	}
	return nil
}

func updateRunnerCheckTx(ctx context.Context, tx *sql.Tx, runnerID int64, check *model.RunnerCheck) error {
	if check == nil {
		return nil
	}
	if err := model.ValidateRunnerCheck(check); err != nil {
		return err
	}
	clearRequested := check.Status == model.RunnerCheckPassed || check.Status == model.RunnerCheckFailed
	if clearRequested {
		_, err := tx.ExecContext(ctx,
			`UPDATE runners SET check_status = ?, check_code = ?, check_detail = ?, check_requested = 0 WHERE id = ?`,
			check.Status, check.Code, check.Detail, runnerID)
		if err != nil {
			return fmt.Errorf("update runner check result: %w", err)
		}
		return nil
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE runners SET check_status = ?, check_code = ?, check_detail = ? WHERE id = ?`,
		check.Status, check.Code, check.Detail, runnerID)
	if err != nil {
		return fmt.Errorf("update runner check status: %w", err)
	}
	return nil
}

// CreateRunnerJoinKeyParams creates a new runner waiting to join with a
// hashed one-time join key.
type CreateRunnerJoinKeyParams struct {
	Name        string
	ProjectID   *int64
	JoinKeyHash string
	ExpiresAt   time.Time
	ActorID     int64
	Origin      audit.Origin
	IPAddress   string
	Now         time.Time
}

// CreateRunnerJoinKey inserts a new runner in offline/waiting state bound to a
// hashed one-time join key.
func (s *Store) CreateRunnerJoinKey(ctx context.Context, params CreateRunnerJoinKeyParams) (model.Runner, error) {
	if err := model.ValidateRunnerName(params.Name); err != nil {
		return model.Runner{}, err
	}
	if strings.TrimSpace(params.JoinKeyHash) == "" {
		return model.Runner{}, model.NewError("invalid_request", "join key hash is required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	nowText := formatTimestamp(now)
	expiresText := formatTimestamp(params.ExpiresAt.UTC())

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Runner{}, fmt.Errorf("begin create runner join key: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var projectArg any
	if params.ProjectID != nil {
		exists, err := slugExists(ctx, tx, `SELECT 1 FROM projects WHERE id = ?`, *params.ProjectID)
		if err != nil {
			return model.Runner{}, fmt.Errorf("check runner project scope: %w", err)
		}
		if !exists {
			return model.Runner{}, model.ErrNotFound
		}
		projectArg = *params.ProjectID
	}

	result, err := tx.ExecContext(ctx,
		`INSERT INTO runners (
			project_id, name, token_hash, os, engine_version, adapters_json,
			capabilities_json, license_slots_json, status, state,
			last_heartbeat_at, state_changed_at, created_at,
			join_key_hash, join_token_hash, join_expires_at, joined_at
		) VALUES (?, ?, '', '', '', '[]', '["engine"]', '{"limit":0}', 'offline', 'offline', NULL, ?, ?, ?, '', ?, NULL)`,
		projectArg, params.Name, nowText, nowText, params.JoinKeyHash, expiresText,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.Runner{}, model.ErrRunnerExists
		}
		return model.Runner{}, fmt.Errorf("insert runner with join key: %w", err)
	}
	runnerID, err := result.LastInsertId()
	if err != nil {
		return model.Runner{}, fmt.Errorf("resolve runner id: %w", err)
	}
	metadata := map[string]any{
		"runnerId":         runnerID,
		"name":             params.Name,
		"expiresAt":        expiresText,
		"replacedExisting": false,
	}
	if params.ProjectID != nil {
		metadata["projectId"] = *params.ProjectID
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "runner.join_key_created",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeSystem,
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata:  metadata,
		CreatedAt: now,
	}); err != nil {
		return model.Runner{}, err
	}
	runner, err := getRunnerTx(ctx, tx, runnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Runner{}, fmt.Errorf("commit create runner join key: %w", err)
	}
	return runner, nil
}

// ReplaceRunnerJoinKeyParams rotates an existing runner's join key and revokes
// all active credentials without revoking the runner itself.
type ReplaceRunnerJoinKeyParams struct {
	RunnerID    int64
	JoinKeyHash string
	ExpiresAt   time.Time
	ActorID     int64
	Origin      audit.Origin
	IPAddress   string
	Now         time.Time
}

// ReplaceRunnerJoinKey invalidates the old join key and every active credential
// of an existing non-revoked runner, marks it offline so any running job is
// recovered by RecoverStaleJobs, and installs the new hashed join key.
func (s *Store) ReplaceRunnerJoinKey(ctx context.Context, params ReplaceRunnerJoinKeyParams) (model.Runner, error) {
	if params.RunnerID <= 0 {
		return model.Runner{}, model.ErrNotFound
	}
	if strings.TrimSpace(params.JoinKeyHash) == "" {
		return model.Runner{}, model.NewError("invalid_request", "join key hash is required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	nowText := formatTimestamp(now)
	expiresText := formatTimestamp(params.ExpiresAt.UTC())

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Runner{}, fmt.Errorf("begin replace runner join key: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	runner, err := getRunnerTx(ctx, tx, params.RunnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if runner.Status == model.RunnerStatusRevoked || runner.RevokedAt != nil {
		return model.Runner{}, model.ErrRunnerRevoked
	}
	revokedResult, err := tx.ExecContext(ctx,
		`UPDATE runner_credentials SET revoked_at = ? WHERE runner_id = ? AND revoked_at IS NULL`,
		nowText, params.RunnerID,
	)
	if err != nil {
		return model.Runner{}, fmt.Errorf("revoke active credentials for join key reset: %w", err)
	}
	revokedCount, _ := revokedResult.RowsAffected()
	if _, err := tx.ExecContext(ctx,
		`UPDATE runners
		 SET token_hash = '', status = 'offline', state = 'offline', state_changed_at = ?,
		     last_heartbeat_at = NULL,
		     join_key_hash = ?, join_token_hash = '', join_expires_at = ?, joined_at = NULL,
		     check_status = '', check_code = '', check_detail = '', check_requested = 0
		 WHERE id = ?`,
		nowText, params.JoinKeyHash, expiresText, params.RunnerID,
	); err != nil {
		return model.Runner{}, fmt.Errorf("replace runner join key: %w", err)
	}
	metadata := map[string]any{
		"runnerId":           runner.ID,
		"name":               runner.Name,
		"expiresAt":          expiresText,
		"replacedExisting":   true,
		"revokedCredentials": revokedCount,
	}
	if runner.ProjectID != nil {
		metadata["projectId"] = *runner.ProjectID
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "runner.join_key_created",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeSystem,
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata:  metadata,
		CreatedAt: now,
	}); err != nil {
		return model.Runner{}, err
	}
	updated, err := getRunnerTx(ctx, tx, params.RunnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Runner{}, fmt.Errorf("commit replace runner join key: %w", err)
	}
	return updated, nil
}

// JoinRunnerParams exchanges a hashed one-time join key for the runner's
// self-generated hashed credential token.
type JoinRunnerParams struct {
	JoinKeyHash string
	TokenHash   string
	TokenPrefix string
	Origin      audit.Origin
	IPAddress   string
	Now         time.Time
}

// JoinRunner atomically claims a join key and stores the hashed runner token.
// Repeating the same join key with the same token succeeds idempotently until
// the key expires.
func (s *Store) JoinRunner(ctx context.Context, params JoinRunnerParams) (model.Runner, error) {
	if strings.TrimSpace(params.JoinKeyHash) == "" {
		return model.Runner{}, model.ErrInvalidJoinKey
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	nowText := formatTimestamp(now)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Runner{}, fmt.Errorf("begin join runner: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	row := tx.QueryRowContext(ctx, `SELECT `+runnerColumns+` FROM runners WHERE join_key_hash = ?`, params.JoinKeyHash)
	runner, err := scanRunner(row)
	if err != nil {
		if errors.Is(err, model.ErrNotFound) {
			return model.Runner{}, model.ErrInvalidJoinKey
		}
		return model.Runner{}, err
	}
	if runner.Status == model.RunnerStatusRevoked || runner.RevokedAt != nil {
		return model.Runner{}, model.ErrInvalidJoinKey
	}
	if runner.JoinExpiresAt == nil {
		return model.Runner{}, model.ErrInvalidJoinKey
	}
	expires, parseErr := time.Parse(time.RFC3339Nano, *runner.JoinExpiresAt)
	if parseErr != nil || now.UTC().After(expires) {
		return model.Runner{}, model.ErrJoinKeyExpired
	}
	if runner.JoinedAt != nil {
		if runner.JoinTokenHash != "" && runner.JoinTokenHash == params.TokenHash {
			return runner, nil
		}
		return model.Runner{}, model.ErrJoinKeyUsed
	}

	claimResult, err := tx.ExecContext(ctx,
		`UPDATE runners SET joined_at = ?, join_token_hash = ?
		 WHERE id = ? AND join_key_hash = ? AND joined_at IS NULL`,
		nowText, params.TokenHash, runner.ID, params.JoinKeyHash,
	)
	if err != nil {
		return model.Runner{}, fmt.Errorf("claim runner join key: %w", err)
	}
	claimed, _ := claimResult.RowsAffected()
	if claimed == 0 {
		// Reload inside the same transaction to return the deterministic conflict.
		reloaded, reloadErr := getRunnerTx(ctx, tx, runner.ID)
		if reloadErr == nil && reloaded.JoinTokenHash == params.TokenHash {
			return reloaded, nil
		}
		return model.Runner{}, model.ErrJoinKeyUsed
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE runner_credentials SET revoked_at = ? WHERE runner_id = ? AND revoked_at IS NULL`,
		nowText, runner.ID,
	); err != nil {
		return model.Runner{}, fmt.Errorf("revoke prior credentials on join: %w", err)
	}
	credResult, err := tx.ExecContext(ctx,
		`INSERT INTO runner_credentials (runner_id, token_hash, token_prefix, label, created_at)
		 VALUES (?, ?, ?, 'join', ?)`,
		runner.ID, params.TokenHash, params.TokenPrefix, nowText,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.Runner{}, model.NewError("conflict", "runner credential token collision")
		}
		return model.Runner{}, fmt.Errorf("insert joined runner credential: %w", err)
	}
	credID, _ := credResult.LastInsertId()
	if err := audit.Record(ctx, tx, audit.Event{
		Action:          "runner.joined",
		ScopeType:       audit.ScopeSystem,
		Origin:          normalizeOrigin(params.Origin),
		IPAddress:       params.IPAddress,
		ActorCredential: fmt.Sprintf("runner:%d/credential:%d", runner.ID, credID),
		Metadata: map[string]any{
			"runnerId":     runner.ID,
			"name":         runner.Name,
			"credentialId": credID,
		},
		CreatedAt: now,
	}); err != nil {
		return model.Runner{}, err
	}
	updated, err := getRunnerTx(ctx, tx, runner.ID)
	if err != nil {
		return model.Runner{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.Runner{}, fmt.Errorf("commit join runner: %w", err)
	}
	return updated, nil
}

// RequestRunnerCheck marks a runner's self-check as pending and sets
// check_requested until the runner reports a new passed/failed result.
func (s *Store) RequestRunnerCheck(ctx context.Context, runnerID, actorID int64, origin audit.Origin, ipAddress string, now time.Time) (model.Runner, error) {
	if runnerID <= 0 {
		return model.Runner{}, model.ErrNotFound
	}
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Runner{}, fmt.Errorf("begin request runner check: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	runner, err := getRunnerTx(ctx, tx, runnerID)
	if err != nil {
		return model.Runner{}, err
	}
	if runner.Status == model.RunnerStatusRevoked || runner.RevokedAt != nil {
		return model.Runner{}, model.ErrRunnerRevoked
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE runners SET check_status = 'pending', check_code = '', check_detail = '', check_requested = 1 WHERE id = ?`,
		runnerID,
	); err != nil {
		return model.Runner{}, fmt.Errorf("mark runner check pending: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "runner.check_requested",
		ActorID:   optionalActorID(actorID),
		ScopeType: audit.ScopeSystem,
		Origin:    normalizeOrigin(origin),
		IPAddress: ipAddress,
		Metadata: map[string]any{
			"runnerId": runner.ID,
			"name":     runner.Name,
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
		return model.Runner{}, fmt.Errorf("commit request runner check: %w", err)
	}
	return updated, nil
}

// EnrichRunners populates Project, CurrentJob, and Phase for each runner.
func (s *Store) EnrichRunners(ctx context.Context, runners []model.Runner, now time.Time) error {
	if len(runners) == 0 {
		return nil
	}
	if now.IsZero() {
		now = timeNow()
	}
	projectIDs := make([]any, 0)
	seenProjects := map[int64]struct{}{}
	runnerIDs := make([]any, 0, len(runners))
	for _, r := range runners {
		runnerIDs = append(runnerIDs, r.ID)
		if r.ProjectID != nil {
			if _, ok := seenProjects[*r.ProjectID]; !ok {
				seenProjects[*r.ProjectID] = struct{}{}
				projectIDs = append(projectIDs, *r.ProjectID)
			}
		}
	}

	projects := map[int64]*model.RunnerProjectRef{}
	if len(projectIDs) > 0 {
		placeholders := strings.Repeat("?,", len(projectIDs)-1) + "?"
		rows, err := s.db.QueryContext(ctx,
			`SELECT id, slug, name FROM projects WHERE id IN (`+placeholders+`)`, projectIDs...)
		if err != nil {
			return fmt.Errorf("load runner projects: %w", err)
		}
		for rows.Next() {
			var p model.RunnerProjectRef
			if err := rows.Scan(&p.ID, &p.Slug, &p.Name); err != nil {
				rows.Close()
				return fmt.Errorf("scan runner project: %w", err)
			}
			copy := p
			projects[p.ID] = &copy
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return fmt.Errorf("iterate runner projects: %w", err)
		}
		rows.Close()
	}

	currentJobs := map[int64]*model.RunnerCurrentJob{}
	placeholders := strings.Repeat("?,", len(runnerIDs)-1) + "?"
	rows, err := s.db.QueryContext(ctx,
		`SELECT j.runner_id, j.id, p.slug, p.name, r.slug, r.name
		 FROM jobs j
		 JOIN repositories r ON r.id = j.repo_id
		 JOIN projects p ON p.id = r.project_id
		 WHERE j.status = 'running' AND j.runner_id IN (`+placeholders+`)
		 ORDER BY j.id ASC`, runnerIDs...)
	if err != nil {
		return fmt.Errorf("load runner current jobs: %w", err)
	}
	for rows.Next() {
		var runnerID, jobID int64
		var pSlug, pName, rSlug, rName string
		if err := rows.Scan(&runnerID, &jobID, &pSlug, &pName, &rSlug, &rName); err != nil {
			rows.Close()
			return fmt.Errorf("scan runner current job: %w", err)
		}
		if _, exists := currentJobs[runnerID]; !exists {
			currentJobs[runnerID] = &model.RunnerCurrentJob{
				ID:      jobID,
				Project: model.RunnerScopeRef{Slug: pSlug, Name: pName},
				Repo:    model.RunnerScopeRef{Slug: rSlug, Name: rName},
			}
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate runner current jobs: %w", err)
	}
	rows.Close()

	for i := range runners {
		if runners[i].ProjectID != nil {
			runners[i].Project = projects[*runners[i].ProjectID]
		}
		runners[i].CurrentJob = currentJobs[runners[i].ID]
		runners[i].Phase = model.ComputeRunnerPhase(runners[i], now)
	}
	return nil
}

// EnrichRunner populates Project, CurrentJob, and Phase for a single runner.
func (s *Store) EnrichRunner(ctx context.Context, runner model.Runner, now time.Time) (model.Runner, error) {
	slice := []model.Runner{runner}
	if err := s.EnrichRunners(ctx, slice, now); err != nil {
		return model.Runner{}, err
	}
	return slice[0], nil
}
