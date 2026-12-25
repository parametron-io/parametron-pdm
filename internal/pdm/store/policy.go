package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

var commitSHARegex = regexp.MustCompile(`^[0-9a-f]{40}(?:[0-9a-f]{24})?$`)

// SaveCompiledPolicyParams carries the inputs for caching one compiled policy
// snapshot and clearing the project's degraded policy state.
type SaveCompiledPolicyParams struct {
	ProjectID       int64
	ConfigCommitSHA string
	PolicyBlobJSON  string
	ActorID         int64
	Origin          audit.Origin
	IPAddress       string
	Now             time.Time
}

// SaveCompiledPolicy upserts compiled_policies, clears degraded_policy, and
// records a policy_compiled audit event in one transaction.
func (s *Store) SaveCompiledPolicy(ctx context.Context, params SaveCompiledPolicyParams) error {
	if params.ProjectID <= 0 {
		return model.NewError("invalid_request", "project id is required")
	}
	if !commitSHARegex.MatchString(params.ConfigCommitSHA) {
		return model.NewError("invalid_commit", "config commit sha must be a full commit object id")
	}
	if strings.TrimSpace(params.PolicyBlobJSON) == "" || !json.Valid([]byte(params.PolicyBlobJSON)) {
		return model.NewError("invalid_request", "policy blob must be valid JSON")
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
		return fmt.Errorf("begin save compiled policy transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var found int
	var degraded int
	if err := tx.QueryRowContext(ctx, `SELECT 1, degraded_policy FROM projects WHERE id = ?`, params.ProjectID).Scan(&found, &degraded); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ErrNotFound
		}
		return fmt.Errorf("check project for compiled policy: %w", err)
	}
	var existingCommit, existingBlob string
	existingErr := tx.QueryRowContext(ctx,
		`SELECT config_commit_sha, policy_blob_json FROM compiled_policies WHERE project_id = ?`, params.ProjectID,
	).Scan(&existingCommit, &existingBlob)
	if existingErr != nil && !errors.Is(existingErr, sql.ErrNoRows) {
		return fmt.Errorf("load existing compiled policy: %w", existingErr)
	}
	if existingErr == nil && existingCommit == params.ConfigCommitSHA && existingBlob == params.PolicyBlobJSON && degraded == 0 {
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("commit idempotent compiled policy: %w", err)
		}
		return nil
	}

	updatedAt := formatTimestamp(now)
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO compiled_policies (project_id, config_commit_sha, policy_blob_json, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT(project_id) DO UPDATE SET
		   config_commit_sha = excluded.config_commit_sha,
		   policy_blob_json = excluded.policy_blob_json,
		   updated_at = excluded.updated_at`,
		params.ProjectID, params.ConfigCommitSHA, params.PolicyBlobJSON, updatedAt,
	); err != nil {
		return fmt.Errorf("upsert compiled policy: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE projects SET degraded_policy = 0 WHERE id = ?`, params.ProjectID); err != nil {
		return fmt.Errorf("clear degraded policy: %w", err)
	}

	digest := sha256.Sum256([]byte(params.PolicyBlobJSON))
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "policy_compiled",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeProject,
		ScopeID:   audit.Ptr(params.ProjectID),
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"configCommitSha":  params.ConfigCommitSHA,
			"policyBlobSha256": hex.EncodeToString(digest[:]),
			"policyBlobBytes":  len(params.PolicyBlobJSON),
		},
		CreatedAt: now,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit compiled policy: %w", err)
	}
	return nil
}

// RecordPolicyCompileFailureParams carries the inputs for degraded policy state.
type RecordPolicyCompileFailureParams struct {
	ProjectID       int64
	ConfigCommitSHA string
	DiagnosticsJSON string
	ActorID         int64
	Origin          audit.Origin
	IPAddress       string
	Now             time.Time
}

// RecordPolicyCompileFailure marks the project degraded_policy=1 while keeping
// the last working compiled policy untouched, and records policy_compile_failed.
func (s *Store) RecordPolicyCompileFailure(ctx context.Context, params RecordPolicyCompileFailureParams) error {
	if params.ProjectID <= 0 {
		return model.NewError("invalid_request", "project id is required")
	}
	if params.ConfigCommitSHA != "" && !commitSHARegex.MatchString(params.ConfigCommitSHA) {
		return model.NewError("invalid_commit", "config commit sha must be a full commit object id")
	}
	diagnosticsJSON := params.DiagnosticsJSON
	if strings.TrimSpace(diagnosticsJSON) == "" {
		diagnosticsJSON = "[]"
	}
	if !json.Valid([]byte(diagnosticsJSON)) {
		return model.NewError("invalid_request", "diagnostics must be valid JSON")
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
		return fmt.Errorf("begin policy compile failure transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	result, err := tx.ExecContext(ctx, `UPDATE projects SET degraded_policy = 1 WHERE id = ?`, params.ProjectID)
	if err != nil {
		return fmt.Errorf("mark degraded policy: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve degraded policy update: %w", err)
	}
	if affected == 0 {
		return model.ErrNotFound
	}

	var diagnosticCount int
	var diagnostics []json.RawMessage
	if err := json.Unmarshal([]byte(diagnosticsJSON), &diagnostics); err == nil {
		diagnosticCount = len(diagnostics)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "policy_compile_failed",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeProject,
		ScopeID:   audit.Ptr(params.ProjectID),
		Origin:    origin,
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"configCommitSha": params.ConfigCommitSHA,
			"diagnosticCount": diagnosticCount,
			"diagnostics":     json.RawMessage(diagnosticsJSON),
		},
		CreatedAt: now,
	}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit policy compile failure: %w", err)
	}
	return nil
}

// GetCompiledPolicy loads the cached compiled policy snapshot for a project.
func (s *Store) GetCompiledPolicy(ctx context.Context, projectID int64) (model.CompiledPolicy, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT project_id, config_commit_sha, policy_blob_json, updated_at
		 FROM compiled_policies WHERE project_id = ?`, projectID,
	)
	var compiled model.CompiledPolicy
	var blob string
	if err := row.Scan(&compiled.ProjectID, &compiled.ConfigCommitSHA, &blob, &compiled.UpdatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.CompiledPolicy{}, model.ErrNotFound
		}
		return model.CompiledPolicy{}, fmt.Errorf("load compiled policy: %w", err)
	}
	compiled.PolicyBlob = json.RawMessage(blob)
	return compiled, nil
}
