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

// GetPendingNotificationOutboxByDedupKey returns a pending outbox row for a
// dedup key when one exists.
func (s *Store) GetPendingNotificationOutboxByDedupKey(ctx context.Context, dedupKey string) (model.NotificationOutboxItem, bool, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, project_id, event_type, dedup_key, payload_json, debounce_until, status, retry_count,
		        last_error, created_at, updated_at, dispatched_at
		 FROM notification_outbox WHERE dedup_key = ? AND status = 'pending'`, dedupKey,
	)
	item, err := scanNotificationOutbox(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.NotificationOutboxItem{}, false, nil
		}
		return model.NotificationOutboxItem{}, false, fmt.Errorf("load pending notification outbox: %w", err)
	}
	return item, true, nil
}

// GetNotificationOutboxByID loads one outbox row.
func (s *Store) GetNotificationOutboxByID(ctx context.Context, id int64) (model.NotificationOutboxItem, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, project_id, event_type, dedup_key, payload_json, debounce_until, status, retry_count,
		        last_error, created_at, updated_at, dispatched_at
		 FROM notification_outbox WHERE id = ?`, id,
	)
	item, err := scanNotificationOutbox(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.NotificationOutboxItem{}, model.ErrNotFound
		}
		return model.NotificationOutboxItem{}, fmt.Errorf("load notification outbox: %w", err)
	}
	return item, nil
}

// InsertNotificationOutbox inserts a new pending outbox row.
func (s *Store) InsertNotificationOutbox(ctx context.Context, params InsertNotificationOutboxParams) (model.NotificationOutboxItem, error) {
	if params.ProjectID <= 0 || strings.TrimSpace(params.EventType) == "" || strings.TrimSpace(params.DedupKey) == "" {
		return model.NotificationOutboxItem{}, model.NewError("invalid_request", "project id, event type, and dedup key are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	createdAt := formatTimestamp(now)
	debounceUntil := formatTimestamp(params.DebounceUntil)
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO notification_outbox (project_id, event_type, dedup_key, payload_json, debounce_until, status, retry_count, last_error, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, 'pending', 0, '', ?, ?)`,
		params.ProjectID, params.EventType, params.DedupKey, params.PayloadJSON, debounceUntil, createdAt, createdAt,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.NotificationOutboxItem{}, model.NewError("idempotency_conflict", "notification outbox dedup key already pending")
		}
		return model.NotificationOutboxItem{}, fmt.Errorf("insert notification outbox: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.NotificationOutboxItem{}, fmt.Errorf("resolve notification outbox id: %w", err)
	}
	return model.NotificationOutboxItem{
		ID: id, ProjectID: params.ProjectID, EventType: params.EventType, DedupKey: params.DedupKey,
		PayloadJSON: params.PayloadJSON, DebounceUntil: debounceUntil, Status: "pending",
		CreatedAt: createdAt, UpdatedAt: createdAt,
	}, nil
}

// InsertNotificationOutboxParams carries inputs for one enqueue.
type InsertNotificationOutboxParams struct {
	ProjectID     int64
	EventType     string
	DedupKey      string
	PayloadJSON   string
	DebounceUntil time.Time
	Now           time.Time
}

// UpdatePendingNotificationOutbox merges payload into an existing pending row.
func (s *Store) UpdatePendingNotificationOutbox(ctx context.Context, id int64, payloadJSON string, now time.Time) error {
	if now.IsZero() {
		now = timeNow()
	}
	result, err := s.db.ExecContext(ctx,
		`UPDATE notification_outbox SET payload_json = ?, updated_at = ?
		 WHERE id = ? AND status = 'pending'`,
		payloadJSON, formatTimestamp(now), id,
	)
	if err != nil {
		return fmt.Errorf("update pending notification outbox: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("resolve updated outbox rows: %w", err)
	}
	if affected == 0 {
		return model.ErrNotFound
	}
	return nil
}

// ListDueNotificationOutbox returns pending rows due at or before now in
// deterministic ascending id order.
func (s *Store) ListDueNotificationOutbox(ctx context.Context, now time.Time, limit int) ([]model.NotificationOutboxItem, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, project_id, event_type, dedup_key, payload_json, debounce_until, status, retry_count,
		        last_error, created_at, updated_at, dispatched_at
		 FROM notification_outbox
		 WHERE status = 'pending' AND debounce_until <= ?
		 ORDER BY id ASC LIMIT ?`,
		formatTimestamp(now), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list due notification outbox: %w", err)
	}
	defer rows.Close()
	items := make([]model.NotificationOutboxItem, 0)
	for rows.Next() {
		item, err := scanNotificationOutbox(rows)
		if err != nil {
			return nil, fmt.Errorf("scan notification outbox: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate notification outbox: %w", err)
	}
	return items, nil
}

// CreateNotificationParams is one recipient notification to insert.
type CreateNotificationParams struct {
	ProjectID       int64
	RepoID          *int64
	RecipientUserID int64
	EventType       string
	ActorID         *int64
	TargetType      string
	TargetID        string
	SummaryPayload  string
}

// DispatchNotificationOutboxParams atomically inserts notifications and marks
// the outbox row dispatched.
type DispatchNotificationOutboxParams struct {
	OutboxID       int64
	ProjectID      int64
	EventType      string
	RuleName       string
	CoalescedCount int
	Notifications  []CreateNotificationParams
	Deliveries     []CreateNotificationDeliveryParams
	Now            time.Time
}

// DispatchNotificationOutbox inserts recipient notifications, records
// notification.dispatched audit evidence, and marks the outbox row dispatched.
func (s *Store) DispatchNotificationOutbox(ctx context.Context, params DispatchNotificationOutboxParams) ([]model.Notification, error) {
	if params.OutboxID <= 0 {
		return nil, model.NewError("invalid_request", "outbox id is required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	createdAt := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin notification dispatch transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT status FROM notification_outbox WHERE id = ?`, params.OutboxID).Scan(&status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.ErrNotFound
		}
		return nil, fmt.Errorf("check notification outbox: %w", err)
	}
	if status != "pending" {
		return nil, model.NewError("invalid_request", "notification outbox row is not pending")
	}
	created := make([]model.Notification, 0, len(params.Notifications))
	for _, notification := range params.Notifications {
		if notification.RecipientUserID <= 0 || strings.TrimSpace(notification.EventType) == "" {
			return nil, model.NewError("invalid_request", "notification recipient and event type are required")
		}
		result, err := tx.ExecContext(ctx,
			`INSERT INTO notifications (project_id, repo_id, recipient_user_id, event_type, actor_id, target_type, target_id, summary_payload_json, is_read, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 0, ?)`,
			notification.ProjectID, nullableInt64ParamPtr(notification.RepoID), notification.RecipientUserID,
			notification.EventType, nullableInt64ParamPtr(notification.ActorID), notification.TargetType,
			notification.TargetID, notification.SummaryPayload, createdAt,
		)
		if err != nil {
			return nil, fmt.Errorf("insert notification: %w", err)
		}
		id, err := result.LastInsertId()
		if err != nil {
			return nil, fmt.Errorf("resolve notification id: %w", err)
		}
		created = append(created, model.Notification{
			ID: id, ProjectID: notification.ProjectID, RepoID: notification.RepoID,
			RecipientUserID: notification.RecipientUserID, EventType: notification.EventType,
			ActorID: notification.ActorID, TargetType: notification.TargetType,
			TargetID: notification.TargetID, SummaryPayload: []byte(notification.SummaryPayload),
			IsRead: false, CreatedAt: createdAt,
		})
	}
	for _, delivery := range params.Deliveries {
		if delivery.EndpointID <= 0 || strings.TrimSpace(delivery.EventType) == "" {
			return nil, model.NewError("invalid_request", "delivery endpoint and event type are required")
		}
		if delivery.PayloadJSON == "" {
			return nil, model.NewError("invalid_request", "delivery payload is required")
		}
		var recipientArg any
		if delivery.RecipientUserID != nil && *delivery.RecipientUserID > 0 {
			recipientArg = *delivery.RecipientUserID
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO notification_deliveries (project_id, outbox_id, endpoint_id, recipient_user_id, event_type, rule_name,
			 payload_json, status, attempt_count, next_attempt_at, last_error, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, 'pending', 0, ?, '', ?, ?)`,
			delivery.ProjectID, delivery.OutboxID, delivery.EndpointID, recipientArg,
			delivery.EventType, delivery.RuleName, delivery.PayloadJSON, createdAt, createdAt, createdAt,
		); err != nil {
			return nil, fmt.Errorf("insert notification delivery: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE notification_outbox SET status = 'dispatched', dispatched_at = ?, updated_at = ?
		 WHERE id = ? AND status = 'pending'`,
		createdAt, createdAt, params.OutboxID,
	); err != nil {
		return nil, fmt.Errorf("mark notification outbox dispatched: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "notification.dispatched",
		ScopeType: audit.ScopeProject,
		ScopeID:   audit.Ptr(params.ProjectID),
		Origin:    audit.OriginAPI,
		Metadata: map[string]any{
			"outboxId":       params.OutboxID,
			"eventType":      params.EventType,
			"rule":           params.RuleName,
			"recipientCount": len(created),
			"coalescedCount": params.CoalescedCount,
			"deliveryCount":  len(params.Deliveries),
		},
		CreatedAt: now,
	}); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit notification dispatch: %w", err)
	}
	return created, nil
}

// RetryNotificationOutbox records a failed dispatch attempt and applies
// bounded retry/terminal state transition.
func (s *Store) RetryNotificationOutbox(ctx context.Context, outboxID int64, maxRetries int, lastError string, retryDelay time.Duration, now time.Time) (string, error) {
	if maxRetries <= 0 {
		maxRetries = 3
	}
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin notification retry transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var retryCount int
	var status string
	if err := tx.QueryRowContext(ctx, `SELECT retry_count, status FROM notification_outbox WHERE id = ?`, outboxID).Scan(&retryCount, &status); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", model.ErrNotFound
		}
		return "", fmt.Errorf("load notification outbox retry state: %w", err)
	}
	if status != "pending" {
		return status, nil
	}
	retryCount++
	nextStatus := "pending"
	debounceUntil := formatTimestamp(now.Add(retryDelay))
	if retryCount >= maxRetries {
		nextStatus = "failed"
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE notification_outbox SET status = ?, retry_count = ?, last_error = ?, debounce_until = ?, updated_at = ?
		 WHERE id = ?`,
		nextStatus, retryCount, lastError, debounceUntil, formatTimestamp(now), outboxID,
	); err != nil {
		return "", fmt.Errorf("update notification outbox retry: %w", err)
	}
	if nextStatus == "failed" {
		if err := audit.Record(ctx, tx, audit.Event{
			Action:    "notification.failed",
			ScopeType: audit.ScopeSystem,
			Origin:    audit.OriginAPI,
			Metadata: map[string]any{
				"outboxId":   outboxID,
				"retryCount": retryCount,
				"lastError":  lastError,
			},
			CreatedAt: now,
		}); err != nil {
			return "", err
		}
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit notification retry: %w", err)
	}
	return nextStatus, nil
}

// ListNotificationsFilter filters recipient notification listing.
type ListNotificationsFilter struct {
	RecipientUserID int64
	ProjectID       int64
	EventType       string
	Read            *bool
	Limit           int
	Offset          int
}

// ListNotifications lists recipient notifications deterministically newest
// first (id DESC) with limit/offset pagination.
func (s *Store) ListNotifications(ctx context.Context, filter ListNotificationsFilter) ([]model.Notification, error) {
	if filter.RecipientUserID <= 0 {
		return nil, model.NewError("invalid_request", "recipient user id is required")
	}
	if filter.Limit <= 0 {
		filter.Limit = 50
	}
	if filter.Limit > 200 {
		filter.Limit = 200
	}
	if filter.Offset < 0 {
		filter.Offset = 0
	}
	query := `SELECT id, project_id, repo_id, recipient_user_id, event_type, actor_id, target_type, target_id,
	                 summary_payload_json, is_read, read_at, created_at
	          FROM notifications WHERE recipient_user_id = ?`
	args := []any{filter.RecipientUserID}
	if filter.ProjectID > 0 {
		query += ` AND project_id = ?`
		args = append(args, filter.ProjectID)
	}
	if strings.TrimSpace(filter.EventType) != "" {
		query += ` AND event_type = ?`
		args = append(args, strings.TrimSpace(filter.EventType))
	}
	if filter.Read != nil {
		if *filter.Read {
			query += ` AND is_read = 1`
		} else {
			query += ` AND is_read = 0`
		}
	}
	query += ` ORDER BY id DESC LIMIT ? OFFSET ?`
	args = append(args, filter.Limit, filter.Offset)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list notifications: %w", err)
	}
	defer rows.Close()
	notifications := make([]model.Notification, 0)
	for rows.Next() {
		notification, err := scanNotification(rows)
		if err != nil {
			return nil, fmt.Errorf("scan notification: %w", err)
		}
		notifications = append(notifications, notification)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate notifications: %w", err)
	}
	return notifications, nil
}

// MarkNotificationsReadParams marks recipient notifications read.
type MarkNotificationsReadParams struct {
	RecipientUserID int64
	IDs             []int64
	All             bool
	Now             time.Time
}

// MarkNotificationsRead marks selected or all unread notifications read for a
// recipient and returns the number updated.
func (s *Store) MarkNotificationsRead(ctx context.Context, params MarkNotificationsReadParams) (int64, error) {
	if params.RecipientUserID <= 0 {
		return 0, model.NewError("invalid_request", "recipient user id is required")
	}
	if !params.All && len(params.IDs) == 0 {
		return 0, model.NewError("invalid_request", "provide notification ids or all=true")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin mark notifications read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	query := `UPDATE notifications SET is_read = 1, read_at = ? WHERE recipient_user_id = ? AND is_read = 0`
	args := []any{formatTimestamp(now), params.RecipientUserID}
	if !params.All {
		unique := map[int64]struct{}{}
		ids := make([]int64, 0, len(params.IDs))
		for _, id := range params.IDs {
			if id <= 0 {
				return 0, model.NewError("invalid_request", "notification ids must be positive")
			}
			if _, ok := unique[id]; ok {
				continue
			}
			unique[id] = struct{}{}
			ids = append(ids, id)
		}
		placeholders := make([]string, len(ids))
		for i, id := range ids {
			placeholders[i] = "?"
			args = append(args, id)
		}
		query += ` AND id IN (` + strings.Join(placeholders, ",") + `)`
	}
	result, err := tx.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, fmt.Errorf("mark notifications read: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("resolve read notification rows: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit mark notifications read: %w", err)
	}
	return affected, nil
}

func nullableInt64ParamPtr(value *int64) any {
	if value == nil || *value <= 0 {
		return nil
	}
	return *value
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanNotificationOutbox(row rowScanner) (model.NotificationOutboxItem, error) {
	var item model.NotificationOutboxItem
	var dispatchedAt sql.NullString
	if err := row.Scan(
		&item.ID, &item.ProjectID, &item.EventType, &item.DedupKey, &item.PayloadJSON,
		&item.DebounceUntil, &item.Status, &item.RetryCount, &item.LastError,
		&item.CreatedAt, &item.UpdatedAt, &dispatchedAt,
	); err != nil {
		return model.NotificationOutboxItem{}, err
	}
	if dispatchedAt.Valid {
		value := dispatchedAt.String
		item.DispatchedAt = &value
	}
	return item, nil
}

func scanNotification(row rowScanner) (model.Notification, error) {
	var notification model.Notification
	var repoID, actorID sql.NullInt64
	var readAt sql.NullString
	var summary string
	var isRead int
	if err := row.Scan(
		&notification.ID, &notification.ProjectID, &repoID, &notification.RecipientUserID,
		&notification.EventType, &actorID, &notification.TargetType, &notification.TargetID,
		&summary, &isRead, &readAt, &notification.CreatedAt,
	); err != nil {
		return model.Notification{}, err
	}
	if repoID.Valid {
		value := repoID.Int64
		notification.RepoID = &value
	}
	if actorID.Valid {
		value := actorID.Int64
		notification.ActorID = &value
	}
	if readAt.Valid {
		value := readAt.String
		notification.ReadAt = &value
	}
	notification.SummaryPayload = []byte(summary)
	notification.IsRead = isRead == 1
	return notification, nil
}
