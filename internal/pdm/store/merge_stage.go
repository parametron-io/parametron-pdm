package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

func markMergeIntentStageTx(ctx context.Context, tx *sql.Tx, intentID int64, stage, updatedAt string) error {
	var column string
	switch stage {
	case "policy":
		column = "policy_committed"
	case "metadata":
		column = "metadata_committed"
	case "workflow":
		column = "workflow_applied"
	case "notification":
		column = "notification_enqueued"
	default:
		return fmt.Errorf("unknown merge intent stage %q", stage)
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE merge_intents SET `+column+` = 1, updated_at = ? WHERE id = ? AND status = 'prepared'`,
		updatedAt, intentID,
	)
	if err != nil {
		return fmt.Errorf("mark merge intent stage in transaction: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve merge intent stage rows: %w", err)
	}
	if affected == 0 {
		return model.NewError("merge_in_progress", "merge intent is no longer prepared")
	}
	return nil
}

func storeRawMetadataEqual(a, b []byte) bool {
	normalize := func(raw []byte) []byte {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			return nil
		}
		return trimmed
	}
	return bytes.Equal(normalize(a), normalize(b))
}

// RepoMetadataStageParams carries one atomic repository metadata change set
// and optional merge-intent stage marker.
type RepoMetadataStageParams struct {
	RepoID        int64
	Before        map[string]json.RawMessage
	Working       map[string]json.RawMessage
	RuleEvents    []audit.Event
	ActorID       int64
	Origin        audit.Origin
	IPAddress     string
	Now           time.Time
	MergeIntentID int64
}

// RepoMetadataStageResult reports metadata changes applied in the transaction.
type RepoMetadataStageResult struct {
	ChangedKeys   []string
	ChangedValues map[string]any
}

// CommitRepoMetadataStage atomically applies repository metadata changes,
// records repo.metadata_changed and workflow rule events, and optionally marks
// the merge intent metadata stage in the same database transaction.
func (s *Store) CommitRepoMetadataStage(ctx context.Context, params RepoMetadataStageParams) (RepoMetadataStageResult, error) {
	if params.RepoID <= 0 {
		return RepoMetadataStageResult{}, model.NewError("invalid_request", "repository id is required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	origin := params.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	updatedAt := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RepoMetadataStageResult{}, fmt.Errorf("begin repo metadata stage transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	keySet := map[string]struct{}{}
	for key := range params.Before {
		keySet[key] = struct{}{}
	}
	for key := range params.Working {
		keySet[key] = struct{}{}
	}
	keys := make([]string, 0, len(keySet))
	for key := range keySet {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	result := RepoMetadataStageResult{
		ChangedKeys:   make([]string, 0),
		ChangedValues: map[string]any{},
	}
	for _, key := range keys {
		if storeRawMetadataEqual(params.Before[key], params.Working[key]) {
			continue
		}
		result.ChangedKeys = append(result.ChangedKeys, key)
		raw, ok := params.Working[key]
		if !ok || len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
			result.ChangedValues[key] = nil
			if _, err := tx.ExecContext(ctx,
				`DELETE FROM repo_metadata_values WHERE repo_id = ? AND field_key = ?`,
				params.RepoID, key,
			); err != nil {
				return RepoMetadataStageResult{}, fmt.Errorf("delete repo metadata value: %w", err)
			}
			if err := audit.Record(ctx, tx, audit.Event{
				Action:    "repo.metadata_changed",
				ActorID:   optionalActorID(params.ActorID),
				ScopeType: audit.ScopeRepo,
				ScopeID:   audit.Ptr(params.RepoID),
				Origin:    origin,
				IPAddress: params.IPAddress,
				Metadata: map[string]any{
					"fieldKey": key,
					"value":    nil,
					"removed":  true,
				},
				CreatedAt: now,
			}); err != nil {
				return RepoMetadataStageResult{}, err
			}
			continue
		}
		if !json.Valid(raw) {
			return RepoMetadataStageResult{}, model.NewError("invalid_request", "metadata value must be valid JSON")
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			result.ChangedValues[key] = decoded
		} else {
			result.ChangedValues[key] = string(raw)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO repo_metadata_values (repo_id, field_key, value_json, updated_by, updated_at)
			 VALUES (?, ?, ?, ?, ?)
			 ON CONFLICT(repo_id, field_key) DO UPDATE SET
			   value_json = excluded.value_json,
			   updated_by = excluded.updated_by,
			   updated_at = excluded.updated_at`,
			params.RepoID, key, string(raw), nullableInt64Param(params.ActorID), updatedAt,
		); err != nil {
			return RepoMetadataStageResult{}, fmt.Errorf("upsert repo metadata value: %w", err)
		}
		if err := audit.Record(ctx, tx, audit.Event{
			Action:    "repo.metadata_changed",
			ActorID:   optionalActorID(params.ActorID),
			ScopeType: audit.ScopeRepo,
			ScopeID:   audit.Ptr(params.RepoID),
			Origin:    origin,
			IPAddress: params.IPAddress,
			Metadata: map[string]any{
				"fieldKey": key,
				"value":    json.RawMessage(raw),
			},
			CreatedAt: now,
		}); err != nil {
			return RepoMetadataStageResult{}, err
		}
	}
	for _, event := range params.RuleEvents {
		if err := audit.Record(ctx, tx, event); err != nil {
			return RepoMetadataStageResult{}, err
		}
	}
	if params.MergeIntentID > 0 {
		if err := markMergeIntentStageTx(ctx, tx, params.MergeIntentID, "metadata", updatedAt); err != nil {
			return RepoMetadataStageResult{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return RepoMetadataStageResult{}, fmt.Errorf("commit repo metadata stage transaction: %w", err)
	}
	return result, nil
}

// RecordAuditEventsWithMergeIntentStage atomically records events and marks a
// merge intent stage in the same transaction.
func (s *Store) RecordAuditEventsWithMergeIntentStage(
	ctx context.Context,
	events []audit.Event,
	mergeIntentID int64,
	stage string,
	now time.Time,
) error {
	if now.IsZero() {
		now = timeNow()
	}
	updatedAt := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin workflow audit stage transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	for _, event := range events {
		if err := audit.Record(ctx, tx, event); err != nil {
			return err
		}
	}
	if mergeIntentID > 0 {
		if err := markMergeIntentStageTx(ctx, tx, mergeIntentID, stage, updatedAt); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit workflow audit stage transaction: %w", err)
	}
	return nil
}
