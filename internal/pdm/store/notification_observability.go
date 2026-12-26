package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"parametron/internal/pdm/model"
)

// NotificationOutboxFilter bounds project outbox observation queries.
type NotificationOutboxFilter struct {
	Status     string
	EventType  string
	EndpointID int64
	Limit      int
	Offset     int
}

// NotificationDeliveryFilter bounds project delivery observation queries.
type NotificationDeliveryFilter struct {
	Status          string
	EventType       string
	EndpointID      int64
	EndpointSlug    string
	OutboxID        int64
	RecipientUserID int64
	Limit           int
	Offset          int
}

const outboxAuditSubquery = `(SELECT a.id FROM audit_events a
	WHERE a.action IN ('notification.dispatched', 'notification.failed')
	  AND CAST(json_extract(a.metadata_json, '$.outboxId') AS INTEGER) = o.id
	ORDER BY a.id DESC LIMIT 1)`

const outboxAuditActionSubquery = `COALESCE((SELECT a.action FROM audit_events a
	WHERE a.action IN ('notification.dispatched', 'notification.failed')
	  AND CAST(json_extract(a.metadata_json, '$.outboxId') AS INTEGER) = o.id
	ORDER BY a.id DESC LIMIT 1), '')`

const deliveryAuditSubquery = `(SELECT a.id FROM audit_events a
	WHERE a.action IN ('notification.webhook_delivered', 'notification.webhook_failed',
	                   'notification.email_delivered', 'notification.email_failed',
	                   'notification.delivery_failed')
	  AND CAST(json_extract(a.metadata_json, '$.deliveryId') AS INTEGER) = d.id
	ORDER BY a.id DESC LIMIT 1)`

const deliveryAuditActionSubquery = `COALESCE((SELECT a.action FROM audit_events a
	WHERE a.action IN ('notification.webhook_delivered', 'notification.webhook_failed',
	                   'notification.email_delivered', 'notification.email_failed',
	                   'notification.delivery_failed')
	  AND CAST(json_extract(a.metadata_json, '$.deliveryId') AS INTEGER) = d.id
	ORDER BY a.id DESC LIMIT 1), '')`

func notificationOutboxWhere(projectID int64, filter NotificationOutboxFilter) (string, []any) {
	var builder strings.Builder
	builder.WriteString(`o.project_id = ?`)
	args := []any{projectID}
	if status := strings.TrimSpace(filter.Status); status != "" {
		builder.WriteString(` AND o.status = ?`)
		args = append(args, status)
	}
	if eventType := strings.TrimSpace(filter.EventType); eventType != "" {
		builder.WriteString(` AND o.event_type = ?`)
		args = append(args, eventType)
	}
	if filter.EndpointID > 0 {
		builder.WriteString(` AND EXISTS (SELECT 1 FROM notification_deliveries d WHERE d.outbox_id = o.id AND d.endpoint_id = ?)`)
		args = append(args, filter.EndpointID)
	}
	return builder.String(), args
}

// ListNotificationOutboxObservations returns project outbox rows in ascending
// id order with linked audit metadata (payload redaction happens in service).
func (s *Store) ListNotificationOutboxObservations(ctx context.Context, projectID int64, filter NotificationOutboxFilter) ([]model.NotificationOutboxObservation, int, error) {
	where, args := notificationOutboxWhere(projectID, filter)
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_outbox o WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count notification outbox observations: %w", err)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	query := `SELECT o.id, o.project_id, o.event_type, o.dedup_key, o.status, o.retry_count,
	                 (SELECT COUNT(*) FROM notification_deliveries d WHERE d.outbox_id = o.id),
	                 o.last_error, o.debounce_until, o.dispatched_at, o.created_at, o.updated_at, o.payload_json,
	                 ` + outboxAuditSubquery + `, ` + outboxAuditActionSubquery + `
	          FROM notification_outbox o
	          WHERE ` + where + ` ORDER BY o.id ASC LIMIT ? OFFSET ?`
	queryArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.db.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list notification outbox observations: %w", err)
	}
	defer rows.Close()
	items := make([]model.NotificationOutboxObservation, 0)
	for rows.Next() {
		var item model.NotificationOutboxObservation
		var dispatchedAt sql.NullString
		var auditID sql.NullInt64
		if err := rows.Scan(&item.ID, &item.ProjectID, &item.EventType, &item.DedupKey, &item.Status,
			&item.RetryCount, &item.DeliveryCount, &item.LastError, &item.DebounceUntil, &dispatchedAt,
			&item.CreatedAt, &item.UpdatedAt, &item.PayloadJSON, &auditID, &item.AuditAction); err != nil {
			return nil, 0, fmt.Errorf("scan notification outbox observation: %w", err)
		}
		if dispatchedAt.Valid {
			value := dispatchedAt.String
			item.DispatchedAt = &value
		}
		if auditID.Valid {
			value := auditID.Int64
			item.AuditEventID = &value
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate notification outbox observations: %w", err)
	}
	return items, total, nil
}

func notificationDeliveryWhere(projectID int64, filter NotificationDeliveryFilter) (string, []any) {
	var builder strings.Builder
	builder.WriteString(`d.project_id = ?`)
	args := []any{projectID}
	if status := strings.TrimSpace(filter.Status); status != "" {
		builder.WriteString(` AND d.status = ?`)
		args = append(args, status)
	}
	if eventType := strings.TrimSpace(filter.EventType); eventType != "" {
		builder.WriteString(` AND d.event_type = ?`)
		args = append(args, eventType)
	}
	if filter.EndpointID > 0 {
		builder.WriteString(` AND d.endpoint_id = ?`)
		args = append(args, filter.EndpointID)
	}
	if slug := strings.TrimSpace(filter.EndpointSlug); slug != "" {
		builder.WriteString(` AND e.slug = ?`)
		args = append(args, slug)
	}
	if filter.OutboxID > 0 {
		builder.WriteString(` AND d.outbox_id = ?`)
		args = append(args, filter.OutboxID)
	}
	if filter.RecipientUserID > 0 {
		builder.WriteString(` AND d.recipient_user_id = ?`)
		args = append(args, filter.RecipientUserID)
	}
	return builder.String(), args
}

// ListNotificationDeliveryObservations returns project delivery rows in
// ascending id order with endpoint slug/type and linked audit metadata (no
// endpoint configuration or secret columns are selected).
func (s *Store) ListNotificationDeliveryObservations(ctx context.Context, projectID int64, filter NotificationDeliveryFilter) ([]model.NotificationDeliveryObservation, int, error) {
	where, args := notificationDeliveryWhere(projectID, filter)
	var total int
	if err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM notification_deliveries d JOIN webhook_endpoints e ON e.id = d.endpoint_id WHERE `+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count notification delivery observations: %w", err)
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := filter.Offset
	if offset < 0 {
		offset = 0
	}
	query := `SELECT d.id, d.project_id, d.outbox_id, d.endpoint_id, e.slug, e.target_type,
	                 d.recipient_user_id, d.event_type, d.rule_name, d.status, d.attempt_count,
	                 d.next_attempt_at, d.last_error, d.delivered_at, d.created_at, d.updated_at,
	                 d.payload_json, ` + deliveryAuditSubquery + `, ` + deliveryAuditActionSubquery + `
	          FROM notification_deliveries d JOIN webhook_endpoints e ON e.id = d.endpoint_id
	          WHERE ` + where + ` ORDER BY d.id ASC LIMIT ? OFFSET ?`
	queryArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.db.QueryContext(ctx, query, queryArgs...)
	if err != nil {
		return nil, 0, fmt.Errorf("list notification delivery observations: %w", err)
	}
	defer rows.Close()
	items := make([]model.NotificationDeliveryObservation, 0)
	for rows.Next() {
		var item model.NotificationDeliveryObservation
		var recipientID, auditID sql.NullInt64
		var deliveredAt sql.NullString
		if err := rows.Scan(&item.ID, &item.ProjectID, &item.OutboxID, &item.EndpointID,
			&item.EndpointSlug, &item.EndpointTargetType, &recipientID, &item.EventType,
			&item.RuleName, &item.Status, &item.AttemptCount, &item.NextAttemptAt,
			&item.LastError, &deliveredAt, &item.CreatedAt, &item.UpdatedAt,
			&item.PayloadJSON, &auditID, &item.AuditAction); err != nil {
			return nil, 0, fmt.Errorf("scan notification delivery observation: %w", err)
		}
		if recipientID.Valid {
			value := recipientID.Int64
			item.RecipientUserID = &value
		}
		if deliveredAt.Valid {
			value := deliveredAt.String
			item.DeliveredAt = &value
		}
		if auditID.Valid {
			value := auditID.Int64
			item.AuditEventID = &value
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate notification delivery observations: %w", err)
	}
	return items, total, nil
}
