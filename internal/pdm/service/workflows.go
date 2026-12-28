package service

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/store"
)

type workflowGuardFailure struct {
	Guard   string
	Details map[string]any
}

type workflowGuardContext struct {
	repo      model.Repository
	project   model.Project
	compiled  policypkg.CompiledPolicy
	actor     model.User
	meta      RequestMeta
	now       time.Time
	workItem  *model.WorkItem
	repoMeta  map[string]json.RawMessage
	ignoreOwn bool
}

type workflowAppliedRule struct {
	Name    string
	Actions []policypkg.WorkflowAction
}

type issuePRWorkflowOutcome struct {
	Fields        map[string]json.RawMessage
	ChangedFields []string
	Events        []audit.Event
	AppliedRules  []string
}

func copyRawMap(source map[string]json.RawMessage) map[string]json.RawMessage {
	copied := make(map[string]json.RawMessage, len(source))
	for key, raw := range source {
		copied[key] = append(json.RawMessage(nil), raw...)
	}
	return copied
}

func jsonRawEqual(a, b []byte) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	if len(a) == 0 {
		return false
	}
	if len(b) == 0 {
		return false
	}
	var av, bv any
	if err := json.Unmarshal(a, &av); err != nil {
		return false
	}
	if err := json.Unmarshal(b, &bv); err != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

func (s *Service) effectiveRepoMetadata(compiled policypkg.CompiledPolicy, stored map[string]json.RawMessage) map[string]json.RawMessage {
	effective := make(map[string]json.RawMessage)
	for _, field := range compiled.Metadata.Repo.Fields {
		if field.Default != nil {
			if raw, err := json.Marshal(field.Default); err == nil {
				effective[field.Key] = raw
			}
		}
	}
	for key, raw := range stored {
		effective[key] = append(json.RawMessage(nil), raw...)
	}
	return effective
}

func (s *Service) loadEffectiveRepoMetadata(ctx context.Context, repoID int64, compiled policypkg.CompiledPolicy) (map[string]json.RawMessage, error) {
	stored, err := s.store.GetRepoMetadataValues(ctx, repoID)
	if err != nil {
		return nil, model.NewError("storage_failed", "load repository metadata failed")
	}
	return s.effectiveRepoMetadata(compiled, stored), nil
}

func repoMetadataField(compiled policypkg.CompiledPolicy, key string) (policypkg.FieldSchema, bool) {
	for _, field := range compiled.Metadata.Repo.Fields {
		if field.Key == key {
			return field, true
		}
	}
	return policypkg.FieldSchema{}, false
}

func workItemFieldSchema(compiled policypkg.CompiledPolicy, key string) (policypkg.FieldSchema, bool) {
	for _, field := range compiled.Metadata.WorkItems.Fields {
		if field.Key == key {
			return field, true
		}
	}
	return policypkg.FieldSchema{}, false
}

func rawStringValue(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		return ""
	}
	return value
}

func repoConditionMatches(condition *policypkg.RepoWorkflowCondition, meta map[string]json.RawMessage) bool {
	if condition == nil {
		return true
	}
	raw, ok := meta[condition.Field]
	if !ok {
		return false
	}
	expected, err := json.Marshal(condition.Equals)
	if err != nil {
		return false
	}
	return jsonRawEqual(raw, expected)
}

func issuePRConditionMatches(condition *policypkg.IssuePRWorkflowCondition, item model.WorkItem, fields map[string]json.RawMessage) bool {
	if condition == nil {
		return true
	}
	if condition.IssueType != "" {
		if item.Kind != "issue" || item.IssueTypeSlug != condition.IssueType {
			return false
		}
	}
	if condition.Field != "" {
		raw, ok := fields[condition.Field]
		if !ok {
			return false
		}
		expected, err := json.Marshal(condition.Equals)
		if err != nil {
			return false
		}
		if !jsonRawEqual(raw, expected) {
			return false
		}
	}
	return true
}

func (s *Service) checkWorkflowGuards(ctx context.Context, gc workflowGuardContext, guards []string) ([]workflowGuardFailure, error) {
	failures := make([]workflowGuardFailure, 0)
	for _, guard := range guards {
		switch guard {
		case "locks_empty":
			excludeOwner := int64(0)
			if gc.ignoreOwn {
				excludeOwner = gc.actor.ID
			}
			activeLocks, err := s.store.ListActiveLocks(ctx, gc.repo.ID, excludeOwner, gc.now)
			if err != nil {
				return nil, model.NewError("storage_failed", "check repository locks failed")
			}
			if len(activeLocks) > 0 {
				locks := make([]map[string]any, 0, len(activeLocks))
				for _, lock := range activeLocks {
					ownerUsername := ""
					if owner, err := s.store.GetUserByID(ctx, lock.OwnerID); err == nil {
						ownerUsername = owner.Username
					} else if model.Code(err) != "user_not_found" {
						return nil, model.NewError("storage_failed", "load lock owner failed")
					}
					entry := map[string]any{
						"path": lock.Path, "ownerId": lock.OwnerID, "ownerUsername": ownerUsername,
						"lockGroupId": lock.LockGroupID,
					}
					if lock.ExpiresAt != nil {
						entry["expiresAt"] = *lock.ExpiresAt
					}
					locks = append(locks, entry)
				}
				failures = append(failures, workflowGuardFailure{Guard: guard, Details: map[string]any{
					"activeLocks": true, "activeLockCount": len(activeLocks), "locks": locks,
				}})
			}
		case "ci_passed":
			workItemID := int64(0)
			if gc.workItem != nil {
				workItemID = gc.workItem.ID
			}
			status, found, err := s.store.LatestJobStatus(ctx, gc.repo.ID, workItemID)
			if err != nil {
				return nil, model.NewError("storage_failed", "check latest job status failed")
			}
			if !found || status != string(model.JobPassed) {
				failures = append(failures, workflowGuardFailure{Guard: guard, Details: map[string]any{
					"ciStatus": status, "jobFound": found,
				}})
			}
		case "metadata_required":
			meta := gc.repoMeta
			if meta == nil {
				loaded, err := s.loadEffectiveRepoMetadata(ctx, gc.repo.ID, gc.compiled)
				if err != nil {
					return nil, err
				}
				meta = loaded
			}
			missing := make([]string, 0)
			for _, field := range gc.compiled.Metadata.Repo.Fields {
				if !field.Required {
					continue
				}
				raw, ok := meta[field.Key]
				if !ok || len(raw) == 0 || string(raw) == "null" {
					missing = append(missing, field.Key)
					continue
				}
				if text, isString := field.Default.(string); isString && text != "" {
					_ = text
				}
				if rawStringValue(raw) == "" {
					var probe any
					if err := json.Unmarshal(raw, &probe); err == nil {
						if _, isString := probe.(string); isString {
							missing = append(missing, field.Key)
						}
					}
				}
			}
			if len(missing) > 0 {
				sort.Strings(missing)
				failures = append(failures, workflowGuardFailure{Guard: guard, Details: map[string]any{"missingFields": missing}})
			}
		case "blocking-issues-closed":
			if gc.workItem == nil {
				continue
			}
			related, err := s.store.ListRelatedWorkItems(ctx, gc.workItem.ID)
			if err != nil {
				return nil, model.NewError("storage_failed", "load work item relations failed")
			}
			blocking := make([]map[string]any, 0)
			for _, rel := range related {
				if rel.RelationType != "blocks" || rel.Kind != "issue" || rel.State == "closed" {
					continue
				}
				blocking = append(blocking, map[string]any{
					"number": rel.Number, "state": rel.State, "relation": rel.RelationType, "direction": rel.Direction,
				})
			}
			if len(blocking) > 0 {
				failures = append(failures, workflowGuardFailure{Guard: guard, Details: map[string]any{"blockingIssues": blocking}})
			}
		case "sub-issues-completed":
			if gc.workItem == nil {
				continue
			}
			related, err := s.store.ListRelatedWorkItems(ctx, gc.workItem.ID)
			if err != nil {
				return nil, model.NewError("storage_failed", "load work item relations failed")
			}
			open := make([]map[string]any, 0)
			for _, rel := range related {
				if rel.RelationType != "sub_issue" || rel.Direction != "outgoing" {
					continue
				}
				if rel.State == "closed" || rel.State == "released" {
					continue
				}
				open = append(open, map[string]any{
					"number": rel.Number, "state": rel.State, "relation": rel.RelationType,
				})
			}
			if len(open) > 0 {
				failures = append(failures, workflowGuardFailure{Guard: guard, Details: map[string]any{"openSubIssues": open}})
			}
		default:
			failures = append(failures, workflowGuardFailure{Guard: guard, Details: map[string]any{"unsupportedGuard": true}})
		}
	}
	return failures, nil
}

func workflowGuardError(workflow, event, rule string, failures []workflowGuardFailure) error {
	guards := make([]string, 0, len(failures))
	for _, failure := range failures {
		guards = append(guards, failure.Guard)
	}
	details := map[string]any{
		"workflow":     workflow,
		"event":        event,
		"rule":         rule,
		"guard":        failures[0].Guard,
		"failedGuards": guards,
	}
	if failures[0].Details != nil {
		details["details"] = failures[0].Details
	}
	return model.NewErrorWithDetails("workflow_guard_failed", "workflow guard failed", details)
}

type workflowGuardErrorSet struct {
	Errors []*model.Error
}

func (e *workflowGuardErrorSet) Error() string {
	return "workflow guard failed"
}

func workflowActionAudit(action policypkg.WorkflowAction) map[string]any {
	entry := map[string]any{"type": action.Type}
	if action.Field != "" {
		entry["field"] = action.Field
	}
	if action.Value != nil {
		entry["value"] = action.Value
	}
	if action.Team != "" {
		entry["team"] = action.Team
	}
	if len(action.Teams) > 0 {
		entry["teams"] = append([]string{}, action.Teams...)
	}
	return entry
}

func (s *Service) recordWorkflowGuardFailure(
	ctx context.Context,
	workflow, event, rule string,
	failures []workflowGuardFailure,
	repoID, actorID int64,
	meta RequestMeta,
	now time.Time,
) error {
	guards := make([]string, 0, len(failures))
	for _, failure := range failures {
		guards = append(guards, failure.Guard)
	}
	metadata := map[string]any{
		"workflow":     workflow,
		"event":        event,
		"rule":         rule,
		"failedGuards": guards,
	}
	if failures[0].Details != nil {
		metadata["details"] = failures[0].Details
	}
	if err := s.store.RecordAuditEvent(ctx, audit.Event{
		Action:    "workflow.guard_failed",
		ActorID:   audit.Ptr(actorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(repoID),
		Origin:    normalizeMetaOrigin(meta),
		IPAddress: meta.IPAddress,
		Metadata:  metadata,
		CreatedAt: now,
	}); err != nil {
		return model.NewError("storage_failed", "record workflow guard failure failed")
	}
	return nil
}

func (s *Service) recordWorkflowGuardFailureFromBlocker(
	ctx context.Context,
	repoID, actorID int64,
	blocker model.PullRequestBlocker,
	meta RequestMeta,
	now time.Time,
) error {
	metadata := map[string]any{}
	for _, key := range []string{"workflow", "event", "rule", "guard", "failedGuards", "details"} {
		if value, ok := blocker.Details[key]; ok {
			metadata[key] = value
		}
	}
	if err := s.store.RecordAuditEvent(ctx, audit.Event{
		Action:    "workflow.guard_failed",
		ActorID:   audit.Ptr(actorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(repoID),
		Origin:    normalizeMetaOrigin(meta),
		IPAddress: meta.IPAddress,
		Metadata:  metadata,
		CreatedAt: now,
	}); err != nil {
		return model.NewError("storage_failed", "record workflow guard failure failed")
	}
	return nil
}

func (s *Service) validateRepoWorkflowFieldValue(
	ctx context.Context,
	wctx workItemContext,
	field policypkg.FieldSchema,
	value any,
	teams map[string]struct{},
) error {
	diag, err := s.validateWorkItemFieldValue(ctx, wctx, field, value, teams)
	if err != nil {
		return err
	}
	if diag != nil {
		return model.NewErrorWithDetails("workflow_action_failed", "workflow action value is invalid", map[string]any{
			"field": field.Key, "code": diag.Code, "message": diag.Message,
		})
	}
	return nil
}

// evaluateRepoWorkflowRules evaluates compiled repo-lifecycle rules for one
// event in compiled rule order, mutating working metadata via actions. Guard
// failures record workflow.guard_failed and return workflow_guard_failed.
func (s *Service) evaluateRepoWorkflowRules(
	ctx context.Context,
	wctx workItemContext,
	event string,
	working map[string]json.RawMessage,
	actor model.User,
	meta RequestMeta,
	now time.Time,
	ignoreOwnLocks bool,
	workItem *model.WorkItem,
	recordGuardFailures bool,
) ([]workflowAppliedRule, []audit.Event, error) {
	applied := make([]workflowAppliedRule, 0)
	events := make([]audit.Event, 0)
	guardErrors := make([]*model.Error, 0)
	teams := make(map[string]struct{}, len(wctx.compiled.RBAC.Teams))
	for _, team := range wctx.compiled.RBAC.Teams {
		teams[team.Slug] = struct{}{}
	}
	for _, rule := range wctx.compiled.Workflows.RepoLifecycle {
		if rule.Event != event {
			continue
		}
		if !repoConditionMatches(rule.When, working) {
			continue
		}
		gc := workflowGuardContext{
			repo: wctx.repo, project: wctx.project, compiled: wctx.compiled,
			actor: actor, meta: meta, now: now, workItem: workItem,
			repoMeta: copyRawMap(working), ignoreOwn: ignoreOwnLocks,
		}
		failures, err := s.checkWorkflowGuards(ctx, gc, rule.Guards)
		if err != nil {
			return applied, events, err
		}
		if len(failures) > 0 {
			guardErr := workflowGuardError("repo-lifecycle", event, rule.Name, failures)
			if recordGuardFailures {
				if err := s.recordWorkflowGuardFailure(ctx, "repo-lifecycle", event, rule.Name, failures, wctx.repo.ID, actor.ID, meta, now); err != nil {
					return applied, events, err
				}
				return applied, events, guardErr
			}
			if domainErr, ok := guardErr.(*model.Error); ok {
				guardErrors = append(guardErrors, domainErr)
			}
			continue
		}
		for _, action := range rule.Actions {
			switch action.Type {
			case "set-repo-metadata":
				field, ok := repoMetadataField(wctx.compiled, action.Field)
				if !ok {
					return applied, events, model.NewError("storage_failed", "workflow action references unknown field")
				}
				if err := s.validateRepoWorkflowFieldValue(ctx, wctx, field, action.Value, teams); err != nil {
					return applied, events, err
				}
				raw, err := json.Marshal(action.Value)
				if err != nil {
					return applied, events, model.NewError("storage_failed", "encode workflow action value failed")
				}
				if !jsonRawEqual(working[action.Field], raw) {
					working[action.Field] = raw
				}
			case "set-repo-readonly", "hide-repo-from-teams":
				// State-based narrowing is derived from persisted metadata by the compiled policy.
			default:
				return applied, events, model.NewError("storage_failed", "unsupported repo workflow action")
			}
		}
		actions := make([]map[string]any, 0, len(rule.Actions))
		for _, action := range rule.Actions {
			actions = append(actions, workflowActionAudit(action))
		}
		events = append(events, audit.Event{
			Action:    "workflow.rule_applied",
			ActorID:   audit.Ptr(actor.ID),
			ScopeType: audit.ScopeRepo,
			ScopeID:   audit.Ptr(wctx.repo.ID),
			Origin:    normalizeMetaOrigin(meta),
			IPAddress: meta.IPAddress,
			Metadata: map[string]any{
				"workflow": "repo-lifecycle",
				"rule":     rule.Name,
				"event":    event,
				"actions":  actions,
			},
			CreatedAt: now,
		})
		applied = append(applied, workflowAppliedRule{Name: rule.Name, Actions: rule.Actions})
	}
	if len(guardErrors) == 1 {
		return applied, events, guardErrors[0]
	}
	if len(guardErrors) > 1 {
		return applied, events, &workflowGuardErrorSet{Errors: guardErrors}
	}
	return applied, events, nil
}

func (s *Service) commitRepoMetadataChanges(
	ctx context.Context,
	repo model.Repository,
	before, working map[string]json.RawMessage,
	ruleEvents []audit.Event,
	actorID int64,
	meta RequestMeta,
	now time.Time,
) error {
	keySet := map[string]struct{}{}
	for key := range before {
		keySet[key] = struct{}{}
	}
	for key := range working {
		keySet[key] = struct{}{}
	}
	keys := make([]string, 0, len(keySet))
	for key := range keySet {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	changedKeys := make([]string, 0)
	changedValues := map[string]any{}
	for _, key := range keys {
		if jsonRawEqual(before[key], working[key]) {
			continue
		}
		changedKeys = append(changedKeys, key)
		raw, ok := working[key]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			changedValues[key] = nil
			if err := s.store.DeleteRepoMetadataValue(ctx, store.DeleteRepoMetadataValueParams{
				RepoID: repo.ID, FieldKey: key, UpdatedBy: actorID,
				Origin: normalizeMetaOrigin(meta), IPAddress: meta.IPAddress, Now: now,
			}); err != nil {
				return model.NewError("storage_failed", "delete repository metadata failed")
			}
			continue
		}
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err == nil {
			changedValues[key] = decoded
		} else {
			changedValues[key] = string(raw)
		}
		if err := s.store.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
			RepoID: repo.ID, FieldKey: key, ValueJSON: string(raw), UpdatedBy: actorID,
			Origin: normalizeMetaOrigin(meta), IPAddress: meta.IPAddress, Now: now,
		}); err != nil {
			return model.NewError("storage_failed", "update repository metadata failed")
		}
	}
	for _, event := range ruleEvents {
		if err := s.store.RecordAuditEvent(ctx, event); err != nil {
			return model.NewError("storage_failed", "record workflow audit failed")
		}
	}
	if len(changedKeys) > 0 {
		s.enqueueNotificationBestEffort(ctx, NotificationEvent{
			ProjectID: repo.ProjectID, RepoID: repo.ID, ActorID: actorID,
			EventType: "repo.metadata_changed", TargetType: "repository", TargetID: strconv.FormatInt(repo.ID, 10),
			Summary: fmt.Sprintf("repository metadata changed: %s", strings.Join(changedKeys, ", ")),
			Diff:    map[string]any{"fields": changedValues},
		}, now)
	}
	return nil
}

// evaluateIssuePRWorkflowRules evaluates compiled issues-pr rules for one
// event in compiled rule order against item fields, returning updated fields
// and audit/domain events without persisting them.
func (s *Service) evaluateIssuePRWorkflowRules(
	ctx context.Context,
	wctx workItemContext,
	item model.WorkItem,
	event string,
	actor model.User,
	meta RequestMeta,
	now time.Time,
	recordGuardFailures bool,
) (issuePRWorkflowOutcome, error) {
	working := copyRawMap(item.Fields)
	if working == nil {
		working = map[string]json.RawMessage{}
	}
	outcome := issuePRWorkflowOutcome{Fields: working}
	repoMeta, err := s.loadEffectiveRepoMetadata(ctx, wctx.repo.ID, wctx.compiled)
	if err != nil {
		return outcome, err
	}
	teams := make(map[string]struct{}, len(wctx.compiled.RBAC.Teams))
	for _, team := range wctx.compiled.RBAC.Teams {
		teams[team.Slug] = struct{}{}
	}
	changedSet := map[string]struct{}{}
	guardErrors := make([]*model.Error, 0)
	eventPrefix := "issue"
	if item.Kind == "pr" {
		eventPrefix = "pr"
	}
	for _, rule := range wctx.compiled.Workflows.IssuesPR {
		if rule.Event != event {
			continue
		}
		if !issuePRConditionMatches(rule.When, item, working) {
			continue
		}
		gc := workflowGuardContext{
			repo: wctx.repo, project: wctx.project, compiled: wctx.compiled,
			actor: actor, meta: meta, now: now, workItem: &item, repoMeta: repoMeta,
		}
		failures, err := s.checkWorkflowGuards(ctx, gc, rule.Guards)
		if err != nil {
			return outcome, err
		}
		if len(failures) > 0 {
			guardErr := workflowGuardError("issues-pr", event, rule.Name, failures)
			if recordGuardFailures {
				if err := s.recordWorkflowGuardFailure(ctx, "issues-pr", event, rule.Name, failures, wctx.repo.ID, actor.ID, meta, now); err != nil {
					return outcome, err
				}
				return outcome, guardErr
			}
			if domainErr, ok := guardErr.(*model.Error); ok {
				guardErrors = append(guardErrors, domainErr)
			}
			continue
		}
		ruleChanged := map[string]json.RawMessage{}
		reviewerAssigned := ""
		reviewerField := ""
		for _, action := range rule.Actions {
			switch action.Type {
			case "set-work-item-field":
				field, ok := workItemFieldSchema(wctx.compiled, action.Field)
				if !ok {
					return outcome, model.NewError("storage_failed", "workflow action references unknown field")
				}
				if err := s.validateRepoWorkflowFieldValue(ctx, wctx, field, action.Value, teams); err != nil {
					return outcome, err
				}
				raw, err := json.Marshal(action.Value)
				if err != nil {
					return outcome, model.NewError("storage_failed", "encode workflow action value failed")
				}
				if !jsonRawEqual(working[action.Field], raw) {
					working[action.Field] = raw
					ruleChanged[action.Field] = raw
				}
			case "assign-reviewer":
				members, err := s.store.ListTeamMembers(ctx, wctx.project.ID, action.Team)
				if err != nil {
					return outcome, model.NewError("storage_failed", "load team members failed")
				}
				if len(members) == 0 {
					continue
				}
				assigneeField := ""
				if _, ok := workItemFieldSchema(wctx.compiled, "assignee"); ok {
					assigneeField = "assignee"
				} else {
					for _, field := range wctx.compiled.Metadata.WorkItems.Fields {
						if field.Type == "user" {
							assigneeField = field.Key
							break
						}
					}
				}
				if assigneeField == "" {
					continue
				}
				raw, err := json.Marshal(members[0].Username)
				if err != nil {
					return outcome, model.NewError("storage_failed", "encode reviewer assignment failed")
				}
				if !jsonRawEqual(working[assigneeField], raw) {
					working[assigneeField] = raw
					ruleChanged[assigneeField] = raw
					reviewerField = assigneeField
				}
				reviewerAssigned = members[0].Username
			default:
				return outcome, model.NewError("storage_failed", "unsupported work item workflow action")
			}
		}
		actions := make([]map[string]any, 0, len(rule.Actions))
		for _, action := range rule.Actions {
			actions = append(actions, workflowActionAudit(action))
		}
		ruleMetadata := map[string]any{
			"workflow":   "issues-pr",
			"rule":       rule.Name,
			"event":      event,
			"actions":    actions,
			"workItemId": item.ID,
			"number":     item.Number,
			"kind":       item.Kind,
		}
		if reviewerAssigned != "" {
			ruleMetadata["reviewerUsername"] = reviewerAssigned
		}
		outcome.Events = append(outcome.Events, audit.Event{
			Action:    "workflow.rule_applied",
			ActorID:   audit.Ptr(actor.ID),
			ScopeType: audit.ScopeRepo,
			ScopeID:   audit.Ptr(wctx.repo.ID),
			Origin:    normalizeMetaOrigin(meta),
			IPAddress: meta.IPAddress,
			Metadata:  ruleMetadata,
			CreatedAt: now,
		})
		changedKeys := make([]string, 0, len(ruleChanged))
		for key := range ruleChanged {
			changedKeys = append(changedKeys, key)
			changedSet[key] = struct{}{}
		}
		sort.Strings(changedKeys)
		if len(changedKeys) > 0 {
			values := make(map[string]json.RawMessage, len(ruleChanged))
			for _, key := range changedKeys {
				values[key] = ruleChanged[key]
			}
			outcome.Events = append(outcome.Events, audit.Event{
				Action:    eventPrefix + ".field_changed",
				ActorID:   audit.Ptr(actor.ID),
				ScopeType: audit.ScopeRepo,
				ScopeID:   audit.Ptr(wctx.repo.ID),
				Origin:    normalizeMetaOrigin(meta),
				IPAddress: meta.IPAddress,
				Metadata: map[string]any{
					"workItemId":    item.ID,
					"number":        item.Number,
					"changedFields": changedKeys,
					"values":        values,
					"source":        "workflow",
					"rule":          rule.Name,
				},
				CreatedAt: now,
			})
		}
		if reviewerAssigned != "" {
			outcome.Events = append(outcome.Events, audit.Event{
				Action:    eventPrefix + ".reviewer_assigned",
				ActorID:   audit.Ptr(actor.ID),
				ScopeType: audit.ScopeRepo,
				ScopeID:   audit.Ptr(wctx.repo.ID),
				Origin:    normalizeMetaOrigin(meta),
				IPAddress: meta.IPAddress,
				Metadata: map[string]any{
					"workItemId":       item.ID,
					"number":           item.Number,
					"team":             actionTeamForRule(rule),
					"reviewerUsername": reviewerAssigned,
					"field":            reviewerField,
					"rule":             rule.Name,
				},
				CreatedAt: now,
			})
		}
		outcome.AppliedRules = append(outcome.AppliedRules, rule.Name)
	}
	outcome.Fields = working
	changed := make([]string, 0, len(changedSet))
	for key := range changedSet {
		changed = append(changed, key)
	}
	sort.Strings(changed)
	outcome.ChangedFields = changed
	if len(guardErrors) == 1 {
		return outcome, guardErrors[0]
	}
	if len(guardErrors) > 1 {
		return outcome, &workflowGuardErrorSet{Errors: guardErrors}
	}
	return outcome, nil
}

func actionTeamForRule(rule policypkg.IssuePRWorkflowRule) string {
	for _, action := range rule.Actions {
		if action.Type == "assign-reviewer" {
			return action.Team
		}
	}
	return ""
}

func (s *Service) applyIssuePRWorkflowOutcome(
	ctx context.Context,
	wctx workItemContext,
	item model.WorkItem,
	outcome issuePRWorkflowOutcome,
	now time.Time,
) (model.WorkItem, error) {
	if len(outcome.ChangedFields) == 0 {
		for _, event := range outcome.Events {
			if err := s.store.RecordAuditEvent(ctx, event); err != nil {
				return item, model.NewError("storage_failed", "record workflow audit failed")
			}
		}
		return item, nil
	}
	if err := s.store.UpdateWorkItem(ctx, store.UpdateWorkItemParams{
		WorkItemID: item.ID, RepoID: wctx.repo.ID, Number: item.Number,
		Title: item.Title, Body: item.Body, State: item.State, Labels: item.Labels,
		Fields: outcome.Fields, ClosedAt: item.ClosedAt, UpdatedAt: now, Events: outcome.Events,
	}); err != nil {
		return item, wrapWorkItemStorage(err)
	}
	reloaded, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, item.Number)
	if err != nil {
		return item, wrapWorkItemStorage(err)
	}
	return s.hydrateWorkItem(ctx, reloaded)
}

func (s *Service) processIssuePRWorkflowEvent(
	ctx context.Context,
	wctx workItemContext,
	item model.WorkItem,
	event string,
	actor model.User,
	meta RequestMeta,
	now time.Time,
) (model.WorkItem, issuePRWorkflowOutcome, error) {
	outcome, err := s.evaluateIssuePRWorkflowRules(ctx, wctx, item, event, actor, meta, now, true)
	if err != nil {
		return item, outcome, err
	}
	updated, err := s.applyIssuePRWorkflowOutcome(ctx, wctx, item, outcome, now)
	if err != nil {
		return item, outcome, err
	}
	return updated, outcome, nil
}

func (s *Service) workflowRepoWctx(ctx context.Context, repo model.Repository, project model.Project, compiled policypkg.CompiledPolicy, access repoAccessDecision) workItemContext {
	return workItemContext{repo: repo, project: project, compiled: compiled, access: access}
}

// subIssuesCompletedGuardError is used by tests/helpers to format context if needed.
var _ = fmt.Sprintf

func (s *Service) processFirstCheckinWorkflow(ctx context.Context, repo model.Repository, actor model.User, meta RequestMeta, now time.Time) error {
	project, err := s.store.GetProjectByID(ctx, repo.ProjectID)
	if err != nil {
		return model.NewError("storage_failed", "load project for workflow failed")
	}
	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return nil
		}
		return wrapPolicyStorageError(err)
	}
	wctx := workItemContext{repo: repo, project: project, compiled: compiled}
	before, err := s.loadEffectiveRepoMetadata(ctx, repo.ID, compiled)
	if err != nil {
		return err
	}
	working := copyRawMap(before)
	_, events, err := s.evaluateRepoWorkflowRules(ctx, wctx, "repo.first_checkin", working, actor, meta, now, true, nil, true)
	if err != nil {
		if model.Code(err) == "workflow_guard_failed" {
			return nil
		}
		return err
	}
	return s.commitRepoMetadataChanges(ctx, repo, before, working, events, actor.ID, meta, now)
}

func (s *Service) processSubIssuesCompleted(ctx context.Context, wctx workItemContext, closedItem model.WorkItem, actor model.User, meta RequestMeta, now time.Time) error {
	relations, err := s.store.ListWorkItemRelations(ctx, closedItem.ID)
	if err != nil {
		return wrapWorkItemStorage(err)
	}
	candidateSet := map[int64]struct{}{}
	hasOutgoingChildren := false
	for _, rel := range relations {
		if rel.RelationType != "sub_issue" {
			continue
		}
		if rel.DstItemID == closedItem.ID {
			candidateSet[rel.SrcItemID] = struct{}{}
		}
		if rel.SrcItemID == closedItem.ID {
			hasOutgoingChildren = true
		}
	}
	if hasOutgoingChildren {
		candidateSet[closedItem.ID] = struct{}{}
	}
	candidates := make([]int64, 0, len(candidateSet))
	for id := range candidateSet {
		candidates = append(candidates, id)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i] < candidates[j] })
	for _, candidateID := range candidates {
		parentCore, err := s.store.GetWorkItemByID(ctx, candidateID)
		if err != nil {
			if model.Code(err) == "not_found" {
				continue
			}
			return wrapWorkItemStorage(err)
		}
		parentRelations, err := s.store.ListWorkItemRelations(ctx, parentCore.ID)
		if err != nil {
			return wrapWorkItemStorage(err)
		}
		hasChild := false
		allCompleted := true
		for _, rel := range parentRelations {
			if rel.RelationType != "sub_issue" || rel.SrcItemID != parentCore.ID {
				continue
			}
			hasChild = true
			child, err := s.store.GetWorkItemByID(ctx, rel.DstItemID)
			if err != nil {
				if model.Code(err) == "not_found" {
					allCompleted = false
					break
				}
				return wrapWorkItemStorage(err)
			}
			if child.State != "closed" && child.State != "released" {
				allCompleted = false
				break
			}
		}
		if !hasChild || !allCompleted {
			continue
		}
		parent, err := s.hydrateWorkItem(ctx, parentCore)
		if err != nil {
			return err
		}
		updatedParent, outcome, err := s.processIssuePRWorkflowEvent(ctx, wctx, parent, "issue.sub_issues_completed", actor, meta, now)
		if err != nil {
			return err
		}
		if len(outcome.ChangedFields) > 0 {
			s.enqueueWorkflowIssueFieldNotification(ctx, wctx, updatedParent, "issue.field_changed", "sub-issues-completed", outcome.ChangedFields, actor, now)
		}
	}
	return nil
}

func (s *Service) processJobCIWorkflow(ctx context.Context, job model.Job, meta RequestMeta) {
	if job.WorkItemID == nil || *job.WorkItemID <= 0 {
		return
	}
	item, err := s.store.GetWorkItemByID(ctx, *job.WorkItemID)
	if err != nil || item.Kind != "pr" {
		return
	}
	repo, err := s.store.GetRepositoryByID(ctx, item.RepoID)
	if err != nil {
		return
	}
	project, err := s.store.GetProjectByID(ctx, repo.ProjectID)
	if err != nil {
		return
	}
	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		return
	}
	wctx := workItemContext{repo: repo, project: project, compiled: compiled}
	hydrated, err := s.hydrateWorkItem(ctx, item)
	if err != nil {
		return
	}
	now := time.Now().UTC()
	outcome, err := s.evaluateIssuePRWorkflowRules(ctx, wctx, hydrated, "pr.ci_completed", model.User{}, meta, now, true)
	if err != nil {
		return
	}
	if len(outcome.ChangedFields) > 0 || len(outcome.Events) > 0 {
		_, _ = s.applyIssuePRWorkflowOutcome(ctx, wctx, hydrated, outcome, now)
	}
}
