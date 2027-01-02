package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/store"
)

// CreateIssueInput is the API input for creating an issue WorkItem.
type CreateIssueInput struct {
	Kind          string                     `json:"kind,omitempty"`
	IssueType     string                     `json:"issue_type,omitempty"`
	IssueTypeSlug string                     `json:"issue_type_slug,omitempty"`
	Title         string                     `json:"title"`
	Body          string                     `json:"body"`
	Labels        []string                   `json:"labels,omitempty"`
	Fields        map[string]json.RawMessage `json:"fields,omitempty"`
	SourceBranch  string                     `json:"source_branch,omitempty"`
	TargetBranch  string                     `json:"target_branch,omitempty"`
}

// PatchWorkItemInput is the API input for patching an issue WorkItem.
type PatchWorkItemInput struct {
	Title  *string                    `json:"title,omitempty"`
	Body   *string                    `json:"body,omitempty"`
	State  *string                    `json:"state,omitempty"`
	Labels *[]string                  `json:"labels,omitempty"`
	Fields map[string]json.RawMessage `json:"fields,omitempty"`
}

// AddCommentInput is the API input for adding a comment.
type AddCommentInput struct {
	Body string `json:"body"`
}

// AddRelationInput is the API input for adding a typed relation.
type AddRelationInput struct {
	RelationType string `json:"relation_type,omitempty"`
	Type         string `json:"type,omitempty"`
	TargetNumber int    `json:"target_number"`
}

// SetLinkedPathsInput is the API input for replacing linked repository paths.
type SetLinkedPathsInput struct {
	Paths []string `json:"paths"`
}

// WorkItemListFilter narrows deterministic work item listing.
type WorkItemListFilter struct {
	Kind                  string
	State                 string
	IssueType             string
	HasAttachments        *bool
	AttachmentPath        string
	AttachmentContentType string
}

// LinkedPathsResult is the linked paths response.
type LinkedPathsResult struct {
	WorkItemID int64    `json:"work_item_id"`
	Number     int      `json:"number"`
	Paths      []string `json:"paths"`
}

type workItemContext struct {
	repo     model.Repository
	project  model.Project
	compiled policypkg.CompiledPolicy
	access   repoAccessDecision
}

func (s *Service) loadWorkItemContext(ctx context.Context, actor model.User, repoID int64, permission string) (workItemContext, error) {
	repo, project, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return workItemContext{}, err
	}
	if decision.Archived && !archiveReadOnlyPermission(permission) {
		return workItemContext{}, decision.archivedError()
	}
	if !decision.allows(permission) {
		return workItemContext{}, model.ErrForbidden
	}
	if permission == PermissionWorkItemsWrite && repo.IsConfigRepo && !decision.allows(PermissionPolicyAdmin) {
		return workItemContext{}, model.ErrForbidden
	}
	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		return workItemContext{}, wrapPolicyStorageError(err)
	}
	return workItemContext{repo: repo, project: project, compiled: compiled, access: decision}, nil
}

func wrapWorkItemStorage(err error) error {
	if err == nil {
		return nil
	}
	var domainErr *model.Error
	if errors.As(err, &domainErr) {
		return err
	}
	return model.NewError("storage_failed", "work item storage operation failed")
}

func (s *Service) hydrateWorkItem(ctx context.Context, item model.WorkItem) (model.WorkItem, error) {
	fields, err := s.store.ListWorkItemMetadataValues(ctx, item.ID)
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	item.Fields = fields
	paths, err := s.store.ListWorkItemLinkedPaths(ctx, item.ID)
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	if paths == nil {
		paths = []string{}
	}
	item.LinkedPaths = paths
	attachments, err := s.hydrateWorkItemAttachments(ctx, item.ID)
	if err != nil {
		return model.WorkItem{}, err
	}
	item.Attachments = attachments
	relations, err := s.store.ListWorkItemRelations(ctx, item.ID)
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	if len(relations) == 0 {
		relations = []model.WorkItemRelation{}
	}
	item.Relations = relations
	if item.Kind == "pr" {
		reviews, err := s.store.ListWorkItemReviews(ctx, item.ID)
		if err != nil {
			return model.WorkItem{}, wrapWorkItemStorage(err)
		}
		if reviews == nil {
			reviews = []model.WorkItemReview{}
		}
		item.Reviews = reviews
		if item.State != "released" && strings.TrimSpace(item.SourceBranch) != "" {
			repoDir := gitstore.BarePath(s.gitRoot, item.RepoID)
			if head, exists, headErr := gitstore.Head(ctx, repoDir, item.SourceBranch); headErr == nil && exists {
				item.HeadSHA = head
			}
		}
	}
	if item.Labels == nil {
		item.Labels = []string{}
	}
	return item, nil
}

func compiledIssueType(compiled policypkg.CompiledPolicy, slug string) (policypkg.IssueType, bool) {
	for _, issueType := range compiled.Metadata.WorkItems.IssueTypes {
		if issueType.Slug == slug {
			return issueType, true
		}
	}
	return policypkg.IssueType{}, false
}

func (s *Service) validateWorkItemFields(
	ctx context.Context,
	wctx workItemContext,
	issueType policypkg.IssueType,
	provided map[string]json.RawMessage,
	existing map[string]json.RawMessage,
) (map[string]json.RawMessage, []model.WorkItemFieldDiagnostic, error) {
	fieldDefs := make(map[string]policypkg.FieldSchema, len(wctx.compiled.Metadata.WorkItems.Fields))
	for _, field := range wctx.compiled.Metadata.WorkItems.Fields {
		fieldDefs[field.Key] = field
	}
	allowed := make(map[string]struct{}, len(issueType.Fields))
	for _, key := range issueType.Fields {
		allowed[key] = struct{}{}
	}
	teams := make(map[string]struct{}, len(wctx.compiled.RBAC.Teams))
	for _, team := range wctx.compiled.RBAC.Teams {
		teams[team.Slug] = struct{}{}
	}
	base := make(map[string]json.RawMessage, len(existing))
	for key, raw := range existing {
		base[key] = append(json.RawMessage(nil), raw...)
	}
	diagnostics := make([]model.WorkItemFieldDiagnostic, 0)
	keys := make([]string, 0, len(provided))
	for key := range provided {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		field, known := fieldDefs[key]
		if !known {
			diagnostics = append(diagnostics, model.WorkItemFieldDiagnostic{
				Field: key, Code: "unknown_field", Message: "field is not defined in metadata/issues-pr.yaml",
			})
			continue
		}
		if _, ok := allowed[key]; !ok {
			diagnostics = append(diagnostics, model.WorkItemFieldDiagnostic{
				Field: key, Code: "not_allowed_for_issue_type", Message: fmt.Sprintf("field is not allowed for issue type %q", issueType.Slug),
			})
			continue
		}
		raw := provided[key]
		if len(raw) == 0 || string(raw) == "null" {
			delete(base, key)
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			diagnostics = append(diagnostics, model.WorkItemFieldDiagnostic{
				Field: key, Code: "invalid_value", Message: "value must be valid JSON",
			})
			continue
		}
		diag, err := s.validateWorkItemFieldValue(ctx, wctx, field, value, teams)
		if err != nil {
			return nil, nil, err
		}
		if diag != nil {
			diagnostics = append(diagnostics, *diag)
			continue
		}
		canonical, err := json.Marshal(value)
		if err != nil {
			diagnostics = append(diagnostics, model.WorkItemFieldDiagnostic{
				Field: key, Code: "invalid_value", Message: "value cannot be encoded",
			})
			continue
		}
		base[key] = canonical
	}
	effective := make(map[string]json.RawMessage, len(issueType.Fields))
	for _, key := range issueType.Fields {
		field, known := fieldDefs[key]
		if !known {
			continue
		}
		if raw, ok := base[key]; ok && len(raw) > 0 {
			effective[key] = raw
			continue
		}
		if field.Default != nil {
			canonical, err := json.Marshal(field.Default)
			if err != nil {
				return nil, nil, model.NewError("storage_failed", "encode field default failed")
			}
			effective[key] = canonical
			continue
		}
		if field.Required {
			diagnostics = append(diagnostics, model.WorkItemFieldDiagnostic{
				Field: key, Code: "missing_required", Message: "required field is missing",
			})
		}
	}
	sort.SliceStable(diagnostics, func(i, j int) bool {
		if diagnostics[i].Field != diagnostics[j].Field {
			return diagnostics[i].Field < diagnostics[j].Field
		}
		if diagnostics[i].Code != diagnostics[j].Code {
			return diagnostics[i].Code < diagnostics[j].Code
		}
		return diagnostics[i].Message < diagnostics[j].Message
	})
	return effective, diagnostics, nil
}

func (s *Service) validateWorkItemFieldValue(
	ctx context.Context,
	wctx workItemContext,
	field policypkg.FieldSchema,
	value any,
	teams map[string]struct{},
) (*model.WorkItemFieldDiagnostic, error) {
	invalid := func(message string) *model.WorkItemFieldDiagnostic {
		return &model.WorkItemFieldDiagnostic{Field: field.Key, Code: "invalid_value", Message: message}
	}
	switch field.Type {
	case "string":
		if _, ok := value.(string); !ok {
			return invalid("value must be a string"), nil
		}
	case "single-select":
		text, ok := value.(string)
		if !ok {
			return invalid("value must be a string"), nil
		}
		if !stringInSlice(text, field.Options) {
			return invalid(fmt.Sprintf("value %q is not an allowed option", text)), nil
		}
	case "multi-select":
		values, ok := stringListValue(value)
		if !ok {
			return invalid("value must be a list of strings"), nil
		}
		seen := map[string]struct{}{}
		for _, item := range values {
			if !stringInSlice(item, field.Options) {
				return invalid(fmt.Sprintf("value %q is not an allowed option", item)), nil
			}
			if _, exists := seen[item]; exists {
				return &model.WorkItemFieldDiagnostic{Field: field.Key, Code: "duplicate_value", Message: fmt.Sprintf("duplicate value %q", item)}, nil
			}
			seen[item] = struct{}{}
		}
	case "labels":
		values, ok := stringListValue(value)
		if !ok {
			return invalid("value must be a list of strings"), nil
		}
		seen := map[string]struct{}{}
		for _, item := range values {
			if strings.TrimSpace(item) == "" {
				return invalid("label must not be empty"), nil
			}
			if _, exists := seen[item]; exists {
				return &model.WorkItemFieldDiagnostic{Field: field.Key, Code: "duplicate_value", Message: fmt.Sprintf("duplicate label %q", item)}, nil
			}
			seen[item] = struct{}{}
		}
	case "user":
		username, ok := value.(string)
		if !ok || strings.TrimSpace(username) == "" {
			return invalid("value must be a non-empty username"), nil
		}
		user, err := s.store.GetUserByUsername(ctx, strings.TrimSpace(username))
		if err != nil {
			if model.Code(err) == "not_found" {
				return &model.WorkItemFieldDiagnostic{Field: field.Key, Code: "unknown_reference", Message: fmt.Sprintf("user %q does not exist", username)}, nil
			}
			return nil, wrapWorkItemStorage(err)
		}
		if !user.IsInstanceAdmin && user.ID != wctx.project.OwnerID {
			teamSlugs, err := s.store.ListUserTeamSlugs(ctx, wctx.project.ID, user.ID)
			if err != nil {
				return nil, wrapWorkItemStorage(err)
			}
			if len(teamSlugs) == 0 {
				return &model.WorkItemFieldDiagnostic{Field: field.Key, Code: "unknown_reference", Message: fmt.Sprintf("user %q is not a project member", username)}, nil
			}
		}
	case "team":
		teamSlug, ok := value.(string)
		if !ok || strings.TrimSpace(teamSlug) == "" {
			return invalid("value must be a non-empty team slug"), nil
		}
		if _, exists := teams[teamSlug]; !exists {
			return &model.WorkItemFieldDiagnostic{Field: field.Key, Code: "unknown_reference", Message: fmt.Sprintf("team %q is not defined in rbac/teams.yaml", teamSlug)}, nil
		}
	case "date":
		text, ok := value.(string)
		if !ok {
			return invalid("value must be a YYYY-MM-DD date string"), nil
		}
		if _, err := time.Parse("2006-01-02", text); err != nil {
			return invalid("value must be a YYYY-MM-DD date string"), nil
		}
	case "number":
		switch value.(type) {
		case int, int64, uint64, float64:
		default:
			return invalid("value must be a number"), nil
		}
	case "boolean":
		if _, ok := value.(bool); !ok {
			return invalid("value must be a boolean"), nil
		}
	default:
		return invalid("unsupported field type"), nil
	}
	return nil, nil
}

func (s *Service) validateWorkItemLabels(compiled policypkg.CompiledPolicy, labels []string) ([]string, []model.WorkItemFieldDiagnostic) {
	normalized := sortedUniqueInputStrings(labels)
	if len(normalized) == 0 {
		return normalized, nil
	}
	allowed := map[string]struct{}{}
	for _, label := range compiled.Metadata.WorkItems.Labels {
		allowed[label] = struct{}{}
	}
	diagnostics := make([]model.WorkItemFieldDiagnostic, 0)
	for _, label := range normalized {
		if strings.TrimSpace(label) == "" {
			diagnostics = append(diagnostics, model.WorkItemFieldDiagnostic{Field: "labels", Code: "invalid_value", Message: "label must not be empty"})
			continue
		}
		if _, ok := allowed[label]; !ok {
			diagnostics = append(diagnostics, model.WorkItemFieldDiagnostic{Field: "labels", Code: "invalid_value", Message: fmt.Sprintf("label %q is not defined in metadata/issues-pr.yaml", label)})
		}
	}
	return normalized, diagnostics
}

func fieldDiagnosticsError(diags []model.WorkItemFieldDiagnostic) error {
	sort.SliceStable(diags, func(i, j int) bool {
		if diags[i].Field != diags[j].Field {
			return diags[i].Field < diags[j].Field
		}
		if diags[i].Code != diags[j].Code {
			return diags[i].Code < diags[j].Code
		}
		return diags[i].Message < diags[j].Message
	})
	return model.NewErrorWithDetails("invalid_work_item_fields", "work item fields are invalid", map[string]any{
		"diagnostics": diags,
	})
}

func workItemEvent(action string, repoID, actorID int64, meta RequestMeta, now time.Time, metadata map[string]any) audit.Event {
	return audit.Event{
		Action:    action,
		ActorID:   audit.Ptr(actorID),
		ScopeType: audit.ScopeRepo,
		ScopeID:   audit.Ptr(repoID),
		Origin:    normalizeMetaOrigin(meta),
		IPAddress: meta.IPAddress,
		Metadata:  metadata,
		CreatedAt: now,
	}
}

// CreateIssue creates a repository-scoped issue WorkItem with typed fields,
// labels, deterministic numbering, and issue.opened audit/domain event.
func (s *Service) CreateIssue(ctx context.Context, actor model.User, repoID int64, input CreateIssueInput, meta RequestMeta) (model.WorkItem, error) {
	kind := strings.TrimSpace(input.Kind)
	if kind == "pr" {
		return s.CreatePullRequest(ctx, actor, repoID, CreatePullRequestInput{
			Title: input.Title, Body: input.Body, SourceBranch: input.SourceBranch,
			TargetBranch: input.TargetBranch, Labels: input.Labels,
		}, meta)
	}
	if kind != "" && kind != "issue" {
		return model.WorkItem{}, model.NewError("invalid_request", "kind must be issue or pr")
	}
	if strings.TrimSpace(input.SourceBranch) != "" || strings.TrimSpace(input.TargetBranch) != "" {
		return model.WorkItem{}, model.NewError("invalid_request", "source_branch and target_branch are only valid for pull requests")
	}
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, PermissionWorkItemsWrite)
	if err != nil {
		return model.WorkItem{}, err
	}
	issueTypeSlug := strings.TrimSpace(input.IssueTypeSlug)
	alias := strings.TrimSpace(input.IssueType)
	if issueTypeSlug != "" && alias != "" && issueTypeSlug != alias {
		return model.WorkItem{}, model.NewError("invalid_request", "issue_type and issue_type_slug disagree")
	}
	if issueTypeSlug == "" {
		issueTypeSlug = alias
	}
	if issueTypeSlug == "" {
		return model.WorkItem{}, model.NewErrorWithDetails("invalid_issue_type", "issue_type is required", map[string]any{"issueType": issueTypeSlug})
	}
	issueType, ok := compiledIssueType(wctx.compiled, issueTypeSlug)
	if !ok {
		return model.WorkItem{}, model.NewErrorWithDetails("invalid_issue_type", "issue type is not defined in project metadata schema", map[string]any{"issueType": issueTypeSlug})
	}
	title := strings.TrimSpace(input.Title)
	if title == "" {
		return model.WorkItem{}, model.NewError("invalid_request", "title must not be empty")
	}
	labels, labelDiags := s.validateWorkItemLabels(wctx.compiled, input.Labels)
	if len(labelDiags) > 0 {
		return model.WorkItem{}, fieldDiagnosticsError(labelDiags)
	}
	fields, diags, err := s.validateWorkItemFields(ctx, wctx, issueType, input.Fields, nil)
	if err != nil {
		return model.WorkItem{}, err
	}
	if len(diags) > 0 {
		return model.WorkItem{}, fieldDiagnosticsError(diags)
	}
	now := time.Now().UTC()
	item, err := s.store.CreateWorkItem(ctx, store.CreateWorkItemParams{
		RepoID: wctx.repo.ID, Kind: "issue", IssueTypeSlug: issueTypeSlug,
		Title: title, Body: input.Body, State: "open", AuthorID: actor.ID,
		Labels: labels, Fields: fields, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	hydrated, err := s.hydrateWorkItem(ctx, item)
	if err != nil {
		return model.WorkItem{}, err
	}
	updated, _, err := s.processIssuePRWorkflowEvent(ctx, wctx, hydrated, "issue.opened", actor, meta, now)
	if err != nil {
		return model.WorkItem{}, err
	}
	summary := fmt.Sprintf("opened issue #%d: %s", updated.Number, updated.Title)
	diff := map[string]any{"state": "open", "issue_type": updated.IssueTypeSlug, "title": updated.Title}
	s.enqueueNotificationBestEffort(ctx, NotificationEvent{
		ProjectID: wctx.repo.ProjectID, RepoID: wctx.repo.ID, ActorID: actor.ID,
		EventType: "issue.opened", TargetType: "work_item", TargetID: strconv.Itoa(updated.Number),
		WorkItemNumber: updated.Number,
		Summary:        summary,
		Diff:           diff,
	}, now)
	if !wctx.repo.IsConfigRepo {
		payload := buildServerWebhookPayload(model.ServerWebhookEventIssueOpened, wctx.project, wctx.repo,
			actor.ID, actor.Username, "work_item", strconv.Itoa(updated.Number), updated.Number,
			updated.Title, summary, diff, now)
		s.enqueueServerWebhookEventBestEffort(ctx, model.ServerWebhookEventIssueOpened,
			fmt.Sprintf("issue.opened:%d", updated.ID), payload, now)
	}
	return updated, nil
}

// ListWorkItems lists repository work items deterministically by number.
func (s *Service) ListWorkItems(ctx context.Context, actor model.User, repoID int64, filter WorkItemListFilter) ([]model.WorkItem, error) {
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, PermissionWorkItemsRead)
	if err != nil {
		return nil, err
	}
	kind := strings.TrimSpace(filter.Kind)
	if kind != "" && kind != "issue" && kind != "pr" {
		return nil, model.NewError("invalid_request", "kind filter must be issue or pr")
	}
	state := strings.TrimSpace(filter.State)
	if state != "" && state != "open" && state != "closed" && state != "released" {
		return nil, model.NewError("invalid_request", "state filter must be open, closed, or released")
	}
	storeFilter := store.WorkItemListFilter{
		Kind: kind, State: state, IssueTypeSlug: strings.TrimSpace(filter.IssueType),
		HasAttachments: filter.HasAttachments,
	}
	if filter.AttachmentPath != "" {
		if err := model.ValidateAttachmentPath(filter.AttachmentPath); err != nil {
			return nil, model.NewError("invalid_request", "attachment_path filter is invalid")
		}
		storeFilter.AttachmentPath = filter.AttachmentPath
	}
	if filter.AttachmentContentType != "" {
		contentType, err := model.NormalizeAttachmentContentType(filter.AttachmentContentType)
		if err != nil {
			return nil, model.NewError("invalid_request", "attachment_content_type filter is invalid")
		}
		storeFilter.AttachmentContentType = contentType
	}
	items, err := s.store.ListWorkItems(ctx, wctx.repo.ID, storeFilter)
	if err != nil {
		return nil, wrapWorkItemStorage(err)
	}
	hydrated := make([]model.WorkItem, 0, len(items))
	for _, item := range items {
		full, err := s.hydrateWorkItem(ctx, item)
		if err != nil {
			return nil, err
		}
		hydrated = append(hydrated, full)
	}
	return hydrated, nil
}

// GetWorkItem loads one hydrated work item by repository number.
func (s *Service) GetWorkItem(ctx context.Context, actor model.User, repoID int64, number int) (model.WorkItem, error) {
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, PermissionWorkItemsRead)
	if err != nil {
		return model.WorkItem{}, err
	}
	if number <= 0 {
		return model.WorkItem{}, model.ErrWorkItemNotFound
	}
	item, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, number)
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	return s.hydrateWorkItem(ctx, item)
}

// PatchWorkItem updates title, body, state, labels, and typed fields, emitting
// deterministic audit/domain events for each observed change.
func (s *Service) PatchWorkItem(ctx context.Context, actor model.User, repoID int64, number int, input PatchWorkItemInput, meta RequestMeta) (model.WorkItem, error) {
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, PermissionWorkItemsWrite)
	if err != nil {
		return model.WorkItem{}, err
	}
	if number <= 0 {
		return model.WorkItem{}, model.ErrWorkItemNotFound
	}
	core, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, number)
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	existing, err := s.hydrateWorkItem(ctx, core)
	if err != nil {
		return model.WorkItem{}, err
	}
	var issueType policypkg.IssueType
	if existing.Kind == "pr" {
		if len(input.Fields) > 0 {
			return model.WorkItem{}, model.NewError("invalid_work_item_fields", "typed fields are not supported for pull requests")
		}
	} else {
		var ok bool
		issueType, ok = compiledIssueType(wctx.compiled, existing.IssueTypeSlug)
		if !ok {
			return model.WorkItem{}, model.NewErrorWithDetails("invalid_issue_type", "issue type is not defined in project metadata schema", map[string]any{"issueType": existing.IssueTypeSlug})
		}
	}

	newTitle := existing.Title
	titleChanged := false
	if input.Title != nil {
		trimmed := strings.TrimSpace(*input.Title)
		if trimmed == "" {
			return model.WorkItem{}, model.NewError("invalid_request", "title must not be empty")
		}
		if trimmed != existing.Title {
			newTitle = trimmed
			titleChanged = true
		}
	}
	newBody := existing.Body
	bodyChanged := false
	if input.Body != nil && *input.Body != existing.Body {
		newBody = *input.Body
		bodyChanged = true
	}
	checklistToggled := false
	checklistCount, checklistBefore, checklistAfter := 0, 0, 0
	labels := append([]string{}, existing.Labels...)
	labelsChanged := false
	if input.Labels != nil {
		normalized, labelDiags := s.validateWorkItemLabels(wctx.compiled, *input.Labels)
		if len(labelDiags) > 0 {
			return model.WorkItem{}, fieldDiagnosticsError(labelDiags)
		}
		if !stringSliceEqual(normalized, existing.Labels) {
			labels = normalized
			labelsChanged = true
		}
	}
	fields := existing.Fields
	fieldsChanged := false
	changedFieldKeys := []string{}
	if input.Fields != nil && existing.Kind != "pr" {
		effective, diags, err := s.validateWorkItemFields(ctx, wctx, issueType, input.Fields, existing.Fields)
		if err != nil {
			return model.WorkItem{}, err
		}
		if len(diags) > 0 {
			return model.WorkItem{}, fieldDiagnosticsError(diags)
		}
		changedFieldKeys = changedRawFieldKeys(existing.Fields, effective)
		if len(changedFieldKeys) > 0 {
			fields = effective
			fieldsChanged = true
		} else {
			fields = effective
		}
	}
	newState := existing.State
	stateChanged := false
	newClosedAt := existing.ClosedAt
	now := time.Now().UTC()
	if input.State != nil {
		target := strings.TrimSpace(*input.State)
		if target != newState {
			switch newState {
			case "open":
				if target != "closed" {
					return model.WorkItem{}, model.NewErrorWithDetails("invalid_work_item_state", "open work item can only transition to closed", map[string]any{"from": newState, "to": target})
				}
			case "closed":
				if target != "open" {
					return model.WorkItem{}, model.NewErrorWithDetails("invalid_work_item_state", "closed work item can only transition to open", map[string]any{"from": newState, "to": target})
				}
			default:
				return model.WorkItem{}, model.NewErrorWithDetails("invalid_work_item_state", "work item state transition is not allowed", map[string]any{"from": newState, "to": target})
			}
			stateChanged = true
			newState = target
			if target == "closed" {
				formatted := now.Format(time.RFC3339Nano)
				newClosedAt = &formatted
			} else {
				newClosedAt = nil
			}
		}
	}
	if existing.Kind == "pr" && stateChanged && newState == "closed" {
		pendingMerge, pendingErr := s.store.HasPendingMergeIntentForWorkItem(ctx, existing.ID)
		if pendingErr != nil {
			return model.WorkItem{}, model.NewError("storage_failed", "check pending merge intent failed")
		}
		if pendingMerge {
			return model.WorkItem{}, model.ErrMergeInProgress
		}
	}
	if !titleChanged && !bodyChanged && !labelsChanged && !fieldsChanged && !stateChanged {
		return existing, nil
	}
	eventPrefix := "issue"
	if existing.Kind == "pr" {
		eventPrefix = "pr"
	}
	events := make([]audit.Event, 0, 4)
	if titleChanged {
		events = append(events, workItemEvent(eventPrefix+".title_changed", wctx.repo.ID, actor.ID, meta, now, map[string]any{
			"workItemId": existing.ID, "number": existing.Number, "oldTitle": existing.Title, "newTitle": newTitle,
		}))
	}
	if bodyChanged {
		events = append(events, workItemEvent(eventPrefix+".body_edited", wctx.repo.ID, actor.ID, meta, now, map[string]any{
			"workItemId": existing.ID, "number": existing.Number, "oldLength": len(existing.Body), "newLength": len(newBody),
		}))
		if toggled, count, checkedBefore, checkedAfter := checklistTransition(existing.Body, newBody); toggled {
			checklistToggled = true
			checklistCount, checklistBefore, checklistAfter = count, checkedBefore, checkedAfter
			events = append(events, workItemEvent(eventPrefix+".checklist_toggled", wctx.repo.ID, actor.ID, meta, now, map[string]any{
				"workItemId": existing.ID, "number": existing.Number, "toggledCount": count,
				"checkedBefore": checkedBefore, "checkedAfter": checkedAfter,
			}))
		}
	}
	fieldChangeKeys := append([]string{}, changedFieldKeys...)
	if labelsChanged {
		fieldChangeKeys = append(fieldChangeKeys, "labels")
	}
	fieldChangeKeys = sortedUniqueInputStrings(fieldChangeKeys)
	if len(fieldChangeKeys) > 0 {
		metadata := map[string]any{
			"workItemId": existing.ID, "number": existing.Number, "changedFields": fieldChangeKeys,
		}
		if labelsChanged {
			metadata["labels"] = labels
		}
		events = append(events, workItemEvent(eventPrefix+".field_changed", wctx.repo.ID, actor.ID, meta, now, metadata))
	}
	if stateChanged {
		action := eventPrefix + ".closed"
		metadata := map[string]any{"workItemId": existing.ID, "number": existing.Number, "state": newState}
		if newState == "open" {
			action = eventPrefix + ".reopened"
		} else if newClosedAt != nil {
			metadata["closedAt"] = *newClosedAt
		}
		events = append(events, workItemEvent(action, wctx.repo.ID, actor.ID, meta, now, metadata))
	}
	if err := s.store.UpdateWorkItem(ctx, store.UpdateWorkItemParams{
		WorkItemID: existing.ID, RepoID: wctx.repo.ID, Number: existing.Number,
		Title: newTitle, Body: newBody, State: newState, Labels: labels, Fields: fields,
		ClosedAt: newClosedAt, UpdatedAt: now, Events: events,
	}); err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	reloaded, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, existing.Number)
	if err != nil {
		return model.WorkItem{}, wrapWorkItemStorage(err)
	}
	hydrated, err := s.hydrateWorkItem(ctx, reloaded)
	if err != nil {
		return model.WorkItem{}, err
	}
	if existing.Kind == "issue" {
		if len(fieldChangeKeys) > 0 {
			updated, _, wfErr := s.processIssuePRWorkflowEvent(ctx, wctx, hydrated, "issue.field_changed", actor, meta, now)
			if wfErr != nil {
				return model.WorkItem{}, wfErr
			}
			hydrated = updated
		}
		if stateChanged && newState == "closed" {
			if err := s.processSubIssuesCompleted(ctx, wctx, hydrated, actor, meta, now); err != nil {
				return model.WorkItem{}, err
			}
		}
		s.enqueueIssuePatchNotifications(ctx, wctx, existing, hydrated, actor, now,
			titleChanged, bodyChanged, checklistToggled, checklistCount, checklistBefore, checklistAfter,
			labelsChanged, fieldChangeKeys, stateChanged, newState)
	}
	return hydrated, nil
}

// CloseWorkItem transitions an issue to closed (idempotent).
func (s *Service) CloseWorkItem(ctx context.Context, actor model.User, repoID int64, number int, meta RequestMeta) (model.WorkItem, error) {
	state := "closed"
	return s.PatchWorkItem(ctx, actor, repoID, number, PatchWorkItemInput{State: &state}, meta)
}

// ReopenWorkItem transitions a closed issue back to open (idempotent).
func (s *Service) ReopenWorkItem(ctx context.Context, actor model.User, repoID int64, number int, meta RequestMeta) (model.WorkItem, error) {
	state := "open"
	return s.PatchWorkItem(ctx, actor, repoID, number, PatchWorkItemInput{State: &state}, meta)
}

// AddWorkItemComment adds a comment to a work item.
func (s *Service) AddWorkItemComment(ctx context.Context, actor model.User, repoID int64, number int, input AddCommentInput, meta RequestMeta) (model.WorkItemComment, error) {
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, PermissionWorkItemsWrite)
	if err != nil {
		return model.WorkItemComment{}, err
	}
	if number <= 0 {
		return model.WorkItemComment{}, model.ErrWorkItemNotFound
	}
	if strings.TrimSpace(input.Body) == "" {
		return model.WorkItemComment{}, model.NewError("invalid_comment", "comment body must not be empty")
	}
	item, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, number)
	if err != nil {
		return model.WorkItemComment{}, wrapWorkItemStorage(err)
	}
	comment, err := s.store.AddWorkItemComment(ctx, store.AddWorkItemCommentParams{
		RepoID: wctx.repo.ID, WorkItemID: item.ID, AuthorID: actor.ID, Body: input.Body,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		return model.WorkItemComment{}, wrapWorkItemStorage(err)
	}
	return comment, nil
}

// ListWorkItemComments lists comments in ascending id order.
func (s *Service) ListWorkItemComments(ctx context.Context, actor model.User, repoID int64, number int) ([]model.WorkItemComment, error) {
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, PermissionWorkItemsRead)
	if err != nil {
		return nil, err
	}
	if number <= 0 {
		return nil, model.ErrWorkItemNotFound
	}
	item, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, number)
	if err != nil {
		return nil, wrapWorkItemStorage(err)
	}
	comments, err := s.store.ListWorkItemComments(ctx, item.ID)
	if err != nil {
		return nil, wrapWorkItemStorage(err)
	}
	if comments == nil {
		comments = []model.WorkItemComment{}
	}
	return comments, nil
}

func normalizeRelationType(relationType, alias string) (string, error) {
	primary := strings.TrimSpace(relationType)
	secondary := strings.TrimSpace(alias)
	if primary != "" && secondary != "" && primary != secondary {
		return "", model.NewError("invalid_relation", "relation_type and type disagree")
	}
	if primary == "" {
		primary = secondary
	}
	switch primary {
	case "sub_issue", "blocks":
		return primary, nil
	default:
		return "", model.NewErrorWithDetails("invalid_relation", "relation_type must be sub_issue or blocks", map[string]any{"relationType": primary})
	}
}

func relationPathExists(edges []model.WorkItemRelation, from, to int64) bool {
	adjacency := map[int64][]int64{}
	for _, edge := range edges {
		adjacency[edge.SrcItemID] = append(adjacency[edge.SrcItemID], edge.DstItemID)
	}
	visited := map[int64]struct{}{}
	queue := []int64{from}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if _, seen := visited[current]; seen {
			continue
		}
		visited[current] = struct{}{}
		if current == to {
			return true
		}
		for _, next := range adjacency[current] {
			if _, seen := visited[next]; !seen {
				queue = append(queue, next)
			}
		}
	}
	return false
}

// AddWorkItemRelation adds a sub_issue or blocks relation with cycle/self/duplicate checks.
func (s *Service) AddWorkItemRelation(ctx context.Context, actor model.User, repoID int64, number int, input AddRelationInput, meta RequestMeta) (model.WorkItemRelation, error) {
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, PermissionWorkItemsWrite)
	if err != nil {
		return model.WorkItemRelation{}, err
	}
	relationType, err := normalizeRelationType(input.RelationType, input.Type)
	if err != nil {
		return model.WorkItemRelation{}, err
	}
	if number <= 0 {
		return model.WorkItemRelation{}, model.ErrWorkItemNotFound
	}
	if input.TargetNumber <= 0 {
		return model.WorkItemRelation{}, model.NewError("invalid_relation", "target_number must be positive")
	}
	src, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, number)
	if err != nil {
		return model.WorkItemRelation{}, wrapWorkItemStorage(err)
	}
	dst, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, input.TargetNumber)
	if err != nil {
		if model.Code(err) == "work_item_not_found" {
			return model.WorkItemRelation{}, model.NewErrorWithDetails("work_item_not_found", "target work item not found", map[string]any{"targetNumber": input.TargetNumber})
		}
		return model.WorkItemRelation{}, wrapWorkItemStorage(err)
	}
	if src.ID == dst.ID {
		return model.WorkItemRelation{}, model.NewErrorWithDetails("invalid_relation", "work item cannot relate to itself", map[string]any{"number": src.Number, "relationType": relationType})
	}
	edges, err := s.store.ListRepoRelationEdges(ctx, wctx.repo.ID, relationType)
	if err != nil {
		return model.WorkItemRelation{}, wrapWorkItemStorage(err)
	}
	for _, edge := range edges {
		if edge.SrcItemID == src.ID && edge.DstItemID == dst.ID {
			return model.WorkItemRelation{}, model.NewErrorWithDetails("relation_exists", "work item relation already exists", map[string]any{
				"srcNumber": src.Number, "dstNumber": dst.Number, "relationType": relationType,
			})
		}
	}
	if relationPathExists(edges, dst.ID, src.ID) {
		return model.WorkItemRelation{}, model.NewErrorWithDetails("relation_cycle", "work item relation would create a cycle", map[string]any{
			"srcNumber": src.Number, "dstNumber": dst.Number, "relationType": relationType,
		})
	}
	relation, err := s.store.AddWorkItemRelation(ctx, store.AddWorkItemRelationParams{
		RepoID: wctx.repo.ID, SrcItemID: src.ID, DstItemID: dst.ID,
		SrcNumber: src.Number, DstNumber: dst.Number, RelationType: relationType,
		ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		if model.Code(err) == "relation_exists" {
			return model.WorkItemRelation{}, err
		}
		return model.WorkItemRelation{}, wrapWorkItemStorage(err)
	}
	return relation, nil
}

// RemoveWorkItemRelation removes a directed relation from the current item.
func (s *Service) RemoveWorkItemRelation(ctx context.Context, actor model.User, repoID int64, number int, relationType string, targetNumber int, meta RequestMeta) (model.WorkItemRelation, error) {
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, PermissionWorkItemsWrite)
	if err != nil {
		return model.WorkItemRelation{}, err
	}
	normalizedType, err := normalizeRelationType(relationType, "")
	if err != nil {
		return model.WorkItemRelation{}, err
	}
	if number <= 0 || targetNumber <= 0 {
		return model.WorkItemRelation{}, model.NewError("invalid_relation", "source and target numbers must be positive")
	}
	src, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, number)
	if err != nil {
		return model.WorkItemRelation{}, wrapWorkItemStorage(err)
	}
	dst, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, targetNumber)
	if err != nil {
		if model.Code(err) == "work_item_not_found" {
			return model.WorkItemRelation{}, model.NewErrorWithDetails("work_item_not_found", "target work item not found", map[string]any{"targetNumber": targetNumber})
		}
		return model.WorkItemRelation{}, wrapWorkItemStorage(err)
	}
	relation, err := s.store.RemoveWorkItemRelation(ctx, store.RemoveWorkItemRelationParams{
		RepoID: wctx.repo.ID, SrcItemID: src.ID, DstItemID: dst.ID,
		SrcNumber: src.Number, DstNumber: dst.Number, RelationType: normalizedType,
		ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		return model.WorkItemRelation{}, wrapWorkItemStorage(err)
	}
	return relation, nil
}

// SetWorkItemLinkedPaths replaces linked repository paths for a work item.
func (s *Service) SetWorkItemLinkedPaths(ctx context.Context, actor model.User, repoID int64, number int, input SetLinkedPathsInput, meta RequestMeta) (LinkedPathsResult, error) {
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, PermissionWorkItemsWrite)
	if err != nil {
		return LinkedPathsResult{}, err
	}
	if number <= 0 {
		return LinkedPathsResult{}, model.ErrWorkItemNotFound
	}
	normalized := sortedUniqueInputStrings(input.Paths)
	for _, path := range normalized {
		if err := model.ValidateRepoPath(path); err != nil {
			return LinkedPathsResult{}, err
		}
	}
	item, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, number)
	if err != nil {
		return LinkedPathsResult{}, wrapWorkItemStorage(err)
	}
	paths, err := s.store.ReplaceWorkItemLinkedPaths(ctx, store.ReplaceWorkItemLinkedPathsParams{
		RepoID: wctx.repo.ID, WorkItemID: item.ID, Number: item.Number, Paths: normalized,
		ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		return LinkedPathsResult{}, wrapWorkItemStorage(err)
	}
	return LinkedPathsResult{WorkItemID: item.ID, Number: item.Number, Paths: paths}, nil
}

// GetWorkItemLinkedPaths returns linked repository paths for a work item.
func (s *Service) GetWorkItemLinkedPaths(ctx context.Context, actor model.User, repoID int64, number int) (LinkedPathsResult, error) {
	wctx, err := s.loadWorkItemContext(ctx, actor, repoID, PermissionWorkItemsRead)
	if err != nil {
		return LinkedPathsResult{}, err
	}
	if number <= 0 {
		return LinkedPathsResult{}, model.ErrWorkItemNotFound
	}
	item, err := s.store.GetWorkItemByNumber(ctx, wctx.repo.ID, number)
	if err != nil {
		return LinkedPathsResult{}, wrapWorkItemStorage(err)
	}
	paths, err := s.store.ListWorkItemLinkedPaths(ctx, item.ID)
	if err != nil {
		return LinkedPathsResult{}, wrapWorkItemStorage(err)
	}
	if paths == nil {
		paths = []string{}
	}
	return LinkedPathsResult{WorkItemID: item.ID, Number: item.Number, Paths: paths}, nil
}

func changedRawFieldKeys(oldFields, newFields map[string]json.RawMessage) []string {
	keys := map[string]struct{}{}
	for key := range oldFields {
		keys[key] = struct{}{}
	}
	for key := range newFields {
		keys[key] = struct{}{}
	}
	changed := make([]string, 0)
	for key := range keys {
		oldRaw, oldOK := oldFields[key]
		newRaw, newOK := newFields[key]
		if oldOK != newOK || string(oldRaw) != string(newRaw) {
			changed = append(changed, key)
		}
	}
	sort.Strings(changed)
	return changed
}

func checklistTransition(oldBody, newBody string) (bool, int, int, int) {
	oldEntries := parseChecklist(oldBody)
	newEntries := parseChecklist(newBody)
	checkedBefore := 0
	for _, checked := range oldEntries {
		if checked {
			checkedBefore++
		}
	}
	checkedAfter := 0
	for _, checked := range newEntries {
		if checked {
			checkedAfter++
		}
	}
	toggled := 0
	for key, newChecked := range newEntries {
		if oldChecked, exists := oldEntries[key]; exists && oldChecked != newChecked {
			toggled++
		}
	}
	return toggled > 0, toggled, checkedBefore, checkedAfter
}

func parseChecklist(body string) map[string]bool {
	entries := map[string]bool{}
	counts := map[string]int{}
	normalized := strings.ReplaceAll(body, "\r\n", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		trimmed := strings.TrimLeft(line, " \t")
		if len(trimmed) < 5 {
			continue
		}
		if !(strings.HasPrefix(trimmed, "- [") || strings.HasPrefix(trimmed, "* [")) {
			continue
		}
		if trimmed[4] != ']' {
			continue
		}
		marker := trimmed[3]
		if marker != ' ' && marker != 'x' && marker != 'X' {
			continue
		}
		text := strings.TrimSpace(trimmed[5:])
		count := counts[text]
		counts[text] = count + 1
		key := fmt.Sprintf("%s#%d", text, count)
		entries[key] = marker != ' '
	}
	return entries
}

func stringListValue(value any) ([]string, bool) {
	switch typed := value.(type) {
	case []string:
		return typed, true
	case []any:
		values := make([]string, 0, len(typed))
		for _, item := range typed {
			text, ok := item.(string)
			if !ok {
				return nil, false
			}
			values = append(values, text)
		}
		return values, true
	default:
		return nil, false
	}
}

func stringInSlice(value string, values []string) bool {
	for _, item := range values {
		if item == value {
			return true
		}
	}
	return false
}

func stringSliceEqual(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

func sortedUniqueInputStrings(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	sorted := append([]string{}, values...)
	sort.Strings(sorted)
	unique := make([]string, 0, len(sorted))
	for i, value := range sorted {
		if i > 0 && sorted[i-1] == value {
			continue
		}
		unique = append(unique, value)
	}
	return unique
}
