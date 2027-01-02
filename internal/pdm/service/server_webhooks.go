package service

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

const (
	adminWebhookNameMax          = 80
	adminWebhookSecretMax        = 4096
	adminWebhookTestTimeout      = 20 * time.Second
	serverWebhookPerWebhookLimit = 4
	serverWebhookQueueBatch      = 200
	serverWebhookDeliveryTimeout = defaultWebhookTimeout + 10*time.Second
)

// CreateAdminWebhookInput is the admin create request input.
type CreateAdminWebhookInput struct {
	Name    string
	URL     string
	Events  []string
	Secret  string
	Enabled *bool
}

// UpdateAdminWebhookInput is the admin PATCH input. SecretSet distinguishes
// omitted (keep) from null (clear); Secret non-nil sets a new secret.
type UpdateAdminWebhookInput struct {
	Name      *string
	URL       *string
	Events    *[]string
	SecretSet bool
	Secret    *string
	Enabled   *bool
}

func validateAdminWebhookName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" || utf8.RuneCountInString(name) > adminWebhookNameMax || strings.ContainsAny(name, "\r\n\x00") {
		return "", model.NewErrorWithDetails("invalid_request", "name must be 1 to 80 characters", map[string]any{"field": "name"})
	}
	return name, nil
}

func normalizeAdminWebhookEvents(events []string) ([]string, error) {
	if len(events) == 0 {
		return nil, model.NewError("invalid_events", "events must contain at least one of pr.opened, pr.merged, issue.opened, job.failed")
	}
	seen := map[string]bool{}
	normalized := make([]string, 0, len(events))
	for _, raw := range events {
		event := strings.TrimSpace(raw)
		if !model.IsAllowedServerWebhookEvent(event) {
			return nil, model.NewErrorWithDetails("invalid_events", "events must contain at least one of pr.opened, pr.merged, issue.opened, job.failed", map[string]any{"event": raw})
		}
		if !seen[event] {
			seen[event] = true
			normalized = append(normalized, event)
		}
	}
	sort.Strings(normalized)
	return normalized, nil
}

func (s *Service) validateAdminWebhookURL(raw string) (string, error) {
	parsed, err := validateWebhookURLPolicy(raw, s.notificationPolicy)
	if err != nil {
		code := deliveryFailureCode(err)
		return "", model.NewErrorWithDetails("invalid_webhook_endpoint", "webhook url is not allowed by egress policy", map[string]any{"failure_code": code})
	}
	return parsed.String(), nil
}

func (s *Service) sanitizeServerWebhook(webhook model.ServerWebhook) (model.ServerWebhook, error) {
	url, err := s.decryptNotificationValue(webhook.URLEncrypted)
	if err != nil {
		return model.ServerWebhook{}, model.NewError("storage_failed", "decrypt server webhook url failed")
	}
	webhook.URL = url
	webhook.HasSecret = webhook.SecretEncrypted != ""
	webhook.URLEncrypted = ""
	webhook.SecretEncrypted = ""
	if webhook.Events == nil {
		webhook.Events = []string{}
	}
	return webhook, nil
}

// ListAdminWebhooks returns all server-wide webhooks (admin only).
func (s *Service) ListAdminWebhooks(ctx context.Context, actor model.User) (model.AdminWebhookList, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminWebhookList{}, model.ErrForbidden
	}
	stored, err := s.store.ListServerWebhooks(ctx)
	if err != nil {
		return model.AdminWebhookList{}, model.NewError("storage_failed", "list server webhooks failed")
	}
	webhooks := make([]model.ServerWebhook, 0, len(stored))
	for _, webhook := range stored {
		clean, err := s.sanitizeServerWebhook(webhook)
		if err != nil {
			return model.AdminWebhookList{}, err
		}
		webhooks = append(webhooks, clean)
	}
	return model.AdminWebhookList{Webhooks: webhooks}, nil
}

// CreateAdminWebhook creates one server-wide webhook.
func (s *Service) CreateAdminWebhook(ctx context.Context, actor model.User, input CreateAdminWebhookInput, meta RequestMeta) (model.ServerWebhook, error) {
	if !actor.IsInstanceAdmin {
		return model.ServerWebhook{}, model.ErrForbidden
	}
	name, err := validateAdminWebhookName(input.Name)
	if err != nil {
		return model.ServerWebhook{}, err
	}
	url, err := s.validateAdminWebhookURL(input.URL)
	if err != nil {
		return model.ServerWebhook{}, err
	}
	events, err := normalizeAdminWebhookEvents(input.Events)
	if err != nil {
		return model.ServerWebhook{}, err
	}
	if len(input.Secret) > adminWebhookSecretMax {
		return model.ServerWebhook{}, model.NewErrorWithDetails("invalid_webhook_endpoint", "secret must be at most 4096 characters", map[string]any{"field": "secret"})
	}
	urlEncrypted, err := s.encryptNotificationValue(url)
	if err != nil {
		return model.ServerWebhook{}, model.NewError("storage_failed", "encrypt server webhook url failed")
	}
	secretEncrypted, err := s.encryptNotificationValue(input.Secret)
	if err != nil {
		return model.ServerWebhook{}, model.NewError("storage_failed", "encrypt server webhook secret failed")
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	now := time.Now().UTC()
	created, err := s.store.CreateServerWebhook(ctx, store.CreateServerWebhookParams{
		Name: name, URLEncrypted: urlEncrypted, Events: events, SecretEncrypted: secretEncrypted,
		Enabled: enabled, ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		if model.Code(err) != "" {
			return model.ServerWebhook{}, err
		}
		return model.ServerWebhook{}, model.NewError("storage_failed", "create server webhook failed")
	}
	return s.sanitizeServerWebhook(created)
}

// UpdateAdminWebhook patches one server-wide webhook.
func (s *Service) UpdateAdminWebhook(ctx context.Context, actor model.User, id int64, input UpdateAdminWebhookInput, meta RequestMeta) (model.ServerWebhook, error) {
	if !actor.IsInstanceAdmin {
		return model.ServerWebhook{}, model.ErrForbidden
	}
	if id <= 0 {
		return model.ServerWebhook{}, model.ErrNotFound
	}
	if input.Name == nil && input.URL == nil && input.Events == nil && !input.SecretSet && input.Enabled == nil {
		return model.ServerWebhook{}, model.NewError("invalid_request", "at least one field must be updated")
	}
	params := store.UpdateServerWebhookParams{
		ID: id, ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	}
	if input.Name != nil {
		name, err := validateAdminWebhookName(*input.Name)
		if err != nil {
			return model.ServerWebhook{}, err
		}
		params.Name = &name
	}
	if input.URL != nil {
		url, err := s.validateAdminWebhookURL(*input.URL)
		if err != nil {
			return model.ServerWebhook{}, err
		}
		encrypted, err := s.encryptNotificationValue(url)
		if err != nil {
			return model.ServerWebhook{}, model.NewError("storage_failed", "encrypt server webhook url failed")
		}
		params.URLEncrypted = &encrypted
	}
	if input.Events != nil {
		events, err := normalizeAdminWebhookEvents(*input.Events)
		if err != nil {
			return model.ServerWebhook{}, err
		}
		params.Events = &events
	}
	if input.SecretSet {
		secret := ""
		if input.Secret != nil {
			if len(*input.Secret) > adminWebhookSecretMax {
				return model.ServerWebhook{}, model.NewErrorWithDetails("invalid_webhook_endpoint", "secret must be at most 4096 characters", map[string]any{"field": "secret"})
			}
			secret = *input.Secret
		}
		encrypted, err := s.encryptNotificationValue(secret)
		if err != nil {
			return model.ServerWebhook{}, model.NewError("storage_failed", "encrypt server webhook secret failed")
		}
		params.SecretEncrypted = &encrypted
	}
	if input.Enabled != nil {
		enabled := *input.Enabled
		params.Enabled = &enabled
	}
	updated, err := s.store.UpdateServerWebhook(ctx, params)
	if err != nil {
		if model.Code(err) != "" {
			return model.ServerWebhook{}, err
		}
		return model.ServerWebhook{}, model.NewError("storage_failed", "update server webhook failed")
	}
	return s.sanitizeServerWebhook(updated)
}

// DeleteAdminWebhook removes one server-wide webhook.
func (s *Service) DeleteAdminWebhook(ctx context.Context, actor model.User, id int64, meta RequestMeta) (model.ServerWebhook, error) {
	if !actor.IsInstanceAdmin {
		return model.ServerWebhook{}, model.ErrForbidden
	}
	if id <= 0 {
		return model.ServerWebhook{}, model.ErrNotFound
	}
	deleted, err := s.store.DeleteServerWebhook(ctx, id, actor.ID, meta.Origin, meta.IPAddress, time.Now().UTC())
	if err != nil {
		if model.Code(err) != "" {
			return model.ServerWebhook{}, err
		}
		return model.ServerWebhook{}, model.NewError("storage_failed", "delete server webhook failed")
	}
	return s.sanitizeServerWebhook(deleted)
}

type serverWebhookSendOutcome struct {
	Delivered  bool
	StatusCode int
	Code       string
	Message    string
	LastError  string
}

func (s *Service) sendServerWebhook(
	ctx context.Context,
	webhookID int64,
	endpointSlug string,
	url, secret, eventType string,
	deliveryID int64,
	payloadJSON string,
	timestamp int64,
	timeout time.Duration,
) serverWebhookSendOutcome {
	if timeout <= 0 {
		timeout = defaultWebhookTimeout
	}
	headers := map[string]string{
		"Content-Type":           "application/json",
		"User-Agent":             "parametron-pdm",
		"X-Parametron-Event":     eventType,
		"X-Parametron-Delivery":  strconv.FormatInt(deliveryID, 10),
		"X-Parametron-Timestamp": strconv.FormatInt(timestamp, 10),
	}
	if secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		_, _ = fmt.Fprintf(mac, "%d.%s", timestamp, payloadJSON)
		headers["X-Parametron-Signature"] = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}
	fail := func(err error) serverWebhookSendOutcome {
		var classified *NotificationDeliveryError
		code := "webhook_connection_failed"
		message := "webhook delivery failed"
		if errors.As(err, &classified) {
			code = classified.Code
			if classified.Message != "" {
				message = classified.Message
			}
		} else {
			message = sanitizeNotificationError(err.Error(), secret, url)
		}
		message = sanitizeNotificationError(message, secret, url)
		lastError := message
		if classified != nil && code != "" {
			lastError = code + ": " + message
		}
		lastError = sanitizeNotificationError(lastError, secret, url)
		return serverWebhookSendOutcome{Code: code, Message: message, LastError: lastError}
	}
	if _, policyErr := validateWebhookURLPolicy(url, s.notificationPolicy); policyErr != nil {
		return fail(policyErr)
	}
	type transportResult struct {
		status int
		err    error
	}
	transportCh := make(chan transportResult, 1)
	go func() {
		status, transportErr := s.webhookTransport.Deliver(ctx, WebhookDeliveryRequest{
			EndpointID: webhookID, Slug: endpointSlug, URL: url, Headers: headers,
			Body: []byte(payloadJSON), Timeout: timeout,
			AllowHTTP:           s.notificationPolicy.WebhookAllowHTTP,
			AllowPrivateTargets: s.notificationPolicy.WebhookAllowPrivateTargets,
			MaxRedirects:        s.notificationPolicy.WebhookMaxRedirects,
		})
		transportCh <- transportResult{status: status, err: transportErr}
	}()
	var statusCode int
	var deliverErr error
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case result := <-transportCh:
		statusCode, deliverErr = result.status, result.err
	case <-timer.C:
		deliverErr = deliveryError("webhook_timeout", "webhook request timed out")
	case <-ctx.Done():
		deliverErr = deliveryError("webhook_timeout", "webhook request timed out")
	}
	if deliverErr != nil {
		outcome := fail(deliverErr)
		outcome.StatusCode = statusCode
		return outcome
	}
	if statusCode >= 200 && statusCode < 300 {
		return serverWebhookSendOutcome{Delivered: true, StatusCode: statusCode}
	}
	message := fmt.Sprintf("webhook returned status %d", statusCode)
	return serverWebhookSendOutcome{
		Code: "webhook_delivery_failed", Message: message, LastError: message, StatusCode: statusCode,
	}
}

func serverWebhookTestPayload(now time.Time) []byte {
	nowText := now.UTC().Format(time.RFC3339Nano)
	payload := map[string]any{
		"event_type":      model.ServerWebhookEventTest,
		"title":           "test",
		"summary":         "test webhook event",
		"diff":            map[string]any{},
		"coalesced_count": 1,
		"first_event_at":  nowText,
		"latest_event_at": nowText,
	}
	encoded, _ := json.Marshal(payload)
	return encoded
}

// TestAdminWebhook sends one synchronous test event (event "test") and waits
// up to 20 seconds. Disabled webhooks return 409 webhook_disabled.
func (s *Service) TestAdminWebhook(ctx context.Context, actor model.User, id int64, meta RequestMeta) (model.AdminWebhookTestResult, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminWebhookTestResult{}, model.ErrForbidden
	}
	if id <= 0 {
		return model.AdminWebhookTestResult{}, model.ErrNotFound
	}
	stored, err := s.store.GetServerWebhookByID(ctx, id)
	if err != nil {
		if model.Code(err) != "" {
			return model.AdminWebhookTestResult{}, err
		}
		return model.AdminWebhookTestResult{}, model.NewError("storage_failed", "load server webhook failed")
	}
	if !stored.Enabled {
		return model.AdminWebhookTestResult{}, model.NewError("webhook_disabled", "webhook is disabled")
	}
	url, err := s.decryptNotificationValue(stored.URLEncrypted)
	if err != nil {
		message := "webhook configuration unavailable"
		return model.AdminWebhookTestResult{OK: false, Error: &model.AdminWebhookTestError{Code: "storage_failed", Message: message}}, nil
	}
	secret, err := s.decryptNotificationValue(stored.SecretEncrypted)
	if err != nil {
		return model.AdminWebhookTestResult{OK: false, Error: &model.AdminWebhookTestError{Code: "storage_failed", Message: "webhook configuration unavailable"}}, nil
	}
	now := time.Now().UTC()
	payload := serverWebhookTestPayload(now)
	deliveryID, err := s.store.CreateServerWebhookTestDelivery(ctx, stored.ID, string(payload), now)
	if err != nil {
		return model.AdminWebhookTestResult{}, model.NewError("storage_failed", "create webhook test delivery failed")
	}
	testCtx, cancel := context.WithTimeout(ctx, adminWebhookTestTimeout)
	defer cancel()
	outcome := s.sendServerWebhook(testCtx, stored.ID, stored.Name, url, secret, model.ServerWebhookEventTest,
		deliveryID, string(payload), time.Now().UTC().Unix(), adminWebhookTestTimeout)
	finishNow := time.Now().UTC()
	finishCtx, finishCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer finishCancel()
	if outcome.Delivered {
		deliveredAt := finishNow.Format(time.RFC3339Nano)
		_ = s.store.CompleteServerWebhookDelivery(finishCtx, store.CompleteServerWebhookDeliveryParams{
			DeliveryID: deliveryID, Status: "delivered", AttemptCount: 1, NextAttemptAt: finishNow,
			DeliveredAt: &deliveredAt, AuditAction: "server.webhook_delivered",
			AuditMetadata: map[string]any{
				"deliveryId": deliveryID, "webhookId": stored.ID, "name": stored.Name,
				"eventType": model.ServerWebhookEventTest, "attemptCount": 1, "statusCode": outcome.StatusCode,
			},
			Now: finishNow,
		})
		return model.AdminWebhookTestResult{OK: true}, nil
	}
	_ = s.store.CompleteServerWebhookDelivery(finishCtx, store.CompleteServerWebhookDeliveryParams{
		DeliveryID: deliveryID, Status: "failed", AttemptCount: 1, NextAttemptAt: finishNow,
		LastError: outcome.LastError, AuditAction: "server.webhook_failed",
		AuditMetadata: map[string]any{
			"deliveryId": deliveryID, "webhookId": stored.ID, "name": stored.Name,
			"eventType": model.ServerWebhookEventTest, "attemptCount": 1, "terminal": true,
			"failureCode": outcome.Code, "error": outcome.LastError,
		},
		Now: finishNow,
	})
	return model.AdminWebhookTestResult{
		OK:    false,
		Error: &model.AdminWebhookTestError{Code: outcome.Code, Message: outcome.Message},
	}, nil
}

func buildServerWebhookPayload(
	eventType string,
	project model.Project,
	repo model.Repository,
	actorID int64,
	actorUsername string,
	targetType, targetID string,
	workItemNumber int,
	title, summary string,
	diff map[string]any,
	now time.Time,
) map[string]any {
	nowText := now.UTC().Format(time.RFC3339Nano)
	if diff == nil {
		diff = map[string]any{}
	}
	return map[string]any{
		"event_type":       eventType,
		"project_id":       project.ID,
		"project_slug":     project.Slug,
		"repo_id":          repo.ID,
		"repo_slug":        repo.Slug,
		"actor_id":         actorID,
		"actor_username":   actorUsername,
		"target_type":      targetType,
		"target_id":        targetID,
		"work_item_number": workItemNumber,
		"title":            title,
		"summary":          summary,
		"diff":             diff,
		"coalesced_count":  1,
		"first_event_at":   nowText,
		"latest_event_at":  nowText,
	}
}

func (s *Service) enqueueServerWebhookEventBestEffort(
	ctx context.Context,
	eventType, dedupKey string,
	payload map[string]any,
	now time.Time,
) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		slog.Warn("encode server webhook event failed", "event", eventType, "error", err)
		return
	}
	if _, _, _, err := s.store.InsertServerWebhookEvent(ctx, store.InsertServerWebhookEventParams{
		EventType: eventType, DedupKey: dedupKey, PayloadJSON: string(encoded), Now: now,
	}); err != nil {
		slog.Warn("enqueue server webhook event failed", "event", eventType, "error", err)
	}
}

func (s *Service) enqueueServerWebhookJobFailed(ctx context.Context, jobID int64, now time.Time) {
	job, err := s.store.GetJob(ctx, jobID)
	if err != nil || job.Status != model.JobFailed {
		return
	}
	repo, err := s.store.GetRepositoryByID(ctx, job.RepoID)
	if err != nil || repo.IsConfigRepo {
		return
	}
	project, err := s.store.GetProjectByID(ctx, repo.ProjectID)
	if err != nil {
		return
	}
	finishedAt := now
	if job.FinishedAt != nil {
		if parsed, parseErr := time.Parse(time.RFC3339Nano, *job.FinishedAt); parseErr == nil {
			finishedAt = parsed
		}
	}
	title := strings.TrimSpace(job.WorkflowName)
	if title == "" {
		title = fmt.Sprintf("job #%d", job.ID)
	}
	diff := map[string]any{
		"status":        string(job.Status),
		"job_id":        job.ID,
		"workflow_name": job.WorkflowName,
		"commit_sha":    job.CommitSHA,
	}
	if job.Failure != nil && job.Failure.Code != "" {
		diff["failure_code"] = job.Failure.Code
	}
	payload := buildServerWebhookPayload(
		model.ServerWebhookEventJobFailed, project, repo, 0, "",
		"job", strconv.FormatInt(job.ID, 10), 0, title,
		fmt.Sprintf("job #%d failed", job.ID), diff, finishedAt,
	)
	dedupKey := fmt.Sprintf("job.failed:%d:%s", job.ID, finishedAt.UTC().Format(time.RFC3339Nano))
	s.enqueueServerWebhookEventBestEffort(ctx, model.ServerWebhookEventJobFailed, dedupKey, payload, finishedAt)
}

func serverWebhookDeliveryStillPending(ctx context.Context, s *Service, id int64) (model.ServerWebhookDelivery, bool, error) {
	current, err := s.store.GetServerWebhookDeliveryByID(ctx, id)
	if err != nil {
		if model.Code(err) == "not_found" {
			return model.ServerWebhookDelivery{}, false, nil
		}
		return model.ServerWebhookDelivery{}, false, model.NewError("storage_failed", "load server webhook delivery failed")
	}
	if current.Status != "pending" {
		return current, false, nil
	}
	return current, true, nil
}

func (s *Service) processServerWebhookDelivery(ctx context.Context, delivery model.ServerWebhookDelivery, now time.Time) (bool, error) {
	current, pending, err := serverWebhookDeliveryStillPending(ctx, s, delivery.ID)
	if err != nil || !pending {
		// A disabled/deleted webhook or already-handled row is skipped silently.
		return false, err
	}
	delivery = current
	endpoint, err := s.store.GetServerWebhookByID(ctx, delivery.WebhookID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return false, nil
		}
		return false, model.NewError("storage_failed", "load server webhook failed")
	}
	if !endpoint.Enabled {
		return false, nil
	}
	attempt := delivery.AttemptCount + 1
	failDelivery := func(code, message, lastError string, terminal bool) (bool, error) {
		completedAt := time.Now().UTC()
		status := "pending"
		next := completedAt.Add(notificationDeliveryRetryDelay(attempt))
		if terminal {
			status = "failed"
			next = completedAt
		}
		if lastError == "" {
			lastError = message
		}
		metadata := map[string]any{
			"deliveryId": delivery.ID, "webhookId": delivery.WebhookID, "name": endpoint.Name,
			"eventType": delivery.EventType, "attemptCount": attempt,
			"terminal": terminal, "error": lastError,
		}
		if code != "" {
			metadata["failureCode"] = code
		}
		if err := s.store.CompleteServerWebhookDelivery(ctx, store.CompleteServerWebhookDeliveryParams{
			DeliveryID: delivery.ID, Status: status, AttemptCount: attempt,
			NextAttemptAt: next, LastError: lastError, AuditAction: "server.webhook_failed",
			AuditMetadata: metadata, Now: completedAt,
		}); err != nil {
			if model.Code(err) == "not_found" {
				return false, nil
			}
			return false, err
		}
		return false, nil
	}
	url, decryptErr := s.decryptNotificationValue(endpoint.URLEncrypted)
	if decryptErr != nil {
		return failDelivery("storage_failed", "webhook configuration unavailable", "webhook configuration unavailable", true)
	}
	secret, decryptErr := s.decryptNotificationValue(endpoint.SecretEncrypted)
	if decryptErr != nil {
		return failDelivery("storage_failed", "webhook configuration unavailable", "webhook configuration unavailable", true)
	}
	// Re-check directly before sending: a disable/delete may have removed the
	// waiting row while it sat in the in-memory queue; skip silently.
	if _, stillPending, recheckErr := serverWebhookDeliveryStillPending(ctx, s, delivery.ID); recheckErr != nil {
		return false, recheckErr
	} else if !stillPending {
		return false, nil
	}
	sendTime := time.Now().UTC()
	outcome := s.sendServerWebhook(ctx, endpoint.ID, endpoint.Name, url, secret, delivery.EventType,
		delivery.ID, delivery.PayloadJSON, sendTime.Unix(), defaultWebhookTimeout)
	if outcome.Delivered {
		completedAt := time.Now().UTC()
		deliveredAt := completedAt.Format(time.RFC3339Nano)
		metadata := map[string]any{
			"deliveryId": delivery.ID, "webhookId": endpoint.ID, "name": endpoint.Name,
			"eventType": delivery.EventType, "attemptCount": attempt, "statusCode": outcome.StatusCode,
		}
		if err := s.store.CompleteServerWebhookDelivery(ctx, store.CompleteServerWebhookDeliveryParams{
			DeliveryID: delivery.ID, Status: "delivered", AttemptCount: attempt,
			NextAttemptAt: completedAt, DeliveredAt: &deliveredAt, AuditAction: "server.webhook_delivered",
			AuditMetadata: metadata, Now: completedAt,
		}); err != nil {
			if model.Code(err) == "not_found" {
				return false, nil
			}
			return false, err
		}
		return true, nil
	}
	terminal := terminalDeliveryFailure(outcome.Code) || attempt >= maxNotificationDeliveryAttempts
	return failDelivery(outcome.Code, outcome.Message, outcome.LastError, terminal)
}

type serverWebhookTask struct {
	delivery model.ServerWebhookDelivery
	now      time.Time
}

type serverWebhookWorker struct {
	queue  []serverWebhookTask
	active int
}

type serverWebhookRuntime struct {
	mu      sync.Mutex
	workers map[int64]*serverWebhookWorker
	claimed map[int64]map[int64]bool
	service *Service
}

func (s *Service) serverWebhooks() *serverWebhookRuntime {
	s.serverWebhookOnce.Do(func() {
		s.serverWebhookMgr = &serverWebhookRuntime{
			workers: map[int64]*serverWebhookWorker{},
			claimed: map[int64]map[int64]bool{},
			service: s,
		}
	})
	return s.serverWebhookMgr
}

func (rt *serverWebhookRuntime) queueCapacity(webhookID int64) int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	used := len(rt.claimed[webhookID])
	if used >= serverWebhookQueueBatch {
		return 0
	}
	return serverWebhookQueueBatch - used
}

func (rt *serverWebhookRuntime) claimedIDs(webhookID int64) []int64 {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	set := rt.claimed[webhookID]
	ids := make([]int64, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	return ids
}

func (rt *serverWebhookRuntime) schedule(webhookID int64, rows []model.ServerWebhookDelivery, now time.Time) int {
	if len(rows) == 0 {
		return 0
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	worker := rt.workers[webhookID]
	if worker == nil {
		worker = &serverWebhookWorker{}
		rt.workers[webhookID] = worker
	}
	claimed := rt.claimed[webhookID]
	if claimed == nil {
		claimed = map[int64]bool{}
		rt.claimed[webhookID] = claimed
	}
	added := 0
	for _, row := range rows {
		if claimed[row.ID] {
			continue
		}
		claimed[row.ID] = true
		worker.queue = append(worker.queue, serverWebhookTask{delivery: row, now: now})
		added++
	}
	rt.startWorkersLocked(webhookID, worker, claimed)
	return added
}

func (rt *serverWebhookRuntime) startWorkersLocked(webhookID int64, worker *serverWebhookWorker, claimed map[int64]bool) {
	for worker.active < serverWebhookPerWebhookLimit && len(worker.queue) > 0 {
		task := worker.queue[0]
		worker.queue = worker.queue[1:]
		worker.active++
		go func(task serverWebhookTask) {
			ctx, cancel := context.WithTimeout(context.Background(), serverWebhookDeliveryTimeout)
			defer cancel()
			_, err := rt.service.processServerWebhookDelivery(ctx, task.delivery, task.now)
			if err != nil {
				slog.Warn("server webhook delivery failed", "error", err)
			}
			rt.mu.Lock()
			delete(claimed, task.delivery.ID)
			worker.active--
			rt.startWorkersLocked(webhookID, worker, claimed)
			rt.mu.Unlock()
		}(task)
	}
}

func (s *Service) dispatchDueServerWebhookDeliveries(ctx context.Context, now time.Time, limit int) (deliveryDispatchResult, error) {
	result := deliveryDispatchResult{}
	rt := s.serverWebhooks()
	webhookIDs, err := s.store.ListDueServerWebhookDeliveryWebhookIDs(ctx, now)
	if err != nil {
		return result, model.NewError("storage_failed", "list due server webhook deliveries failed")
	}
	for _, webhookID := range webhookIDs {
		capacity := rt.queueCapacity(webhookID)
		if capacity <= 0 {
			continue
		}
		batch := capacity
		if limit > 0 && limit < batch {
			batch = limit
		}
		excluded := rt.claimedIDs(webhookID)
		rows, listErr := s.store.ListDueServerWebhookDeliveriesForWebhook(ctx, webhookID, now, excluded, batch)
		if listErr != nil {
			return result, model.NewError("storage_failed", "list due server webhook deliveries failed")
		}
		result.Deliveries += rt.schedule(webhookID, rows, now)
	}
	return result, nil
}
