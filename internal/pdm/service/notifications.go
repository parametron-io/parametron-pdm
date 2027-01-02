package service

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/store"
)

const (
	maxNotificationRetries = 3
	notificationRetryDelay = 30 * time.Second
	notificationSubBuffer  = 32
)

// NotificationEvent is one fine-grained domain event enqueued to the
// notification outbox for rule-driven, debounced delivery.
type NotificationEvent struct {
	ProjectID      int64
	RepoID         int64
	ActorID        int64
	EventType      string
	TargetType     string
	TargetID       string
	WorkItemNumber int
	Summary        string
	Diff           map[string]any
}

type notificationOutboxPayload struct {
	EventType      string                            `json:"event_type"`
	ProjectID      int64                             `json:"project_id"`
	RepoID         int64                             `json:"repo_id,omitempty"`
	ActorID        int64                             `json:"actor_id,omitempty"`
	TargetType     string                            `json:"target_type"`
	TargetID       string                            `json:"target_id"`
	WorkItemNumber int                               `json:"work_item_number,omitempty"`
	RuleName       string                            `json:"rule_name"`
	Template       string                            `json:"template,omitempty"`
	Summary        string                            `json:"summary"`
	Diff           map[string]any                    `json:"diff"`
	CoalescedCount int                               `json:"coalesced_count"`
	Recipients     []policypkg.NotificationRecipient `json:"recipients"`
	FirstEventAt   string                            `json:"first_event_at"`
	LatestEventAt  string                            `json:"latest_event_at"`
}

type notificationTemplateData struct {
	EventType      string
	Rule           string
	RepositorySlug string
	ProjectSlug    string
	WorkItemNumber int
	TargetType     string
	TargetID       string
	ActorUsername  string
	Summary        string
	Diff           map[string]any
	CoalescedCount int
}

type notificationHub struct {
	mu          sync.Mutex
	subscribers map[int64]map[chan model.Notification]struct{}
}

func newNotificationHub() *notificationHub {
	return &notificationHub{subscribers: map[int64]map[chan model.Notification]struct{}{}}
}

func (h *notificationHub) subscribe(userID int64) (<-chan model.Notification, func()) {
	channel := make(chan model.Notification, notificationSubBuffer)
	h.mu.Lock()
	if h.subscribers[userID] == nil {
		h.subscribers[userID] = map[chan model.Notification]struct{}{}
	}
	h.subscribers[userID][channel] = struct{}{}
	h.mu.Unlock()
	unsubscribe := func() {
		h.mu.Lock()
		if channels, ok := h.subscribers[userID]; ok {
			if _, exists := channels[channel]; exists {
				delete(channels, channel)
				close(channel)
			}
			if len(channels) == 0 {
				delete(h.subscribers, userID)
			}
		}
		h.mu.Unlock()
	}
	return channel, unsubscribe
}

func (h *notificationHub) publish(notification model.Notification) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for channel := range h.subscribers[notification.RecipientUserID] {
		select {
		case channel <- notification:
		default:
			// Slow subscriber: drop instead of blocking dispatch or API operations.
		}
	}
}

// SubscribeNotifications subscribes to live in-app notifications for one user.
func (s *Service) SubscribeNotifications(userID int64) (<-chan model.Notification, func()) {
	return s.notifications.subscribe(userID)
}

func copyNotificationValue(value any) any {
	switch typed := value.(type) {
	case map[string]any:
		copied := make(map[string]any, len(typed))
		for key, nested := range typed {
			copied[key] = copyNotificationValue(nested)
		}
		return copied
	case []any:
		copied := make([]any, len(typed))
		for i, nested := range typed {
			copied[i] = copyNotificationValue(nested)
		}
		return copied
	case []string:
		return append([]string{}, typed...)
	default:
		return value
	}
}

func copyNotificationMap(source map[string]any) map[string]any {
	if source == nil {
		return map[string]any{}
	}
	copied := make(map[string]any, len(source))
	for key, value := range source {
		copied[key] = copyNotificationValue(value)
	}
	return copied
}

func notificationNumber(value any) (float64, bool) {
	switch typed := value.(type) {
	case int:
		return float64(typed), true
	case int64:
		return float64(typed), true
	case float64:
		return typed, true
	case json.Number:
		parsed, err := typed.Float64()
		return parsed, err == nil
	default:
		return 0, false
	}
}

func mergeNotificationDiff(eventType string, existing, incoming map[string]any, count int) map[string]any {
	merged := copyNotificationMap(existing)
	for key, value := range incoming {
		switch key {
		case "fields":
			newFields, newOK := value.(map[string]any)
			oldFields, oldOK := merged["fields"].(map[string]any)
			if newOK {
				combined := map[string]any{}
				if oldOK {
					for oldKey, oldValue := range oldFields {
						combined[oldKey] = copyNotificationValue(oldValue)
					}
				}
				for newKey, newValue := range newFields {
					combined[newKey] = copyNotificationValue(newValue)
				}
				merged["fields"] = combined
			} else {
				merged["fields"] = copyNotificationValue(value)
			}
		case "paths":
			pathSet := map[string]struct{}{}
			if oldPaths, ok := stringSliceFromAny(merged["paths"]); ok {
				for _, path := range oldPaths {
					pathSet[path] = struct{}{}
				}
			}
			if newPaths, ok := stringSliceFromAny(value); ok {
				for _, path := range newPaths {
					pathSet[path] = struct{}{}
				}
			}
			paths := make([]string, 0, len(pathSet))
			for path := range pathSet {
				paths = append(paths, path)
			}
			sort.Strings(paths)
			merged["paths"] = paths
		case "toggled_count":
			oldValue, oldOK := notificationNumber(merged["toggled_count"])
			newValue, newOK := notificationNumber(value)
			if oldOK && newOK {
				merged["toggled_count"] = oldValue + newValue
			} else {
				merged["toggled_count"] = copyNotificationValue(value)
			}
		case "old_length", "checked_before", "old_title", "old_value":
			if _, hadOld := merged[key]; !hadOld {
				merged[key] = copyNotificationValue(value)
			}
		default:
			merged[key] = copyNotificationValue(value)
		}
	}
	if eventType == "issue.body_edited" || eventType == "issue.checklist_toggled" || eventType == "issue.field_changed" || count > 1 {
		merged["update_count"] = count
	}
	return merged
}

func stringSliceFromAny(value any) ([]string, bool) {
	switch typed := value.(type) {
	case []string:
		return append([]string{}, typed...), true
	case []any:
		result := make([]string, 0, len(typed))
		for _, entry := range typed {
			text, ok := entry.(string)
			if !ok {
				return nil, false
			}
			result = append(result, text)
		}
		return result, true
	default:
		return nil, false
	}
}

func ruleMatchesNotificationEvent(rule policypkg.NotificationRule, eventType string) bool {
	for _, event := range rule.Events {
		if event == eventType {
			return true
		}
	}
	return false
}

// EnqueueNotificationEvent resolves compiled notification rules for an event
// and writes debounced/deduplicated outbox rows. Delivery is asynchronous via
// DispatchNotifications; repeated events for the same rule/actor/target/event
// within the pending window coalesce into one outbox row.
func (s *Service) EnqueueNotificationEvent(ctx context.Context, event NotificationEvent, now time.Time) error {
	if event.ProjectID <= 0 || strings.TrimSpace(event.EventType) == "" {
		return model.NewError("invalid_request", "project id and event type are required")
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	compiled, err := s.loadCompiledPolicy(ctx, event.ProjectID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return nil
		}
		return wrapPolicyStorageError(err)
	}
	if len(compiled.Notifications.Rules) == 0 {
		return nil
	}
	nowString := now.Format(time.RFC3339Nano)
	for _, rule := range compiled.Notifications.Rules {
		if !ruleMatchesNotificationEvent(rule, event.EventType) {
			continue
		}
		debounceSeconds := compiled.Notifications.DebounceSeconds
		if rule.DebounceSeconds != nil {
			debounceSeconds = *rule.DebounceSeconds
		}
		if debounceSeconds < 0 {
			debounceSeconds = 0
		}
		dedupKey := fmt.Sprintf("project:%d:repo:%d:rule:%s:event:%s:actor:%d:target:%s:%s",
			event.ProjectID, event.RepoID, rule.Name, event.EventType, event.ActorID, event.TargetType, event.TargetID)
		newPayload := notificationOutboxPayload{
			EventType: event.EventType, ProjectID: event.ProjectID, RepoID: event.RepoID,
			ActorID: event.ActorID, TargetType: event.TargetType, TargetID: event.TargetID,
			WorkItemNumber: event.WorkItemNumber, RuleName: rule.Name, Template: rule.Template,
			Summary: event.Summary, Diff: copyNotificationMap(event.Diff), CoalescedCount: 1,
			Recipients:   append([]policypkg.NotificationRecipient{}, rule.Recipients...),
			FirstEventAt: nowString, LatestEventAt: nowString,
		}
		existing, found, err := s.store.GetPendingNotificationOutboxByDedupKey(ctx, dedupKey)
		if err != nil {
			return model.NewError("storage_failed", "load pending notification outbox failed")
		}
		if found {
			var oldPayload notificationOutboxPayload
			if err := json.Unmarshal([]byte(existing.PayloadJSON), &oldPayload); err != nil {
				return model.NewError("storage_failed", "decode pending notification outbox payload failed")
			}
			merged := oldPayload
			if merged.CoalescedCount <= 0 {
				merged.CoalescedCount = 1
			}
			merged.CoalescedCount++
			merged.LatestEventAt = nowString
			merged.Summary = event.Summary
			merged.Diff = mergeNotificationDiff(event.EventType, oldPayload.Diff, event.Diff, merged.CoalescedCount)
			if len(merged.Recipients) == 0 {
				merged.Recipients = newPayload.Recipients
			}
			encoded, err := json.Marshal(merged)
			if err != nil {
				return model.NewError("storage_failed", "encode coalesced notification outbox failed")
			}
			if err := s.store.UpdatePendingNotificationOutbox(ctx, existing.ID, string(encoded), now); err != nil {
				return model.NewError("storage_failed", "update pending notification outbox failed")
			}
			continue
		}
		encoded, err := json.Marshal(newPayload)
		if err != nil {
			return model.NewError("storage_failed", "encode notification outbox failed")
		}
		if _, err := s.store.InsertNotificationOutbox(ctx, store.InsertNotificationOutboxParams{
			ProjectID: event.ProjectID, EventType: event.EventType, DedupKey: dedupKey,
			PayloadJSON: string(encoded), DebounceUntil: now.Add(time.Duration(debounceSeconds) * time.Second), Now: now,
		}); err != nil {
			if model.Code(err) == "idempotency_conflict" {
				// A concurrent enqueue created the pending row; retry merge once.
				existing, found, findErr := s.store.GetPendingNotificationOutboxByDedupKey(ctx, dedupKey)
				if findErr == nil && found {
					var oldPayload notificationOutboxPayload
					if unmarshalErr := json.Unmarshal([]byte(existing.PayloadJSON), &oldPayload); unmarshalErr == nil {
						merged := oldPayload
						if merged.CoalescedCount <= 0 {
							merged.CoalescedCount = 1
						}
						merged.CoalescedCount++
						merged.LatestEventAt = nowString
						merged.Summary = event.Summary
						merged.Diff = mergeNotificationDiff(event.EventType, oldPayload.Diff, event.Diff, merged.CoalescedCount)
						if encodedMerge, marshalErr := json.Marshal(merged); marshalErr == nil {
							_ = s.store.UpdatePendingNotificationOutbox(ctx, existing.ID, string(encodedMerge), now)
						}
					}
					continue
				}
			}
			return model.NewError("storage_failed", "insert notification outbox failed")
		}
	}
	return nil
}

func (s *Service) enqueueNotificationBestEffort(ctx context.Context, event NotificationEvent, now time.Time) {
	if event.ProjectID <= 0 {
		return
	}
	_ = s.EnqueueNotificationEvent(ctx, event, now)
}

// NotificationListFilter narrows recipient notification listing.
type NotificationListFilter struct {
	ProjectID int64
	EventType string
	Read      *bool
	Limit     int
	Offset    int
}

// MarkNotificationsReadInput marks selected notifications read or all.
type MarkNotificationsReadInput struct {
	IDs []int64 `json:"ids,omitempty"`
	All bool    `json:"all,omitempty"`
}

// MarkNotificationsReadResult reports how many notifications were updated.
type MarkNotificationsReadResult struct {
	Updated int64 `json:"updated"`
}

// DispatchNotificationsResult reports one outbox dispatch pass.
type DispatchNotificationsResult struct {
	Due              int `json:"due"`
	Dispatched       int `json:"dispatched"`
	Notifications    int `json:"notifications"`
	Failed           int `json:"failed"`
	Deliveries       int `json:"deliveries"`
	DeliveryFailures int `json:"delivery_failures,omitempty"`
}

// DispatchNotifications processes due pending outbox rows in deterministic id
// order, filters recipients by current visibility/RBAC, inserts in-app
// notifications, publishes to live subscribers, and applies bounded retries on
// per-row failures.
func (s *Service) DispatchNotifications(ctx context.Context, now time.Time, limit int) (DispatchNotificationsResult, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	result := DispatchNotificationsResult{}
	items, err := s.store.ListDueNotificationOutbox(ctx, now, limit)
	if err != nil {
		return result, model.NewError("storage_failed", "list due notification outbox failed")
	}
	result.Due = len(items)
	for _, item := range items {
		created, dispatchErr := s.dispatchNotificationOutboxItem(ctx, item, now)
		if dispatchErr != nil {
			result.Failed++
			_, _ = s.store.RetryNotificationOutbox(ctx, item.ID, maxNotificationRetries, dispatchErr.Error(), notificationRetryDelay, now)
			continue
		}
		result.Dispatched++
		result.Notifications += len(created)
		for _, notification := range created {
			s.notifications.publish(notification)
		}
	}
	serverResult, serverErr := s.dispatchDueServerWebhookDeliveries(ctx, now, serverWebhookQueueBatch)
	if serverErr != nil {
		return result, serverErr
	}
	result.Deliveries = serverResult.Deliveries
	result.DeliveryFailures = serverResult.Failures
	s.dispatchProjectDeliveriesAsync(now)
	return result, nil
}

type projectDeliveryRuntime struct {
	mu      sync.Mutex
	running bool
	cancel  context.CancelFunc
}

func (s *Service) projectDeliveryRuntime() *projectDeliveryRuntime {
	s.projectDeliveryOnce.Do(func() {
		s.projectDeliveryMgr = &projectDeliveryRuntime{}
	})
	return s.projectDeliveryMgr
}

// dispatchProjectDeliveriesAsync starts one project notification-delivery run
// at a time in the background. A pass skips project messages while a previous
// run is still going, so in-app notifications and server webhooks never wait
// for slow project webhook/email addresses.
func (s *Service) dispatchProjectDeliveriesAsync(now time.Time) {
	rt := s.projectDeliveryRuntime()
	rt.mu.Lock()
	if rt.running {
		rt.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	rt.running = true
	rt.cancel = cancel
	rt.mu.Unlock()
	go func() {
		defer func() {
			cancel()
			rt.mu.Lock()
			rt.running = false
			rt.cancel = nil
			rt.mu.Unlock()
		}()
		if _, err := s.dispatchDueNotificationDeliveries(runCtx, now, 100); err != nil && runCtx.Err() == nil {
			slog.Warn("notification delivery dispatch failed", "error", err)
		}
	}()
}

func (s *Service) stopProjectDeliveryRun() {
	rt := s.projectDeliveryRuntime()
	rt.mu.Lock()
	cancel := rt.cancel
	rt.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Service) dispatchNotificationOutboxItem(ctx context.Context, item model.NotificationOutboxItem, now time.Time) ([]model.Notification, error) {
	var payload notificationOutboxPayload
	if err := json.Unmarshal([]byte(item.PayloadJSON), &payload); err != nil {
		return nil, fmt.Errorf("decode notification outbox payload: %w", err)
	}
	if payload.CoalescedCount <= 0 {
		payload.CoalescedCount = 1
	}
	project, err := s.store.GetProjectByID(ctx, payload.ProjectID)
	if err != nil {
		return nil, fmt.Errorf("load notification project: %w", err)
	}
	repoSlug := ""
	var repoIDPtr *int64
	if payload.RepoID > 0 {
		repo, err := s.store.GetRepositoryByID(ctx, payload.RepoID)
		if err != nil {
			if model.Code(err) != "not_found" {
				return nil, fmt.Errorf("load notification repository: %w", err)
			}
		} else {
			repoSlug = repo.Slug
			value := repo.ID
			repoIDPtr = &value
		}
	}
	actorUsername := ""
	if payload.ActorID > 0 {
		if actor, err := s.store.GetUserByID(ctx, payload.ActorID); err == nil {
			actorUsername = actor.Username
		}
	}
	recipients, err := s.resolveNotificationRecipients(ctx, payload)
	if err != nil {
		return nil, err
	}
	allowed := make([]model.User, 0, len(recipients))
	actorIsRecipient := false
	for _, user := range recipients {
		if payload.ActorID > 0 && user.ID == payload.ActorID {
			actorIsRecipient = true
			continue
		}
		ok, err := s.notificationRecipientAllowed(ctx, user, payload.RepoID, payload.ProjectID)
		if err != nil {
			return nil, err
		}
		if ok {
			allowed = append(allowed, user)
		}
	}
	// Webhooks go to a channel, not a person: send one when at least one rule
	// recipient (the actor included) may see the event, even though in-app and
	// email still never notify the actor and the actor never appears in the
	// webhook recipients list.
	webhookEligible := len(allowed) > 0
	if actorIsRecipient && payload.ActorID > 0 {
		actor, actorErr := s.store.GetUserByID(ctx, payload.ActorID)
		if actorErr == nil {
			actorAllowed, err := s.notificationRecipientAllowed(ctx, actor, payload.RepoID, payload.ProjectID)
			if err != nil {
				return nil, err
			}
			if actorAllowed {
				webhookEligible = true
			}
		} else if model.Code(actorErr) != "user_not_found" && model.Code(actorErr) != "not_found" {
			return nil, actorErr
		}
	}
	summaryBase := payload.Summary
	if payload.CoalescedCount > 1 {
		summaryBase = fmt.Sprintf("%s (%d updates)", summaryBase, payload.CoalescedCount)
	}
	summaryText := s.renderNotificationSummary(payload, summaryBase, project.Slug, repoSlug, actorUsername)
	summaryPayload := map[string]any{
		"event_type":       payload.EventType,
		"rule":             payload.RuleName,
		"project_id":       payload.ProjectID,
		"project_slug":     project.Slug,
		"repo_id":          payload.RepoID,
		"repo_slug":        repoSlug,
		"actor_id":         payload.ActorID,
		"actor_username":   actorUsername,
		"target_type":      payload.TargetType,
		"target_id":        payload.TargetID,
		"work_item_number": payload.WorkItemNumber,
		"summary":          summaryText,
		"diff":             payload.Diff,
		"coalesced_count":  payload.CoalescedCount,
		"first_event_at":   payload.FirstEventAt,
		"latest_event_at":  payload.LatestEventAt,
	}
	encodedSummary, err := json.Marshal(summaryPayload)
	if err != nil {
		return nil, fmt.Errorf("encode notification summary payload: %w", err)
	}
	var actorIDPtr *int64
	if payload.ActorID > 0 {
		value := payload.ActorID
		actorIDPtr = &value
	}
	toCreate := make([]store.CreateNotificationParams, 0, len(allowed))
	for _, user := range allowed {
		toCreate = append(toCreate, store.CreateNotificationParams{
			ProjectID: payload.ProjectID, RepoID: repoIDPtr, RecipientUserID: user.ID,
			EventType: payload.EventType, ActorID: actorIDPtr,
			TargetType: payload.TargetType, TargetID: payload.TargetID,
			SummaryPayload: string(encodedSummary),
		})
	}
	deliveries, err := s.buildOutboxDeliveries(ctx, payload, item.ID, project.Slug, repoSlug, summaryText, allowed, webhookEligible, now)
	if err != nil {
		return nil, err
	}
	return s.store.DispatchNotificationOutbox(ctx, store.DispatchNotificationOutboxParams{
		OutboxID: item.ID, ProjectID: payload.ProjectID, EventType: payload.EventType,
		RuleName: payload.RuleName, CoalescedCount: payload.CoalescedCount,
		Notifications: toCreate, Deliveries: deliveries, Now: now,
	})
}

func (s *Service) resolveNotificationRecipients(ctx context.Context, payload notificationOutboxPayload) ([]model.User, error) {
	recipients := map[int64]model.User{}
	addUser := func(user model.User) {
		if user.ID > 0 {
			recipients[user.ID] = user
		}
	}
	hasRoleSpec := false
	for _, spec := range payload.Recipients {
		if strings.TrimSpace(spec.Role) != "" {
			hasRoleSpec = true
			break
		}
	}
	var targetPR *model.WorkItem
	if hasRoleSpec && payload.RepoID > 0 {
		number := payload.WorkItemNumber
		if number <= 0 && payload.TargetType == "work_item" {
			if parsed, err := strconv.Atoi(strings.TrimSpace(payload.TargetID)); err == nil {
				number = parsed
			}
		}
		if number > 0 {
			if item, err := s.store.GetWorkItemByNumber(ctx, payload.RepoID, number); err == nil {
				if item.Kind == "pr" {
					targetPR = &item
				}
			} else if model.Code(err) != "work_item_not_found" && model.Code(err) != "not_found" {
				return nil, fmt.Errorf("load notification target work item: %w", err)
			}
		}
	}
	var compiled policypkg.CompiledPolicy
	compiledLoaded := false
	loadCompiled := func() error {
		if compiledLoaded {
			return nil
		}
		compiledLoaded = true
		loaded, err := s.loadCompiledPolicy(ctx, payload.ProjectID)
		if err != nil {
			if model.Code(err) == "not_found" {
				return nil
			}
			return err
		}
		compiled = loaded
		return nil
	}
	for _, spec := range payload.Recipients {
		if strings.TrimSpace(spec.User) != "" {
			user, err := s.store.GetUserByUsername(ctx, strings.TrimSpace(spec.User))
			if err != nil {
				if model.Code(err) == "user_not_found" || model.Code(err) == "not_found" {
					continue
				}
				return nil, fmt.Errorf("load notification recipient user: %w", err)
			}
			addUser(user)
		}
		if strings.TrimSpace(spec.Team) != "" {
			members, err := s.store.ListTeamMembers(ctx, payload.ProjectID, strings.TrimSpace(spec.Team))
			if err != nil {
				return nil, fmt.Errorf("load notification recipient team: %w", err)
			}
			for _, member := range members {
				addUser(model.User{ID: member.UserID, Username: member.Username, Email: member.Email})
			}
		}
		role := strings.TrimSpace(spec.Role)
		if role == "" {
			continue
		}
		if targetPR == nil {
			continue
		}
		switch role {
		case "pr_author":
			if targetPR.AuthorID > 0 {
				if user, err := s.store.GetUserByID(ctx, targetPR.AuthorID); err == nil {
					addUser(user)
				} else if model.Code(err) != "user_not_found" && model.Code(err) != "not_found" {
					return nil, fmt.Errorf("load notification PR author: %w", err)
				}
			}
		case "reviewers":
			reviews, err := s.store.ListWorkItemReviews(ctx, targetPR.ID)
			if err != nil {
				return nil, fmt.Errorf("load notification PR reviewers: %w", err)
			}
			seenReviewers := map[int64]struct{}{}
			for _, review := range reviews {
				if _, seen := seenReviewers[review.ReviewerID]; seen {
					continue
				}
				seenReviewers[review.ReviewerID] = struct{}{}
				if user, err := s.store.GetUserByID(ctx, review.ReviewerID); err == nil {
					addUser(user)
				} else if model.Code(err) != "user_not_found" && model.Code(err) != "not_found" {
					return nil, fmt.Errorf("load notification PR reviewer: %w", err)
				}
			}
			if err := loadCompiled(); err != nil {
				return nil, err
			}
			var effective policypkg.EffectiveApprovalPolicy
			if compiled.SchemaVersion == "" {
				effective, _ = policypkg.ResolveEffectiveApprovalPolicy(nil)
			} else if resolved, resolveErr := policypkg.ResolveEffectiveApprovalPolicy(&compiled); resolveErr == nil {
				effective = resolved
			}
			if team := strings.TrimSpace(effective.Team); team != "" {
				members, err := s.store.ListTeamMembers(ctx, payload.ProjectID, team)
				if err != nil {
					return nil, fmt.Errorf("load notification approval team: %w", err)
				}
				for _, member := range members {
					addUser(model.User{ID: member.UserID, Username: member.Username, Email: member.Email})
				}
			} else if effective.Defaulted {
				if project, err := s.store.GetProjectByID(ctx, payload.ProjectID); err == nil && project.OwnerID > 0 {
					if user, err := s.store.GetUserByID(ctx, project.OwnerID); err == nil {
						addUser(user)
					}
				}
			}
		}
	}
	// The actor stays in the resolved set so dispatch can evaluate webhook
	// eligibility with the same visibility/RBAC check; in-app and email exclude
	// the actor separately.
	users := make([]model.User, 0, len(recipients))
	for _, user := range recipients {
		users = append(users, user)
	}
	sort.Slice(users, func(i, j int) bool { return users[i].ID < users[j].ID })
	return users, nil
}

func (s *Service) notificationRecipientAllowed(ctx context.Context, user model.User, repoID, projectID int64) (bool, error) {
	project, err := s.store.GetProjectByID(ctx, projectID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return false, nil
		}
		return false, err
	}
	if repoID > 0 {
		repo, err := s.store.GetRepositoryByID(ctx, repoID)
		if err != nil {
			if model.Code(err) == "not_found" {
				return false, nil
			}
			return false, err
		}
		if repo.ProjectID != projectID {
			return false, nil
		}
		decision, err := s.evaluateRepoAccess(ctx, user, repo, project)
		if err != nil {
			return false, err
		}
		return decision.Visible && decision.ReadAllowed && decision.allows(PermissionNotificationsRead), nil
	}
	access, err := s.evaluateProjectAccess(ctx, user, project)
	if err != nil {
		return false, err
	}
	return access.Visible && access.allows(PermissionNotificationsRead), nil
}

func (s *Service) renderNotificationSummary(payload notificationOutboxPayload, baseSummary, projectSlug, repoSlug, actorUsername string) string {
	if strings.TrimSpace(payload.Template) == "" {
		return baseSummary
	}
	parsed, err := template.New("notification").Parse(payload.Template)
	if err != nil {
		return baseSummary
	}
	var builder strings.Builder
	data := notificationTemplateData{
		EventType: payload.EventType, Rule: payload.RuleName, RepositorySlug: repoSlug,
		ProjectSlug: projectSlug, WorkItemNumber: payload.WorkItemNumber,
		TargetType: payload.TargetType, TargetID: payload.TargetID,
		ActorUsername: actorUsername, Summary: baseSummary,
		Diff: payload.Diff, CoalescedCount: payload.CoalescedCount,
	}
	if err := parsed.Execute(&builder, data); err != nil {
		return baseSummary
	}
	rendered := strings.TrimSpace(builder.String())
	if rendered == "" {
		return baseSummary
	}
	return rendered
}

// ListNotifications lists the actor's notifications with deterministic newest
// first ordering and visibility re-check.
func (s *Service) ListNotifications(ctx context.Context, actor model.User, filter NotificationListFilter) ([]model.Notification, error) {
	if actor.ID <= 0 {
		return nil, model.ErrForbidden
	}
	items, err := s.store.ListNotifications(ctx, store.ListNotificationsFilter{
		RecipientUserID: actor.ID, ProjectID: filter.ProjectID, EventType: filter.EventType,
		Read: filter.Read, Limit: filter.Limit, Offset: filter.Offset,
	})
	if err != nil {
		return nil, model.NewError("storage_failed", "list notifications failed")
	}
	visible := make([]model.Notification, 0, len(items))
	for _, item := range items {
		repoID := int64(0)
		if item.RepoID != nil {
			repoID = *item.RepoID
		}
		allowed, err := s.notificationRecipientAllowed(ctx, actor, repoID, item.ProjectID)
		if err != nil {
			return nil, model.NewError("storage_failed", "check notification visibility failed")
		}
		if allowed {
			visible = append(visible, item)
		}
	}
	return visible, nil
}

// MarkNotificationsRead marks the actor's notifications read.
func (s *Service) MarkNotificationsRead(ctx context.Context, actor model.User, input MarkNotificationsReadInput) (MarkNotificationsReadResult, error) {
	if actor.ID <= 0 {
		return MarkNotificationsReadResult{}, model.ErrForbidden
	}
	if !input.All && len(input.IDs) == 0 {
		return MarkNotificationsReadResult{}, model.NewError("invalid_request", "provide ids or all=true")
	}
	updated, err := s.store.MarkNotificationsRead(ctx, store.MarkNotificationsReadParams{
		RecipientUserID: actor.ID, IDs: input.IDs, All: input.All, Now: time.Now().UTC(),
	})
	if err != nil {
		if model.Code(err) != "" {
			return MarkNotificationsReadResult{}, err
		}
		return MarkNotificationsReadResult{}, model.NewError("storage_failed", "mark notifications read failed")
	}
	return MarkNotificationsReadResult{Updated: updated}, nil
}
