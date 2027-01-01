package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

// AuditEventFilter bounds project audit queries. ScopeType is empty/"all",
// "project", or "repo"; Limit=0 means unbounded (streaming export), offset
// paginates matching rows in ascending event-id order.
type AuditEventFilter struct {
	Action    string
	ScopeType string
	ScopeID   *int64
	Limit     int
	Offset    int
}

func auditEventWhere(projectID int64, filter AuditEventFilter) (string, []any) {
	var builder strings.Builder
	builder.WriteString(`((scope_type = 'project' AND scope_id = ?) OR (scope_type = 'repo' AND scope_id IN (SELECT id FROM repositories WHERE project_id = ?)))`)
	args := []any{projectID, projectID}
	action := strings.TrimSpace(filter.Action)
	if action != "" {
		builder.WriteString(` AND action = ?`)
		args = append(args, action)
	}
	scopeType := strings.ToLower(strings.TrimSpace(filter.ScopeType))
	if scopeType != "" && scopeType != "all" {
		builder.WriteString(` AND scope_type = ?`)
		args = append(args, scopeType)
	}
	if filter.ScopeID != nil {
		builder.WriteString(` AND scope_id = ?`)
		args = append(args, *filter.ScopeID)
	}
	return builder.String(), args
}

const auditEventColumns = `id, action, actor_id, actor_credential, scope_type, scope_id, origin, ip_address, metadata_json, created_at`

func scanAuditEventRow(row scanner) (model.AuditEvent, error) {
	var event model.AuditEvent
	var actorID, scopeID sql.NullInt64
	var actorCredential, ipAddress sql.NullString
	var metadataJSON string
	if err := row.Scan(
		&event.ID, &event.Action, &actorID, &actorCredential, &event.ScopeType, &scopeID,
		&event.Origin, &ipAddress, &metadataJSON, &event.CreatedAt,
	); err != nil {
		return model.AuditEvent{}, err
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
	return event, nil
}

// ListProjectAuditEvents returns project-scoped and repository-scoped audit
// events for the project in ascending id order, optionally filtered by action.
func (s *Store) ListProjectAuditEvents(ctx context.Context, projectID int64, action string) ([]model.AuditEvent, error) {
	events, _, err := s.ListProjectAuditEventsFiltered(ctx, projectID, AuditEventFilter{Action: action})
	return events, err
}

// ListProjectAuditEventsFiltered returns bounded/filtered audit events and the
// total matching count in deterministic ascending id order.
func (s *Store) ListProjectAuditEventsFiltered(ctx context.Context, projectID int64, filter AuditEventFilter) ([]model.AuditEvent, int, error) {
	where, args := auditEventWhere(projectID, filter)
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count project audit events: %w", err)
	}
	query := `SELECT ` + auditEventColumns + ` FROM audit_events WHERE ` + where + ` ORDER BY id ASC`
	queryArgs := append([]any(nil), args...)
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	if filter.Limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		queryArgs = append(queryArgs, filter.Limit, offset)
	} else if offset > 0 {
		query += ` LIMIT -1 OFFSET ?`
		queryArgs = append(queryArgs, offset)
	}
	rows, err := s.db.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list project audit events: %w", err)
	}
	defer rows.Close()
	events := make([]model.AuditEvent, 0)
	for rows.Next() {
		event, err := scanAuditEventRow(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan audit event: %w", err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate audit events: %w", err)
	}
	return events, total, nil
}

// StreamProjectAuditEvents streams filtered audit events in ascending id order
// to yield without buffering the full result set.
func (s *Store) StreamProjectAuditEvents(ctx context.Context, projectID int64, filter AuditEventFilter, yield func(model.AuditEvent) error) error {
	where, args := auditEventWhere(projectID, filter)
	query := `SELECT ` + auditEventColumns + ` FROM audit_events WHERE ` + where + ` ORDER BY id ASC`
	queryArgs := append([]any(nil), args...)
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	if filter.Limit > 0 {
		query += ` LIMIT ? OFFSET ?`
		queryArgs = append(queryArgs, filter.Limit, offset)
	} else if offset > 0 {
		query += ` LIMIT -1 OFFSET ?`
		queryArgs = append(queryArgs, offset)
	}
	rows, err := s.db.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return fmt.Errorf("stream project audit events: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		event, err := scanAuditEventRow(rows)
		if err != nil {
			return fmt.Errorf("scan audit event: %w", err)
		}
		if err := yield(event); err != nil {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate audit events: %w", err)
	}
	return nil
}

// LatestServerEmailTestSuccess returns the timestamp of the last successful
// server email test audit event (metadata sent_at, falling back to the audit
// event created_at). It returns nil when no successful server email test exists.
func (s *Store) LatestServerEmailTestSuccess(ctx context.Context) (*string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT created_at, COALESCE(metadata_json, '') FROM audit_events
		 WHERE action = 'server.email_tested' ORDER BY id DESC`,
	)
	if err != nil {
		return nil, fmt.Errorf("load last successful server email test: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var createdAt, metadataJSON string
		if err := rows.Scan(&createdAt, &metadataJSON); err != nil {
			return nil, fmt.Errorf("scan server email test audit: %w", err)
		}
		metadata := map[string]any{}
		if metadataJSON != "" {
			_ = json.Unmarshal([]byte(metadataJSON), &metadata)
		}
		ok, _ := metadata["ok"].(bool)
		if !ok {
			continue
		}
		value := createdAt
		if sentAt, _ := metadata["sent_at"].(string); strings.TrimSpace(sentAt) != "" {
			value = strings.TrimSpace(sentAt)
		}
		if strings.TrimSpace(value) == "" {
			continue
		}
		return &value, nil
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate server email test audit: %w", err)
	}
	return nil, nil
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
