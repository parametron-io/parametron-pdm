package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/model"
)

func decodeFieldValues(fields map[string]json.RawMessage, keys []string) map[string]any {
	values := make(map[string]any, len(keys))
	for _, key := range keys {
		raw, ok := fields[key]
		if !ok || len(raw) == 0 {
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err == nil {
			values[key] = value
		} else {
			values[key] = string(raw)
		}
	}
	return values
}

func (s *Service) enqueueIssuePatchNotifications(
	ctx context.Context,
	wctx workItemContext,
	existing, updated model.WorkItem,
	actor model.User,
	now time.Time,
	titleChanged, bodyChanged, checklistToggled bool,
	checklistCount, checklistBefore, checklistAfter int,
	labelsChanged bool,
	fieldChangeKeys []string,
	stateChanged bool,
	newState string,
) {
	targetID := strconv.Itoa(updated.Number)
	diffOnly := func() map[string]any {
		return map[string]any{}
	}
	if titleChanged {
		s.enqueueNotificationBestEffort(ctx, NotificationEvent{
			ProjectID: wctx.repo.ProjectID, RepoID: wctx.repo.ID, ActorID: actor.ID,
			EventType: "issue.title_changed", TargetType: "work_item", TargetID: targetID,
			WorkItemNumber: updated.Number,
			Summary:        fmt.Sprintf("issue #%d title changed", updated.Number),
			Diff: map[string]any{
				"old_title": existing.Title, "new_title": updated.Title,
			},
		}, now)
	}
	if bodyChanged {
		s.enqueueNotificationBestEffort(ctx, NotificationEvent{
			ProjectID: wctx.repo.ProjectID, RepoID: wctx.repo.ID, ActorID: actor.ID,
			EventType: "issue.body_edited", TargetType: "work_item", TargetID: targetID,
			WorkItemNumber: updated.Number,
			Summary:        fmt.Sprintf("issue #%d body edited (%d → %d chars)", updated.Number, len(existing.Body), len(updated.Body)),
			Diff: map[string]any{
				"old_length": len(existing.Body), "new_length": len(updated.Body),
			},
		}, now)
	}
	if checklistToggled {
		s.enqueueNotificationBestEffort(ctx, NotificationEvent{
			ProjectID: wctx.repo.ProjectID, RepoID: wctx.repo.ID, ActorID: actor.ID,
			EventType: "issue.checklist_toggled", TargetType: "work_item", TargetID: targetID,
			WorkItemNumber: updated.Number,
			Summary:        fmt.Sprintf("issue #%d checklist toggled (%d item(s))", updated.Number, checklistCount),
			Diff: map[string]any{
				"toggled_count": checklistCount, "checked_before": checklistBefore, "checked_after": checklistAfter,
			},
		}, now)
	}
	changedSet := map[string]struct{}{}
	for _, key := range fieldChangeKeys {
		changedSet[key] = struct{}{}
	}
	for key := range existing.Fields {
		if !jsonEqualRaw(existing.Fields[key], updated.Fields[key]) {
			changedSet[key] = struct{}{}
		}
	}
	for key := range updated.Fields {
		if !jsonEqualRaw(existing.Fields[key], updated.Fields[key]) {
			changedSet[key] = struct{}{}
		}
	}
	if labelsChanged {
		changedSet["labels"] = struct{}{}
	}
	keys := make([]string, 0, len(changedSet))
	for key := range changedSet {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		values := decodeFieldValues(updated.Fields, keys)
		if labelsChanged {
			values["labels"] = updated.Labels
		}
		s.enqueueNotificationBestEffort(ctx, NotificationEvent{
			ProjectID: wctx.repo.ProjectID, RepoID: wctx.repo.ID, ActorID: actor.ID,
			EventType: "issue.field_changed", TargetType: "work_item", TargetID: targetID,
			WorkItemNumber: updated.Number,
			Summary:        fmt.Sprintf("issue #%d fields changed: %s", updated.Number, strings.Join(keys, ", ")),
			Diff:           map[string]any{"fields": values},
		}, now)
	}
	if stateChanged && newState == "closed" {
		s.enqueueNotificationBestEffort(ctx, NotificationEvent{
			ProjectID: wctx.repo.ProjectID, RepoID: wctx.repo.ID, ActorID: actor.ID,
			EventType: "issue.closed", TargetType: "work_item", TargetID: targetID,
			WorkItemNumber: updated.Number,
			Summary:        fmt.Sprintf("closed issue #%d", updated.Number),
			Diff:           diffOnly(),
		}, now)
	}
}

func jsonEqualRaw(a, b json.RawMessage) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == 0 && len(b) == 0
	}
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return string(a) == string(b)
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return string(a) == string(b)
	}
	return fmt.Sprintf("%v", av) == fmt.Sprintf("%v", bv)
}

func (s *Service) enqueueWorkflowIssueFieldNotification(ctx context.Context, wctx workItemContext, item model.WorkItem, eventType, ruleName string, changedFields []string, actor model.User, now time.Time) {
	if len(changedFields) == 0 {
		return
	}
	values := decodeFieldValues(item.Fields, changedFields)
	s.enqueueNotificationBestEffort(ctx, NotificationEvent{
		ProjectID: wctx.repo.ProjectID, RepoID: wctx.repo.ID, ActorID: actor.ID,
		EventType: eventType, TargetType: "work_item", TargetID: strconv.Itoa(item.Number),
		WorkItemNumber: item.Number,
		Summary:        fmt.Sprintf("%s #%d fields changed: %s", item.Kind, item.Number, strings.Join(changedFields, ", ")),
		Diff: map[string]any{
			"fields": values, "rule": ruleName, "source": "workflow",
		},
	}, now)
}
