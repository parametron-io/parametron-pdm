package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

// ListProjectAuditEvents returns project-scoped and repository-scoped audit
// events for the project in ascending id order, optionally filtered by action.
func (s *Store) ListProjectAuditEvents(ctx context.Context, projectID int64, action string) ([]model.AuditEvent, error) {
	query := `SELECT id, action, actor_id, actor_credential, scope_type, scope_id, origin, ip_address, metadata_json, created_at
		FROM audit_events
		WHERE ((scope_type = 'project' AND scope_id = ?) OR (scope_type = 'repo' AND scope_id IN (SELECT id FROM repositories WHERE project_id = ?)))`
	args := []any{projectID, projectID}
	if action != "" {
		query += ` AND action = ?`
		args = append(args, action)
	}
	query += ` ORDER BY id ASC`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list project audit events: %w", err)
	}
	defer rows.Close()

	events := make([]model.AuditEvent, 0)
	for rows.Next() {
		var event model.AuditEvent
		var actorID, scopeID sql.NullInt64
		var actorCredential, ipAddress sql.NullString
		var metadataJSON string
		if err := rows.Scan(
			&event.ID, &event.Action, &actorID, &actorCredential, &event.ScopeType, &scopeID,
			&event.Origin, &ipAddress, &metadataJSON, &event.CreatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan audit event: %w", err)
		}
		if actorID.Valid {
			value := actorID.Int64
			event.ActorID = &value
		}
		if actorCredential.Valid {
			event.ActorCredential = actorCredential.String
		}
		if scopeID.Valid {
			value := scopeID.Int64
			event.ScopeID = &value
		}
		if ipAddress.Valid {
			event.IPAddress = ipAddress.String
		}
		event.Metadata = json.RawMessage(metadataJSON)
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate audit events: %w", err)
	}
	return events, nil
}

// RecordAuditEvent writes one append-only audit event in its own transaction.
func (s *Store) RecordAuditEvent(ctx context.Context, event audit.Event) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin audit transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := audit.Record(ctx, tx, event); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit audit event: %w", err)
	}
	return nil
}
