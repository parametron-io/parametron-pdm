package service

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"sort"
	"strings"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

const (
	// AuditEventLimitMax bounds optional JSON audit query pagination.
	AuditEventLimitMax = 1000
	// NotificationObservationLimitMax bounds operator outbox/delivery pages.
	NotificationObservationLimitMax = 200
	// NotificationDeliveryMaxAttempts mirrors external delivery retry bounds.
	NotificationDeliveryMaxAttempts = 3
)

// AuditEventQuery carries deterministic project audit filters/pagination.
type AuditEventQuery struct {
	Action    string
	ScopeType string
	ScopeID   *int64
	Limit     int
	Offset    int
}

func normalizeAuditEventQuery(query AuditEventQuery) (AuditEventQuery, error) {
	normalized := AuditEventQuery{
		Action:  strings.TrimSpace(query.Action),
		ScopeID: query.ScopeID,
		Limit:   query.Limit,
		Offset:  query.Offset,
	}
	if len(normalized.Action) > 128 || strings.ContainsAny(normalized.Action, "\r\n\x00") {
		return AuditEventQuery{}, model.NewError("invalid_request", "action filter is invalid")
	}
	scopeType := strings.ToLower(strings.TrimSpace(query.ScopeType))
	switch scopeType {
	case "", "all":
		normalized.ScopeType = ""
	case "project", "repo":
		normalized.ScopeType = scopeType
	default:
		return AuditEventQuery{}, model.NewError("invalid_request", "scope must be all, project, or repo")
	}
	if normalized.ScopeID != nil && *normalized.ScopeID <= 0 {
		return AuditEventQuery{}, model.NewError("invalid_request", "scope_id must be a positive integer")
	}
	if normalized.Limit < 0 || normalized.Limit > AuditEventLimitMax {
		return AuditEventQuery{}, model.NewError("invalid_request", "limit must be between 1 and 1000")
	}
	if normalized.Offset < 0 {
		return AuditEventQuery{}, model.NewError("invalid_request", "offset must be zero or positive")
	}
	return normalized, nil
}

func (s *Service) authorizeProjectAudit(ctx context.Context, actor model.User, projectSlug string) (model.Project, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return model.Project{}, err
	}
	if !access.Visible || !access.allowsIgnoringArchive(PermissionPolicyAdmin) {
		return model.Project{}, model.ErrForbidden
	}
	return project, nil
}

// QueryProjectAuditEvents returns filtered/paginated project+repo audit events
// in ascending id order and the total matching count.
func (s *Service) QueryProjectAuditEvents(ctx context.Context, actor model.User, projectSlug string, query AuditEventQuery) ([]model.AuditEvent, int, error) {
	project, err := s.authorizeProjectAudit(ctx, actor, projectSlug)
	if err != nil {
		return nil, 0, err
	}
	normalized, err := normalizeAuditEventQuery(query)
	if err != nil {
		return nil, 0, err
	}
	events, total, err := s.store.ListProjectAuditEventsFiltered(ctx, project.ID, store.AuditEventFilter{
		Action: normalized.Action, ScopeType: normalized.ScopeType, ScopeID: normalized.ScopeID,
		Limit: normalized.Limit, Offset: normalized.Offset,
	})
	if err != nil {
		return nil, 0, model.NewError("storage_failed", "list project audit events failed")
	}
	if events == nil {
		events = []model.AuditEvent{}
	}
	return events, total, nil
}

// StreamProjectAuditEvents authorizes and streams filtered project audit events
// in ascending id order. start is invoked after authorization/validation and
// before the first row so HTTP handlers can commit JSONL response headers.
func (s *Service) StreamProjectAuditEvents(
	ctx context.Context,
	actor model.User,
	projectSlug string,
	query AuditEventQuery,
	start func() error,
	emit func(model.AuditEvent) error,
) error {
	project, err := s.authorizeProjectAudit(ctx, actor, projectSlug)
	if err != nil {
		return err
	}
	normalized, err := normalizeAuditEventQuery(query)
	if err != nil {
		return err
	}
	if start != nil {
		if err := start(); err != nil {
			return err
		}
	}
	if emit == nil {
		return model.NewError("invalid_request", "audit event emitter is required")
	}
	var emitErr error
	wrappedEmit := func(event model.AuditEvent) error {
		if err := emit(event); err != nil {
			emitErr = err
			return err
		}
		return nil
	}
	err = s.store.StreamProjectAuditEvents(ctx, project.ID, store.AuditEventFilter{
		Action: normalized.Action, ScopeType: normalized.ScopeType, ScopeID: normalized.ScopeID,
		Limit: normalized.Limit, Offset: normalized.Offset,
	}, wrappedEmit)
	if emitErr != nil {
		return emitErr
	}
	if err == nil {
		return nil
	}
	if model.Code(err) != "" || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return model.NewError("storage_failed", "stream project audit events failed")
}

// NotificationOutboxQuery filters operator outbox observations.
type NotificationOutboxQuery struct {
	Status     string
	EventType  string
	EndpointID int64
	Limit      int
	Offset     int
}

// NotificationDeliveryQuery filters operator delivery observations.
type NotificationDeliveryQuery struct {
	Status          string
	EventType       string
	EndpointID      int64
	EndpointSlug    string
	OutboxID        int64
	RecipientUserID int64
	Limit           int
	Offset          int
}

func (s *Service) authorizeNotificationObservability(ctx context.Context, actor model.User, projectSlug string) (model.Project, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return model.Project{}, err
	}
	if !access.Visible || (!access.allows(PermissionNotificationsManage) && !access.allowsIgnoringArchive(PermissionPolicyAdmin)) {
		return model.Project{}, model.ErrForbidden
	}
	return project, nil
}

func normalizeObservationLimit(limit, offset int) (int, int, error) {
	if limit < 0 || limit > NotificationObservationLimitMax {
		return 0, 0, model.NewError("invalid_request", "limit must be between 1 and 200")
	}
	if limit == 0 {
		limit = 50
	}
	if offset < 0 {
		return 0, 0, model.NewError("invalid_request", "offset must be zero or positive")
	}
	return limit, offset, nil
}

func validateEventTypeFilter(eventType string) (string, error) {
	trimmed := strings.TrimSpace(eventType)
	if len(trimmed) > 128 || strings.ContainsAny(trimmed, "\r\n\x00") {
		return "", model.NewError("invalid_request", "event_type filter is invalid")
	}
	return trimmed, nil
}

// ListNotificationOutboxObservations returns bounded, redacted project outbox
// observations under project visibility + notifications:manage/policy:admin.
func (s *Service) ListNotificationOutboxObservations(ctx context.Context, actor model.User, projectSlug string, query NotificationOutboxQuery) (model.NotificationOutboxObservationList, error) {
	project, err := s.authorizeNotificationObservability(ctx, actor, projectSlug)
	if err != nil {
		return model.NotificationOutboxObservationList{}, err
	}
	limit, offset, err := normalizeObservationLimit(query.Limit, query.Offset)
	if err != nil {
		return model.NotificationOutboxObservationList{}, err
	}
	status := strings.ToLower(strings.TrimSpace(query.Status))
	switch status {
	case "", "pending", "dispatched", "failed":
	default:
		return model.NotificationOutboxObservationList{}, model.NewError("invalid_request", "status must be pending, dispatched, or failed")
	}
	eventType, err := validateEventTypeFilter(query.EventType)
	if err != nil {
		return model.NotificationOutboxObservationList{}, err
	}
	if query.EndpointID < 0 {
		return model.NotificationOutboxObservationList{}, model.NewError("invalid_request", "endpoint_id must be a positive integer")
	}
	items, total, err := s.store.ListNotificationOutboxObservations(ctx, project.ID, store.NotificationOutboxFilter{
		Status: status, EventType: eventType, EndpointID: query.EndpointID, Limit: limit, Offset: offset,
	})
	if err != nil {
		return model.NotificationOutboxObservationList{}, model.NewError("storage_failed", "list notification outbox observations failed")
	}
	for i := range items {
		items[i].Payload = redactNotificationPayload(items[i].PayloadJSON)
		items[i].PayloadJSON = ""
		code, safeError := redactObservabilityError(items[i].LastError)
		items[i].FailureCode = code
		items[i].LastError = safeError
	}
	if items == nil {
		items = []model.NotificationOutboxObservation{}
	}
	return model.NotificationOutboxObservationList{Outbox: items, Total: total, Limit: limit, Offset: offset}, nil
}

// ListNotificationDeliveriesObservations returns bounded, redacted project
// delivery observations with attempt/terminal/retry metadata and audit links.
func (s *Service) ListNotificationDeliveriesObservations(ctx context.Context, actor model.User, projectSlug string, query NotificationDeliveryQuery) (model.NotificationDeliveryObservationList, error) {
	project, err := s.authorizeNotificationObservability(ctx, actor, projectSlug)
	if err != nil {
		return model.NotificationDeliveryObservationList{}, err
	}
	limit, offset, err := normalizeObservationLimit(query.Limit, query.Offset)
	if err != nil {
		return model.NotificationDeliveryObservationList{}, err
	}
	status := strings.ToLower(strings.TrimSpace(query.Status))
	switch status {
	case "", "pending", "delivered", "failed":
	default:
		return model.NotificationDeliveryObservationList{}, model.NewError("invalid_request", "status must be pending, delivered, or failed")
	}
	eventType, err := validateEventTypeFilter(query.EventType)
	if err != nil {
		return model.NotificationDeliveryObservationList{}, err
	}
	endpointSlug := strings.TrimSpace(query.EndpointSlug)
	if endpointSlug != "" {
		if err := model.ValidateSlug(endpointSlug); err != nil {
			return model.NotificationDeliveryObservationList{}, model.NewError("invalid_request", "endpoint slug is invalid")
		}
	}
	if query.EndpointID < 0 || query.OutboxID < 0 || query.RecipientUserID < 0 {
		return model.NotificationDeliveryObservationList{}, model.NewError("invalid_request", "id filters must be positive integers")
	}
	items, total, err := s.store.ListNotificationDeliveryObservations(ctx, project.ID, store.NotificationDeliveryFilter{
		Status: status, EventType: eventType, EndpointID: query.EndpointID, EndpointSlug: endpointSlug,
		OutboxID: query.OutboxID, RecipientUserID: query.RecipientUserID, Limit: limit, Offset: offset,
	})
	if err != nil {
		return model.NotificationDeliveryObservationList{}, model.NewError("storage_failed", "list notification delivery observations failed")
	}
	for i := range items {
		items[i].Payload = redactNotificationPayload(items[i].PayloadJSON)
		items[i].PayloadJSON = ""
		items[i].Terminal = items[i].Status != "pending"
		items[i].MaxAttempts = NotificationDeliveryMaxAttempts
		code, safeError := redactObservabilityError(items[i].LastError)
		items[i].FailureCode = code
		items[i].LastError = safeError
	}
	if items == nil {
		items = []model.NotificationDeliveryObservation{}
	}
	return model.NotificationDeliveryObservationList{Deliveries: items, Total: total, Limit: limit, Offset: offset}, nil
}

var classifiedErrorCodePattern = regexp.MustCompile(`^((?:webhook|smtp|delivery)_[a-z0-9_]+):`)
var statusErrorPattern = regexp.MustCompile(`^webhook returned status ([0-9]{3})$`)

var safeDeliveryErrors = map[string]string{
	"webhook returned non-success status": "webhook_http_status",
	"recipient email unavailable":         "recipient_email_unavailable",
	"endpoint disabled":                   "endpoint_disabled",
	"endpoint configuration unavailable":  "endpoint_configuration_unavailable",
	"unsupported endpoint target type":    "unsupported_endpoint_target_type",
	"delivery failed":                     "delivery_failed",
}

func redactObservabilityError(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	if match := classifiedErrorCodePattern.FindStringSubmatch(trimmed); match != nil {
		// Classified transport errors expose only the stable failure code.
		return match[1], match[1]
	}
	if match := statusErrorPattern.FindStringSubmatch(trimmed); match != nil {
		return "webhook_http_status", "webhook returned status " + match[1]
	}
	if code, ok := safeDeliveryErrors[trimmed]; ok {
		return code, trimmed
	}
	return "delivery_failed", "delivery failed"
}

func sensitivePayloadKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	for _, marker := range []string{
		"secret", "password", "passwd", "token", "authorization", "credential",
		"private_key", "api_key", "apikey", "cookie", "config", "url", "endpoint",
		"webhook", "smtp", "host", "email", "username", "recipient",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

func redactPayloadValue(value any, depth int) any {
	if depth > 6 {
		return "[TRUNCATED]"
	}
	switch typed := value.(type) {
	case map[string]any:
		result := make(map[string]any, len(typed))
		keys := make([]string, 0, len(typed))
		for key := range typed {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for i, key := range keys {
			if i >= 64 {
				result["__truncated__"] = true
				break
			}
			if sensitivePayloadKey(key) {
				result[key] = "[REDACTED]"
				continue
			}
			result[key] = redactPayloadValue(typed[key], depth+1)
		}
		return result
	case []any:
		limit := len(typed)
		if limit > 50 {
			limit = 50
		}
		result := make([]any, 0, limit)
		for i := 0; i < limit; i++ {
			result = append(result, redactPayloadValue(typed[i], depth+1))
		}
		return result
	case string:
		if strings.Contains(typed, "://") {
			return "[REDACTED_URL]"
		}
		if strings.Contains(strings.ToLower(typed), "bearer ") || strings.Contains(strings.ToLower(typed), "secret=") ||
			strings.Contains(strings.ToLower(typed), "token=") || strings.Contains(strings.ToLower(typed), "password=") {
			return "[REDACTED]"
		}
		if len(typed) > 512 {
			return typed[:512] + "[TRUNCATED]"
		}
		return typed
	case float64, bool, nil:
		return typed
	default:
		return "[REDACTED]"
	}
}

func redactNotificationPayload(raw string) map[string]any {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return map[string]any{}
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return map[string]any{"redacted": true}
	}
	redacted := redactPayloadValue(parsed, 0)
	if object, ok := redacted.(map[string]any); ok {
		return object
	}
	return map[string]any{"payload": redacted}
}
