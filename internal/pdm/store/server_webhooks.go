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

const serverWebhookColumns = `w.id, w.name, w.url_encrypted, w.events_json, w.secret_encrypted, w.is_enabled,
	w.created_at, w.updated_at,
	d.id, d.updated_at, d.status, d.last_error, d.created_at`

const serverWebhookSelect = `SELECT ` + serverWebhookColumns + `
	FROM server_webhooks w
	LEFT JOIN server_webhook_deliveries d ON d.id = (
		SELECT MAX(d2.id) FROM server_webhook_deliveries d2 WHERE d2.webhook_id = w.id
	)`

func scanServerWebhook(row scanner) (model.ServerWebhook, error) {
	var webhook model.ServerWebhook
	var enabled int
	var eventsJSON string
	var deliveryID sql.NullInt64
	var deliveryUpdated, deliveryStatus, deliveryError sql.NullString
	var deliveryCreated sql.NullString
	if err := row.Scan(
		&webhook.ID, &webhook.Name, &webhook.URLEncrypted, &eventsJSON, &webhook.SecretEncrypted, &enabled,
		&webhook.CreatedAt, &webhook.UpdatedAt,
		&deliveryID, &deliveryUpdated, &deliveryStatus, &deliveryError, &deliveryCreated,
	); err != nil {
		return model.ServerWebhook{}, err
	}
	webhook.Enabled = enabled != 0
	webhook.HasSecret = webhook.SecretEncrypted != ""
	if err := json.Unmarshal([]byte(eventsJSON), &webhook.Events); err != nil {
		return model.ServerWebhook{}, fmt.Errorf("decode server webhook events: %w", err)
	}
	if webhook.Events == nil {
		webhook.Events = []string{}
	}
	if deliveryID.Valid {
		status := "waiting"
		switch deliveryStatus.String {
		case "delivered":
			status = "delivered"
		case "failed":
			status = "failed"
		case "canceled":
			status = "failed"
		default:
			status = "waiting"
		}
		at := deliveryUpdated.String
		if at == "" {
			at = deliveryCreated.String
		}
		var errorPtr *string
		if deliveryError.Valid && deliveryError.String != "" {
			value := deliveryError.String
			errorPtr = &value
		}
		webhook.LastDelivery = &model.ServerWebhookLastDelivery{At: at, Status: status, Error: errorPtr}
	}
	return webhook, nil
}

// CreateServerWebhookParams carries one admin webhook create.
type CreateServerWebhookParams struct {
	Name            string
	URLEncrypted    string
	Events          []string
	SecretEncrypted string
	Enabled         bool
	ActorID         int64
	Origin          audit.Origin
	IPAddress       string
	Now             time.Time
}

// CreateServerWebhook inserts one server-wide webhook and audits safe metadata.
func (s *Store) CreateServerWebhook(ctx context.Context, params CreateServerWebhookParams) (model.ServerWebhook, error) {
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	timestamp := formatTimestamp(now)
	events := append([]string{}, params.Events...)
	sort.Strings(events)
	eventsJSON, err := json.Marshal(events)
	if err != nil {
		return model.ServerWebhook{}, fmt.Errorf("encode server webhook events: %w", err)
	}
	enabled := 0
	if params.Enabled {
		enabled = 1
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.ServerWebhook{}, fmt.Errorf("begin server webhook transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`INSERT INTO server_webhooks (name, url_encrypted, events_json, secret_encrypted, is_enabled, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		params.Name, params.URLEncrypted, string(eventsJSON), params.SecretEncrypted, enabled, timestamp, timestamp,
	)
	if err != nil {
		return model.ServerWebhook{}, fmt.Errorf("insert server webhook: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.ServerWebhook{}, fmt.Errorf("resolve server webhook id: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "server.webhook_created",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeSystem,
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"webhookId": id, "name": params.Name, "events": events,
			"enabled": params.Enabled, "hasSecret": params.SecretEncrypted != "",
		},
		CreatedAt: now,
	}); err != nil {
		return model.ServerWebhook{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ServerWebhook{}, fmt.Errorf("commit server webhook create: %w", err)
	}
	return s.GetServerWebhookByID(ctx, id)
}

// ListServerWebhooks returns all server webhooks in ascending id order.
func (s *Store) ListServerWebhooks(ctx context.Context) ([]model.ServerWebhook, error) {
	rows, err := s.db.QueryContext(ctx, serverWebhookSelect+` ORDER BY w.id ASC`)
	if err != nil {
		return nil, fmt.Errorf("list server webhooks: %w", err)
	}
	defer rows.Close()
	webhooks := make([]model.ServerWebhook, 0)
	for rows.Next() {
		webhook, err := scanServerWebhook(rows)
		if err != nil {
			return nil, fmt.Errorf("scan server webhook: %w", err)
		}
		webhooks = append(webhooks, webhook)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate server webhooks: %w", err)
	}
	return webhooks, nil
}

// GetServerWebhookByID loads one server webhook including its latest delivery.
func (s *Store) GetServerWebhookByID(ctx context.Context, id int64) (model.ServerWebhook, error) {
	row := s.db.QueryRowContext(ctx, serverWebhookSelect+` WHERE w.id = ?`, id)
	webhook, err := scanServerWebhook(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ServerWebhook{}, model.ErrNotFound
		}
		return model.ServerWebhook{}, fmt.Errorf("load server webhook: %w", err)
	}
	return webhook, nil
}

// UpdateServerWebhookParams carries optional changes; nil means keep.
type UpdateServerWebhookParams struct {
	ID              int64
	Name            *string
	URLEncrypted    *string
	Events          *[]string
	SecretEncrypted *string
	Enabled         *bool
	ActorID         int64
	Origin          audit.Origin
	IPAddress       string
	Now             time.Time
}

// UpdateServerWebhook updates fields, cancels waiting messages when disabled,
// and audits safe field names only.
func (s *Store) UpdateServerWebhook(ctx context.Context, params UpdateServerWebhookParams) (model.ServerWebhook, error) {
	if params.Name == nil && params.URLEncrypted == nil && params.Events == nil && params.SecretEncrypted == nil && params.Enabled == nil {
		return model.ServerWebhook{}, model.NewError("invalid_request", "at least one field must be updated")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	updatedAt := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.ServerWebhook{}, fmt.Errorf("begin server webhook update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var current model.ServerWebhook
	var enabled int
	var eventsJSON string
	var deliveryID sql.NullInt64
	var deliveryUpdated, deliveryStatus, deliveryError, deliveryCreated sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT `+serverWebhookColumns+`
		FROM server_webhooks w
		LEFT JOIN server_webhook_deliveries d ON d.id = (
			SELECT MAX(d2.id) FROM server_webhook_deliveries d2 WHERE d2.webhook_id = w.id
		) WHERE w.id = ?`, params.ID).Scan(
		&current.ID, &current.Name, &current.URLEncrypted, &eventsJSON, &current.SecretEncrypted, &enabled,
		&current.CreatedAt, &current.UpdatedAt,
		&deliveryID, &deliveryUpdated, &deliveryStatus, &deliveryError, &deliveryCreated,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ServerWebhook{}, model.ErrNotFound
		}
		return model.ServerWebhook{}, fmt.Errorf("load server webhook for update: %w", err)
	}
	current.Enabled = enabled != 0
	if err := json.Unmarshal([]byte(eventsJSON), &current.Events); err != nil {
		return model.ServerWebhook{}, fmt.Errorf("decode server webhook events: %w", err)
	}
	changed := make([]string, 0, 5)
	if params.Name != nil {
		current.Name = *params.Name
		changed = append(changed, "name")
	}
	if params.URLEncrypted != nil {
		current.URLEncrypted = *params.URLEncrypted
		changed = append(changed, "url")
	}
	if params.Events != nil {
		events := append([]string{}, *params.Events...)
		sort.Strings(events)
		current.Events = events
		encoded, err := json.Marshal(events)
		if err != nil {
			return model.ServerWebhook{}, fmt.Errorf("encode server webhook events: %w", err)
		}
		eventsJSON = string(encoded)
		changed = append(changed, "events")
	}
	if params.SecretEncrypted != nil {
		current.SecretEncrypted = *params.SecretEncrypted
		changed = append(changed, "secret")
	}
	if params.Enabled != nil {
		current.Enabled = *params.Enabled
		changed = append(changed, "enabled")
	}
	sort.Strings(changed)
	current.HasSecret = current.SecretEncrypted != ""
	enabledValue := 0
	if current.Enabled {
		enabledValue = 1
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE server_webhooks SET name = ?, url_encrypted = ?, events_json = ?, secret_encrypted = ?, is_enabled = ?, updated_at = ? WHERE id = ?`,
		current.Name, current.URLEncrypted, eventsJSON, current.SecretEncrypted, enabledValue, updatedAt, current.ID,
	); err != nil {
		return model.ServerWebhook{}, fmt.Errorf("update server webhook: %w", err)
	}
	if params.Enabled != nil && !*params.Enabled {
		// Turning it off stops waiting messages; they are never sent later.
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM server_webhook_deliveries WHERE webhook_id = ? AND status = 'pending'`, current.ID,
		); err != nil {
			return model.ServerWebhook{}, fmt.Errorf("cancel pending server webhook deliveries: %w", err)
		}
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "server.webhook_updated",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeSystem,
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"webhookId": current.ID, "name": current.Name, "changedFields": changed,
			"enabled": current.Enabled, "hasSecret": current.HasSecret, "events": current.Events,
		},
		CreatedAt: now,
	}); err != nil {
		return model.ServerWebhook{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ServerWebhook{}, fmt.Errorf("commit server webhook update: %w", err)
	}
	return s.GetServerWebhookByID(ctx, current.ID)
}

// DeleteServerWebhook removes one endpoint (cascading deliveries) and audits it.
func (s *Store) DeleteServerWebhook(ctx context.Context, id, actorID int64, origin audit.Origin, ipAddress string, now time.Time) (model.ServerWebhook, error) {
	if now.IsZero() {
		now = timeNow()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.ServerWebhook{}, fmt.Errorf("begin server webhook delete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var current model.ServerWebhook
	var enabled int
	var eventsJSON string
	var deliveryID sql.NullInt64
	var deliveryUpdated, deliveryStatus, deliveryError, deliveryCreated sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT `+serverWebhookColumns+`
		FROM server_webhooks w
		LEFT JOIN server_webhook_deliveries d ON d.id = (
			SELECT MAX(d2.id) FROM server_webhook_deliveries d2 WHERE d2.webhook_id = w.id
		) WHERE w.id = ?`, id).Scan(
		&current.ID, &current.Name, &current.URLEncrypted, &eventsJSON, &current.SecretEncrypted, &enabled,
		&current.CreatedAt, &current.UpdatedAt,
		&deliveryID, &deliveryUpdated, &deliveryStatus, &deliveryError, &deliveryCreated,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ServerWebhook{}, model.ErrNotFound
		}
		return model.ServerWebhook{}, fmt.Errorf("load server webhook for delete: %w", err)
	}
	current.Enabled = enabled != 0
	current.HasSecret = current.SecretEncrypted != ""
	_ = json.Unmarshal([]byte(eventsJSON), &current.Events)
	if deliveryID.Valid {
		status := "waiting"
		switch deliveryStatus.String {
		case "delivered":
			status = "delivered"
		case "failed", "canceled":
			status = "failed"
		}
		at := deliveryUpdated.String
		if at == "" {
			at = deliveryCreated.String
		}
		var errPtr *string
		if deliveryError.Valid && deliveryError.String != "" {
			value := deliveryError.String
			errPtr = &value
		}
		current.LastDelivery = &model.ServerWebhookLastDelivery{At: at, Status: status, Error: errPtr}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM server_webhooks WHERE id = ?`, id); err != nil {
		return model.ServerWebhook{}, fmt.Errorf("delete server webhook: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "server.webhook_deleted",
		ActorID:   optionalActorID(actorID),
		ScopeType: audit.ScopeSystem,
		Origin:    normalizeOrigin(origin),
		IPAddress: ipAddress,
		Metadata:  map[string]any{"webhookId": id, "name": current.Name},
		CreatedAt: now,
	}); err != nil {
		return model.ServerWebhook{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.ServerWebhook{}, fmt.Errorf("commit server webhook delete: %w", err)
	}
	return current, nil
}

// InsertServerWebhookEventParams carries one domain event occurrence.
type InsertServerWebhookEventParams struct {
	EventType   string
	DedupKey    string
	PayloadJSON string
	Now         time.Time
}

// InsertServerWebhookEvent durably inserts one event once (by dedup_key) and
// queues one pending delivery per currently enabled matching webhook.
func (s *Store) InsertServerWebhookEvent(ctx context.Context, params InsertServerWebhookEventParams) (int64, bool, int, error) {
	if strings.TrimSpace(params.EventType) == "" || strings.TrimSpace(params.DedupKey) == "" || params.PayloadJSON == "" {
		return 0, false, 0, model.NewError("invalid_request", "server webhook event type, dedup key, and payload are required")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	nowText := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, 0, fmt.Errorf("begin server webhook event transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`INSERT OR IGNORE INTO server_webhook_events (event_type, dedup_key, payload_json, created_at) VALUES (?, ?, ?, ?)`,
		params.EventType, params.DedupKey, params.PayloadJSON, nowText,
	)
	if err != nil {
		return 0, false, 0, fmt.Errorf("insert server webhook event: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return 0, false, 0, fmt.Errorf("resolve server webhook event insert: %w", err)
	}
	if affected == 0 {
		return 0, false, 0, nil
	}
	eventID, err := result.LastInsertId()
	if err != nil {
		return 0, false, 0, fmt.Errorf("resolve server webhook event id: %w", err)
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, events_json FROM server_webhooks WHERE is_enabled = 1 ORDER BY id ASC`)
	if err != nil {
		return 0, false, 0, fmt.Errorf("list enabled server webhooks: %w", err)
	}
	type endpointRow struct {
		id         int64
		eventsJSON string
	}
	endpoints := make([]endpointRow, 0)
	for rows.Next() {
		var endpoint endpointRow
		if err := rows.Scan(&endpoint.id, &endpoint.eventsJSON); err != nil {
			rows.Close()
			return 0, false, 0, fmt.Errorf("scan enabled server webhook: %w", err)
		}
		endpoints = append(endpoints, endpoint)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, false, 0, fmt.Errorf("iterate enabled server webhooks: %w", err)
	}
	rows.Close()
	deliveries := 0
	for _, endpoint := range endpoints {
		var events []string
		if err := json.Unmarshal([]byte(endpoint.eventsJSON), &events); err != nil {
			return 0, false, 0, fmt.Errorf("decode server webhook events: %w", err)
		}
		matched := false
		for _, event := range events {
			if event == params.EventType {
				matched = true
				break
			}
		}
		if !matched {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO server_webhook_deliveries (webhook_id, event_id, event_type, payload_json, status, attempt_count, next_attempt_at, last_error, created_at, updated_at)
			 VALUES (?, ?, ?, ?, 'pending', 0, ?, '', ?, ?)
			 ON CONFLICT(webhook_id, event_id) WHERE event_id IS NOT NULL DO NOTHING`,
			endpoint.id, eventID, params.EventType, params.PayloadJSON, nowText, nowText, nowText,
		); err != nil {
			return 0, false, 0, fmt.Errorf("insert server webhook delivery: %w", err)
		}
		deliveries++
	}
	if err := tx.Commit(); err != nil {
		return 0, false, 0, fmt.Errorf("commit server webhook event: %w", err)
	}
	return eventID, true, deliveries, nil
}

// MarkInterruptedServerWebhookTests turns leftover in-progress test deliveries
// into failed with error interrupted at server start.
func (s *Store) MarkInterruptedServerWebhookTests(ctx context.Context, now time.Time) error {
	if now.IsZero() {
		now = timeNow()
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE server_webhook_deliveries SET status = 'failed', last_error = 'interrupted', updated_at = ?
		 WHERE event_type = 'test' AND status = 'pending'`, formatTimestamp(now),
	); err != nil {
		return fmt.Errorf("mark interrupted server webhook tests: %w", err)
	}
	return nil
}

// CreateServerWebhookTestDelivery inserts a test delivery queued row.
func (s *Store) CreateServerWebhookTestDelivery(ctx context.Context, webhookID int64, payloadJSON string, now time.Time) (int64, error) {
	if now.IsZero() {
		now = timeNow()
	}
	nowText := formatTimestamp(now)
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO server_webhook_deliveries (webhook_id, event_id, event_type, payload_json, status, attempt_count, next_attempt_at, last_error, created_at, updated_at)
		 VALUES (?, NULL, 'test', ?, 'pending', 0, ?, '', ?, ?)`,
		webhookID, payloadJSON, nowText, nowText, nowText,
	)
	if err != nil {
		return 0, fmt.Errorf("insert server webhook test delivery: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("resolve server webhook test delivery id: %w", err)
	}
	return id, nil
}

// ListDueServerWebhookDeliveries returns due pending deliveries ordered by id.
// Test deliveries are synchronous and never picked up by the background queue.
func (s *Store) ListDueServerWebhookDeliveries(ctx context.Context, now time.Time, limit int) ([]model.ServerWebhookDelivery, error) {
	if limit <= 0 {
		limit = 100
	}
	if now.IsZero() {
		now = timeNow()
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, webhook_id, event_id, event_type, payload_json, status, attempt_count, last_error, next_attempt_at, created_at, updated_at
		 FROM server_webhook_deliveries
		 WHERE status = 'pending' AND event_type != 'test' AND next_attempt_at <= ?
		 ORDER BY id ASC LIMIT ?`, formatTimestamp(now), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list due server webhook deliveries: %w", err)
	}
	defer rows.Close()
	deliveries := make([]model.ServerWebhookDelivery, 0)
	for rows.Next() {
		var delivery model.ServerWebhookDelivery
		var eventID sql.NullInt64
		if err := rows.Scan(
			&delivery.ID, &delivery.WebhookID, &eventID, &delivery.EventType, &delivery.PayloadJSON,
			&delivery.Status, &delivery.AttemptCount, &delivery.LastError, &delivery.NextAttemptAt,
			&delivery.CreatedAt, &delivery.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan due server webhook delivery: %w", err)
		}
		if eventID.Valid {
			value := eventID.Int64
			delivery.EventID = &value
		}
		deliveries = append(deliveries, delivery)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate due server webhook deliveries: %w", err)
	}
	return deliveries, nil
}

// ListDueServerWebhookDeliveryWebhookIDs returns distinct webhook ids that have
// pending due non-test deliveries at now.
func (s *Store) ListDueServerWebhookDeliveryWebhookIDs(ctx context.Context, now time.Time) ([]int64, error) {
	if now.IsZero() {
		now = timeNow()
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT DISTINCT webhook_id FROM server_webhook_deliveries
		 WHERE status = 'pending' AND event_type != 'test' AND next_attempt_at <= ?
		 ORDER BY webhook_id ASC`, formatTimestamp(now),
	)
	if err != nil {
		return nil, fmt.Errorf("list due server webhook ids: %w", err)
	}
	defer rows.Close()
	ids := make([]int64, 0)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan due server webhook id: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate due server webhook ids: %w", err)
	}
	return ids, nil
}

// ListDueServerWebhookDeliveriesForWebhook returns due pending non-test
// deliveries for one webhook, excluding ids already in memory, ordered by id.
func (s *Store) ListDueServerWebhookDeliveriesForWebhook(ctx context.Context, webhookID int64, now time.Time, excluded []int64, limit int) ([]model.ServerWebhookDelivery, error) {
	if limit <= 0 {
		limit = 100
	}
	if now.IsZero() {
		now = timeNow()
	}
	query := `SELECT id, webhook_id, event_id, event_type, payload_json, status, attempt_count, last_error, next_attempt_at, created_at, updated_at
		FROM server_webhook_deliveries
		WHERE webhook_id = ? AND status = 'pending' AND event_type != 'test' AND next_attempt_at <= ?`
	args := []any{webhookID, formatTimestamp(now)}
	if len(excluded) > 0 {
		query += ` AND id NOT IN (?` + strings.Repeat(",?", len(excluded)-1) + `)`
		for _, id := range excluded {
			args = append(args, id)
		}
	}
	query += ` ORDER BY id ASC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list due server webhook deliveries: %w", err)
	}
	defer rows.Close()
	deliveries := make([]model.ServerWebhookDelivery, 0)
	for rows.Next() {
		var delivery model.ServerWebhookDelivery
		var eventID sql.NullInt64
		if err := rows.Scan(
			&delivery.ID, &delivery.WebhookID, &eventID, &delivery.EventType, &delivery.PayloadJSON,
			&delivery.Status, &delivery.AttemptCount, &delivery.LastError, &delivery.NextAttemptAt,
			&delivery.CreatedAt, &delivery.UpdatedAt,
		); err != nil {
			return nil, fmt.Errorf("scan due server webhook delivery: %w", err)
		}
		if eventID.Valid {
			value := eventID.Int64
			delivery.EventID = &value
		}
		deliveries = append(deliveries, delivery)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate due server webhook deliveries: %w", err)
	}
	return deliveries, nil
}

// GetServerWebhookDeliveryByID loads one delivery row to re-check it right
// before sending.
func (s *Store) GetServerWebhookDeliveryByID(ctx context.Context, id int64) (model.ServerWebhookDelivery, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT id, webhook_id, event_id, event_type, payload_json, status, attempt_count, last_error, next_attempt_at, created_at, updated_at
		 FROM server_webhook_deliveries WHERE id = ?`, id)
	var delivery model.ServerWebhookDelivery
	var eventID sql.NullInt64
	if err := row.Scan(
		&delivery.ID, &delivery.WebhookID, &eventID, &delivery.EventType, &delivery.PayloadJSON,
		&delivery.Status, &delivery.AttemptCount, &delivery.LastError, &delivery.NextAttemptAt,
		&delivery.CreatedAt, &delivery.UpdatedAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ServerWebhookDelivery{}, model.ErrNotFound
		}
		return model.ServerWebhookDelivery{}, fmt.Errorf("load server webhook delivery: %w", err)
	}
	if eventID.Valid {
		value := eventID.Int64
		delivery.EventID = &value
	}
	return delivery, nil
}

// CompleteServerWebhookDelivery updates one delivery status and optionally
// records a safe audit event in the same transaction.
type CompleteServerWebhookDeliveryParams struct {
	DeliveryID    int64
	Status        string
	AttemptCount  int
	NextAttemptAt time.Time
	LastError     string
	DeliveredAt   *string
	AuditAction   string
	AuditMetadata map[string]any
	Now           time.Time
}

func (s *Store) CompleteServerWebhookDelivery(ctx context.Context, params CompleteServerWebhookDeliveryParams) error {
	if params.Status != "pending" && params.Status != "delivered" && params.Status != "failed" && params.Status != "canceled" {
		return model.NewError("invalid_request", "invalid server webhook delivery status")
	}
	now := params.Now
	if now.IsZero() {
		now = timeNow()
	}
	updatedAt := formatTimestamp(now)
	nextAttempt := formatTimestamp(params.NextAttemptAt)
	var deliveredArg any
	if params.DeliveredAt != nil {
		deliveredArg = *params.DeliveredAt
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin server webhook delivery update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	result, err := tx.ExecContext(ctx,
		`UPDATE server_webhook_deliveries SET status = ?, attempt_count = ?, next_attempt_at = ?, last_error = ?,
		 delivered_at = ?, updated_at = ? WHERE id = ?`,
		params.Status, params.AttemptCount, nextAttempt, params.LastError, deliveredArg, updatedAt, params.DeliveryID,
	)
	if err != nil {
		return fmt.Errorf("update server webhook delivery: %w", err)
	}
	if affected, _ := result.RowsAffected(); affected == 0 {
		return model.ErrNotFound
	}
	if params.AuditAction != "" {
		metadata := map[string]any{}
		for key, value := range params.AuditMetadata {
			metadata[key] = value
		}
		if err := audit.Record(ctx, tx, audit.Event{
			Action:    params.AuditAction,
			ScopeType: audit.ScopeSystem,
			Origin:    audit.OriginAPI,
			Metadata:  metadata,
			CreatedAt: now,
		}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit server webhook delivery update: %w", err)
	}
	return nil
}
