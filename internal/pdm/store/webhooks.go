package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

// CreateWebhookEndpointParams carries inputs for creating one endpoint.
type CreateWebhookEndpointParams struct {
	ProjectID       int64
	Slug            string
	TargetType      string
	ConfigEncrypted string
	SecretEncrypted string
	Enabled         bool
	ActorID         int64
	Origin          audit.Origin
	IPAddress       string
	Now             time.Time
}

// CreateWebhookEndpoint inserts one endpoint and records safe audit metadata.
func (s *Store) CreateWebhookEndpoint(ctx context.Context, params CreateWebhookEndpointParams) (model.WebhookEndpoint, error) {
	if params.ProjectID <= 0 || strings.TrimSpace(params.Slug) == "" || strings.TrimSpace(params.TargetType) == "" {
		return model.WebhookEndpoint{}, model.ErrInvalidWebhookEndpoint
	}
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	timestamp := formatTimestamp(now)
	enabled := 0
	if params.Enabled {
		enabled = 1
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WebhookEndpoint{}, fmt.Errorf("begin endpoint transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var projectFound int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM projects WHERE id = ?`, params.ProjectID).Scan(&projectFound); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WebhookEndpoint{}, model.ErrNotFound
		}
		return model.WebhookEndpoint{}, fmt.Errorf("check endpoint project: %w", err)
	}
	result, err := tx.ExecContext(ctx,
		`INSERT INTO webhook_endpoints (project_id, slug, target_type, url_or_config_encrypted, secret_encrypted, is_enabled, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		params.ProjectID, params.Slug, params.TargetType, params.ConfigEncrypted, params.SecretEncrypted, enabled, timestamp, timestamp,
	)
	if err != nil {
		if isUniqueConstraint(err) {
			return model.WebhookEndpoint{}, model.ErrWebhookEndpointExists
		}
		return model.WebhookEndpoint{}, fmt.Errorf("insert webhook endpoint: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return model.WebhookEndpoint{}, fmt.Errorf("resolve webhook endpoint id: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "webhook_endpoint.created",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeProject,
		ScopeID:   audit.Ptr(params.ProjectID),
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"endpointId": id,
			"slug":       params.Slug,
			"targetType": params.TargetType,
			"enabled":    params.Enabled,
			"hasSecret":  params.SecretEncrypted != "",
		},
		CreatedAt: now,
	}); err != nil {
		return model.WebhookEndpoint{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WebhookEndpoint{}, fmt.Errorf("commit webhook endpoint: %w", err)
	}
	return model.WebhookEndpoint{
		ID: id, ProjectID: params.ProjectID, Slug: params.Slug, TargetType: params.TargetType,
		Enabled: params.Enabled, HasSecret: params.SecretEncrypted != "",
		CreatedAt: timestamp, UpdatedAt: timestamp,
		ConfigEncrypted: params.ConfigEncrypted, SecretEncrypted: params.SecretEncrypted,
	}, nil
}

func normalizeOrigin(origin audit.Origin) audit.Origin {
	switch origin {
	case audit.OriginStudio, audit.OriginRunner, audit.OriginAPI:
		return origin
	default:
		return audit.OriginAPI
	}
}

const webhookEndpointColumns = `id, project_id, slug, target_type, url_or_config_encrypted, secret_encrypted, is_enabled, created_at, updated_at`

func scanWebhookEndpoint(row scanner) (model.WebhookEndpoint, error) {
	var endpoint model.WebhookEndpoint
	var enabled int
	if err := row.Scan(
		&endpoint.ID, &endpoint.ProjectID, &endpoint.Slug, &endpoint.TargetType,
		&endpoint.ConfigEncrypted, &endpoint.SecretEncrypted, &enabled,
		&endpoint.CreatedAt, &endpoint.UpdatedAt,
	); err != nil {
		return model.WebhookEndpoint{}, err
	}
	endpoint.Enabled = enabled != 0
	endpoint.HasSecret = endpoint.SecretEncrypted != ""
	return endpoint, nil
}

// ListWebhookEndpoints lists project endpoints in deterministic ascending id order.
func (s *Store) ListWebhookEndpoints(ctx context.Context, projectID int64, limit, offset int) ([]model.WebhookEndpoint, int, error) {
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
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM webhook_endpoints WHERE project_id = ?`, projectID).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count webhook endpoints: %w", err)
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+webhookEndpointColumns+` FROM webhook_endpoints WHERE project_id = ? ORDER BY id ASC LIMIT ? OFFSET ?`,
		projectID, limit, offset,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list webhook endpoints: %w", err)
	}
	defer rows.Close()
	endpoints := make([]model.WebhookEndpoint, 0)
	for rows.Next() {
		endpoint, err := scanWebhookEndpoint(rows)
		if err != nil {
			return nil, 0, fmt.Errorf("scan webhook endpoint: %w", err)
		}
		endpoints = append(endpoints, endpoint)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate webhook endpoints: %w", err)
	}
	return endpoints, total, nil
}

// GetWebhookEndpointBySlug loads one endpoint for a project.
func (s *Store) GetWebhookEndpointBySlug(ctx context.Context, projectID int64, slug string) (model.WebhookEndpoint, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+webhookEndpointColumns+` FROM webhook_endpoints WHERE project_id = ? AND slug = ?`, projectID, slug,
	)
	endpoint, err := scanWebhookEndpoint(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WebhookEndpoint{}, model.ErrWebhookEndpointNotFound
		}
		return model.WebhookEndpoint{}, fmt.Errorf("load webhook endpoint: %w", err)
	}
	return endpoint, nil
}

// GetWebhookEndpointByID loads one endpoint by database id.
func (s *Store) GetWebhookEndpointByID(ctx context.Context, projectID, endpointID int64) (model.WebhookEndpoint, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT `+webhookEndpointColumns+` FROM webhook_endpoints WHERE project_id = ? AND id = ?`, projectID, endpointID,
	)
	endpoint, err := scanWebhookEndpoint(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WebhookEndpoint{}, model.ErrWebhookEndpointNotFound
		}
		return model.WebhookEndpoint{}, fmt.Errorf("load webhook endpoint by id: %w", err)
	}
	return endpoint, nil
}

// ListEnabledWebhookEndpoints returns enabled endpoints ordered by ascending id.
func (s *Store) ListEnabledWebhookEndpoints(ctx context.Context, projectID int64) ([]model.WebhookEndpoint, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+webhookEndpointColumns+` FROM webhook_endpoints WHERE project_id = ? AND is_enabled = 1 ORDER BY id ASC`, projectID,
	)
	if err != nil {
		return nil, fmt.Errorf("list enabled webhook endpoints: %w", err)
	}
	defer rows.Close()
	endpoints := make([]model.WebhookEndpoint, 0)
	for rows.Next() {
		endpoint, err := scanWebhookEndpoint(rows)
		if err != nil {
			return nil, fmt.Errorf("scan enabled webhook endpoint: %w", err)
		}
		endpoints = append(endpoints, endpoint)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate enabled webhook endpoints: %w", err)
	}
	return endpoints, nil
}

// UpdateWebhookEndpointParams carries optional encrypted/config/enabled updates.
type UpdateWebhookEndpointParams struct {
	ProjectID       int64
	Slug            string
	ConfigEncrypted *string
	SecretEncrypted *string
	Enabled         *bool
	ActorID         int64
	Origin          audit.Origin
	IPAddress       string
	Now             time.Time
}

// UpdateWebhookEndpoint updates config/secret/enabled and audits field names only.
func (s *Store) UpdateWebhookEndpoint(ctx context.Context, params UpdateWebhookEndpointParams) (model.WebhookEndpoint, error) {
	if params.ConfigEncrypted == nil && params.SecretEncrypted == nil && params.Enabled == nil {
		return model.WebhookEndpoint{}, model.NewError("invalid_request", "at least one endpoint field must be updated")
	}
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	updatedAt := formatTimestamp(now)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WebhookEndpoint{}, fmt.Errorf("begin endpoint update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx,
		`SELECT `+webhookEndpointColumns+` FROM webhook_endpoints WHERE project_id = ? AND slug = ?`, params.ProjectID, params.Slug,
	)
	current, err := scanWebhookEndpoint(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WebhookEndpoint{}, model.ErrWebhookEndpointNotFound
		}
		return model.WebhookEndpoint{}, fmt.Errorf("load webhook endpoint for update: %w", err)
	}
	changed := make([]string, 0, 3)
	if params.ConfigEncrypted != nil {
		current.ConfigEncrypted = *params.ConfigEncrypted
		changed = append(changed, "config")
	}
	if params.SecretEncrypted != nil {
		current.SecretEncrypted = *params.SecretEncrypted
		changed = append(changed, "secret")
	}
	if params.Enabled != nil {
		current.Enabled = *params.Enabled
		changed = append(changed, "enabled")
	}
	current.UpdatedAt = updatedAt
	current.HasSecret = current.SecretEncrypted != ""
	sort.Strings(changed)
	enabled := 0
	if current.Enabled {
		enabled = 1
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE webhook_endpoints SET url_or_config_encrypted = ?, secret_encrypted = ?, is_enabled = ?, updated_at = ?
		 WHERE id = ? AND project_id = ?`,
		current.ConfigEncrypted, current.SecretEncrypted, enabled, updatedAt, current.ID, params.ProjectID,
	); err != nil {
		return model.WebhookEndpoint{}, fmt.Errorf("update webhook endpoint: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "webhook_endpoint.updated",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeProject,
		ScopeID:   audit.Ptr(params.ProjectID),
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"endpointId":    current.ID,
			"slug":          current.Slug,
			"targetType":    current.TargetType,
			"changedFields": changed,
			"enabled":       current.Enabled,
			"hasSecret":     current.HasSecret,
		},
		CreatedAt: now,
	}); err != nil {
		return model.WebhookEndpoint{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WebhookEndpoint{}, fmt.Errorf("commit endpoint update: %w", err)
	}
	return current, nil
}

// DeleteWebhookEndpointParams carries endpoint deletion inputs.
type DeleteWebhookEndpointParams struct {
	ProjectID int64
	Slug      string
	ActorID   int64
	Origin    audit.Origin
	IPAddress string
	Now       time.Time
}

// DeleteWebhookEndpoint removes an endpoint (cascading deliveries) and audits it.
func (s *Store) DeleteWebhookEndpoint(ctx context.Context, params DeleteWebhookEndpointParams) (model.WebhookEndpoint, error) {
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.WebhookEndpoint{}, fmt.Errorf("begin endpoint delete: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	row := tx.QueryRowContext(ctx,
		`SELECT `+webhookEndpointColumns+` FROM webhook_endpoints WHERE project_id = ? AND slug = ?`, params.ProjectID, params.Slug,
	)
	endpoint, err := scanWebhookEndpoint(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WebhookEndpoint{}, model.ErrWebhookEndpointNotFound
		}
		return model.WebhookEndpoint{}, fmt.Errorf("load endpoint for delete: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM webhook_endpoints WHERE id = ? AND project_id = ?`, endpoint.ID, params.ProjectID); err != nil {
		return model.WebhookEndpoint{}, fmt.Errorf("delete webhook endpoint: %w", err)
	}
	if err := audit.Record(ctx, tx, audit.Event{
		Action:    "webhook_endpoint.deleted",
		ActorID:   optionalActorID(params.ActorID),
		ScopeType: audit.ScopeProject,
		ScopeID:   audit.Ptr(params.ProjectID),
		Origin:    normalizeOrigin(params.Origin),
		IPAddress: params.IPAddress,
		Metadata: map[string]any{
			"endpointId": endpoint.ID,
			"slug":       endpoint.Slug,
			"targetType": endpoint.TargetType,
		},
		CreatedAt: now,
	}); err != nil {
		return model.WebhookEndpoint{}, err
	}
	if err := tx.Commit(); err != nil {
		return model.WebhookEndpoint{}, fmt.Errorf("commit endpoint delete: %w", err)
	}
	return endpoint, nil
}

// CreateNotificationDeliveryParams is one delivery row created with outbox dispatch.
type CreateNotificationDeliveryParams struct {
	ProjectID       int64
	OutboxID        int64
	EndpointID      int64
	RecipientUserID *int64
	EventType       string
	RuleName        string
	PayloadJSON     string
	Now             time.Time
}

const notificationDeliveryColumns = `id, project_id, outbox_id, endpoint_id, recipient_user_id, event_type, rule_name, payload_json, status, attempt_count, next_attempt_at, last_error, delivered_at, created_at, updated_at`

func scanNotificationDelivery(row scanner) (model.NotificationDelivery, error) {
	var delivery model.NotificationDelivery
	var recipient sql.NullInt64
	var deliveredAt sql.NullString
	if err := row.Scan(
		&delivery.ID, &delivery.ProjectID, &delivery.OutboxID, &delivery.EndpointID,
		&recipient, &delivery.EventType, &delivery.RuleName, &delivery.PayloadJSON,
		&delivery.Status, &delivery.AttemptCount, &delivery.NextAttemptAt,
		&delivery.LastError, &deliveredAt, &delivery.CreatedAt, &delivery.UpdatedAt,
	); err != nil {
		return model.NotificationDelivery{}, err
	}
	if recipient.Valid {
		value := recipient.Int64
		delivery.RecipientUserID = &value
	}
	if deliveredAt.Valid {
		value := deliveredAt.String
		delivery.DeliveredAt = &value
	}
	return delivery, nil
}

// ListDueNotificationDeliveries returns pending deliveries due at now ordered by id.
func (s *Store) ListDueNotificationDeliveries(ctx context.Context, now time.Time, limit int) ([]model.NotificationDelivery, error) {
	if limit <= 0 {
		limit = 100
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT `+notificationDeliveryColumns+` FROM notification_deliveries
		 WHERE status = 'pending' AND next_attempt_at <= ? ORDER BY id ASC LIMIT ?`,
		formatTimestamp(now), limit,
	)
	if err != nil {
		return nil, fmt.Errorf("list due notification deliveries: %w", err)
	}
	defer rows.Close()
	deliveries := make([]model.NotificationDelivery, 0)
	for rows.Next() {
		delivery, err := scanNotificationDelivery(rows)
		if err != nil {
			return nil, fmt.Errorf("scan notification delivery: %w", err)
		}
		deliveries = append(deliveries, delivery)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate notification deliveries: %w", err)
	}
	return deliveries, nil
}

// CompleteNotificationDeliveryParams updates delivery status/retry metadata and
// optionally records a safe audit event in the same transaction.
type CompleteNotificationDeliveryParams struct {
	DeliveryID    int64
	ProjectID     int64
	Status        string
	AttemptCount  int
	NextAttemptAt time.Time
	LastError     string
	DeliveredAt   *string
	AuditAction   string
	AuditMetadata map[string]any
	Now           time.Time
}

// CompleteNotificationDelivery updates one delivery row and audits the result.
func (s *Store) CompleteNotificationDelivery(ctx context.Context, params CompleteNotificationDeliveryParams) error {
	now := params.Now
	if now.IsZero() {
		now = time.Now().UTC()
	}
	updatedAt := formatTimestamp(now)
	nextAttempt := formatTimestamp(params.NextAttemptAt)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delivery update: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var deliveredArg any
	if params.DeliveredAt != nil {
		deliveredArg = *params.DeliveredAt
	}
	result, err := tx.ExecContext(ctx,
		`UPDATE notification_deliveries SET status = ?, attempt_count = ?, next_attempt_at = ?, last_error = ?,
		 delivered_at = ?, updated_at = ? WHERE id = ? AND project_id = ?`,
		params.Status, params.AttemptCount, nextAttempt, params.LastError, deliveredArg, updatedAt,
		params.DeliveryID, params.ProjectID,
	)
	if err != nil {
		return fmt.Errorf("update notification delivery: %w", err)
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
			ScopeType: audit.ScopeProject,
			ScopeID:   audit.Ptr(params.ProjectID),
			Origin:    audit.OriginAPI,
			Metadata:  metadata,
			CreatedAt: now,
		}); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delivery update: %w", err)
	}
	return nil
}
