package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
)

func workItemFixture(t *testing.T) (fixture, model.User, model.User, model.User, model.User, model.Repository) {
	t.Helper()
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	dave := rbacUser(t, fx, "dave")
	ownedProject(t, fx, owner, "work", "private")
	repo, err := fx.service.CreateRepository(context.Background(), owner, "work", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, "work", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	return fx, owner, alice, bob, dave, repo
}

func rawField(t *testing.T, item model.WorkItem, key string) any {
	t.Helper()
	raw, ok := item.Fields[key]
	if !ok {
		t.Fatalf("work item %d fields missing %q: %v", item.Number, key, item.Fields)
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode field %s: %v", key, err)
	}
	return value
}

func hasFieldDiag(err error, field, code string) bool {
	domainErr, ok := err.(*model.Error)
	if !ok {
		return false
	}
	raw, ok := domainErr.Details["diagnostics"]
	if !ok {
		return false
	}
	switch diags := raw.(type) {
	case []model.WorkItemFieldDiagnostic:
		for _, diag := range diags {
			if diag.Field == field && diag.Code == code {
				return true
			}
		}
	case []any:
		for _, entry := range diags {
			diag, ok := entry.(model.WorkItemFieldDiagnostic)
			if ok && diag.Field == field && diag.Code == code {
				return true
			}
		}
	}
	return false
}

func TestWorkItemIssueCRUDTypedFieldsNumberingAndEvents(t *testing.T) {
	fx, owner, alice, bob, dave, repo := workItemFixture(t)
	ctx := context.Background()

	body := "- [ ] inspect\n- [ ] fix\n"
	created, err := fx.service.CreateIssue(ctx, alice, repo.ID, service.CreateIssueInput{
		IssueType: "design-change",
		Title:     "  Tolerance issue  ",
		Body:      body,
		Labels:    []string{"bug"},
		Fields: map[string]json.RawMessage{
			"priority":     json.RawMessage(`"high"`),
			"assignee":     json.RawMessage(`"alice"`),
			"due_date":     json.RawMessage(`"2026-12-31"`),
			"needs_review": json.RawMessage(`true`),
			"owner_team":   json.RawMessage(`"mechanical"`),
		},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue: %v", err)
	}
	if created.ID == 0 || created.Number != 1 || created.Kind != "issue" || created.IssueTypeSlug != "design-change" ||
		created.Title != "Tolerance issue" || created.Body != body || created.State != "open" ||
		created.AuthorID != alice.ID || created.RepoID != repo.ID || created.CreatedAt == "" || created.UpdatedAt == "" || created.ClosedAt != nil {
		t.Fatalf("unexpected created issue: %+v", created)
	}
	if len(created.Labels) != 1 || created.Labels[0] != "bug" {
		t.Fatalf("unexpected labels: %+v", created.Labels)
	}
	for key, want := range map[string]any{
		"card_status": "backlog", "priority": "high", "assignee": "alice",
		"due_date": "2026-12-31", "needs_review": true, "owner_team": "mechanical",
	} {
		if got := rawField(t, created, key); got != want {
			t.Fatalf("field %s = %#v, want %#v", key, got, want)
		}
	}
	if len(created.Fields) != 6 || len(created.LinkedPaths) != 0 || len(created.Relations) != 0 {
		t.Fatalf("unexpected hydrated issue: %+v", created)
	}

	// Issue type alias and deterministic per-repo numbering.
	second, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
		IssueType: "defect",
		Title:     "Second issue",
		Fields:    map[string]json.RawMessage{"estimated_days": json.RawMessage(`3`)},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue second: %v", err)
	}
	if second.Number != 2 || rawField(t, second, "estimated_days") != float64(3) {
		t.Fatalf("unexpected second issue: %+v", second)
	}

	// Validation failures do not consume numbers.
	validationCases := []struct {
		name  string
		input service.CreateIssueInput
		code  string
		field string
		diag  string
	}{
		{"empty title", service.CreateIssueInput{IssueType: "design-change", Title: " "}, "invalid_request", "", ""},
		{"unknown type", service.CreateIssueInput{IssueType: "missing-type", Title: "x"}, "invalid_issue_type", "", ""},
		{"alias mismatch", service.CreateIssueInput{IssueType: "defect", IssueTypeSlug: "new-part", Title: "x"}, "invalid_request", "", ""},
		{"field not allowed", service.CreateIssueInput{IssueType: "design-change", Title: "x", Fields: map[string]json.RawMessage{"estimated_days": json.RawMessage(`2`)}}, "invalid_work_item_fields", "estimated_days", "not_allowed_for_issue_type"},
		{"unknown field", service.CreateIssueInput{IssueType: "defect", Title: "x", Fields: map[string]json.RawMessage{"nope": json.RawMessage(`"x"`)}}, "invalid_work_item_fields", "nope", "unknown_field"},
		{"bad select", service.CreateIssueInput{IssueType: "defect", Title: "x", Fields: map[string]json.RawMessage{"priority": json.RawMessage(`"extreme"`)}}, "invalid_work_item_fields", "priority", "invalid_value"},
		{"bad date", service.CreateIssueInput{IssueType: "defect", Title: "x", Fields: map[string]json.RawMessage{"due_date": json.RawMessage(`"31-12-2026"`)}}, "invalid_work_item_fields", "due_date", "invalid_value"},
		{"bad boolean", service.CreateIssueInput{IssueType: "design-change", Title: "x", Fields: map[string]json.RawMessage{"needs_review": json.RawMessage(`"yes"`)}}, "invalid_work_item_fields", "needs_review", "invalid_value"},
		{"bad number", service.CreateIssueInput{IssueType: "defect", Title: "x", Fields: map[string]json.RawMessage{"estimated_days": json.RawMessage(`"three"`)}}, "invalid_work_item_fields", "estimated_days", "invalid_value"},
		{"outsider assignee", service.CreateIssueInput{IssueType: "defect", Title: "x", Fields: map[string]json.RawMessage{"assignee": json.RawMessage(`"dave"`)}}, "invalid_work_item_fields", "assignee", "unknown_reference"},
		{"ghost assignee", service.CreateIssueInput{IssueType: "defect", Title: "x", Fields: map[string]json.RawMessage{"assignee": json.RawMessage(`"ghost"`)}}, "invalid_work_item_fields", "assignee", "unknown_reference"},
		{"unknown team", service.CreateIssueInput{IssueType: "defect", Title: "x", Fields: map[string]json.RawMessage{"owner_team": json.RawMessage(`"missing-team"`)}}, "invalid_work_item_fields", "owner_team", "unknown_reference"},
		{"bad labels", service.CreateIssueInput{IssueType: "defect", Title: "x", Labels: []string{"nope"}}, "invalid_work_item_fields", "labels", "invalid_value"},
	}
	for _, tc := range validationCases {
		_, err := fx.service.CreateIssue(ctx, alice, repo.ID, tc.input, apiMeta())
		if model.Code(err) != tc.code {
			t.Fatalf("%s code = %q, want %q (err=%v)", tc.name, model.Code(err), tc.code, err)
		}
		if tc.field != "" && !hasFieldDiag(err, tc.field, tc.diag) {
			t.Fatalf("%s missing diagnostic %s/%s: %+v", tc.name, tc.field, tc.diag, err)
		}
	}
	third, err := fx.service.CreateIssue(ctx, alice, repo.ID, service.CreateIssueInput{IssueTypeSlug: "new-part", Title: "Third issue"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue third: %v", err)
	}
	if third.Number != 3 || len(third.Fields) != 2 { // card_status + priority defaults only
		t.Fatalf("unexpected third issue number=%d fields=%v", third.Number, third.Fields)
	}

	// List filters and deterministic numbering order.
	items, err := fx.service.ListWorkItems(ctx, bob, repo.ID, service.WorkItemListFilter{})
	if err != nil || len(items) != 3 || items[0].Number != 1 || items[1].Number != 2 || items[2].Number != 3 {
		t.Fatalf("unexpected list: %+v err=%v", items, err)
	}
	if _, err := fx.service.ListWorkItems(ctx, bob, repo.ID, service.WorkItemListFilter{IssueType: "defect"}); err != nil {
		t.Fatalf("filter issue type: %v", err)
	}
	items, err = fx.service.ListWorkItems(ctx, bob, repo.ID, service.WorkItemListFilter{IssueType: "defect"})
	if err != nil || len(items) != 1 || items[0].Number != 2 {
		t.Fatalf("defect filter = %+v err=%v", items, err)
	}
	if _, err := fx.service.ListWorkItems(ctx, bob, repo.ID, service.WorkItemListFilter{Kind: "bad"}); model.Code(err) != "invalid_request" {
		t.Fatalf("invalid filter kind code = %q", model.Code(err))
	}

	// Permission gates (product-team read only, outsider hidden, mechanical write).
	if _, err := fx.service.GetWorkItem(ctx, bob, repo.ID, 1); err != nil {
		t.Fatalf("bob GetWorkItem: %v", err)
	}
	if _, err := fx.service.GetWorkItem(ctx, dave, repo.ID, 1); model.Code(err) != "forbidden" {
		t.Fatalf("dave GetWorkItem code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.CreateIssue(ctx, bob, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "bob"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob CreateIssue code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.PatchWorkItem(ctx, bob, repo.ID, 1, service.PatchWorkItemInput{Title: stringPtr("nope")}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob PatchWorkItem code = %q, want forbidden", model.Code(err))
	}

	// Patch emits title/body/checklist/field events and remains deterministic.
	updated, err := fx.service.PatchWorkItem(ctx, alice, repo.ID, 1, service.PatchWorkItemInput{
		Title:  stringPtr("Updated tolerance issue"),
		Body:   stringPtr("- [x] inspect\n- [ ] fix\n"),
		Labels: &[]string{"enhancement"},
		Fields: map[string]json.RawMessage{
			"priority":     json.RawMessage(`"low"`),
			"needs_review": json.RawMessage(`null`),
			"owner_team":   json.RawMessage(`"product-team"`),
		},
	}, apiMeta())
	if err != nil {
		t.Fatalf("PatchWorkItem: %v", err)
	}
	if updated.Title != "Updated tolerance issue" || updated.Body != "- [x] inspect\n- [ ] fix\n" ||
		len(updated.Labels) != 1 || updated.Labels[0] != "enhancement" ||
		rawField(t, updated, "priority") != "low" || rawField(t, updated, "needs_review") != false ||
		rawField(t, updated, "owner_team") != "product-team" {
		t.Fatalf("unexpected patched issue: %+v fields=%v", updated, updated.Fields)
	}
	updated, err = fx.service.PatchWorkItem(ctx, alice, repo.ID, 1, service.PatchWorkItemInput{State: stringPtr("closed")}, apiMeta())
	if err != nil || updated.State != "closed" || updated.ClosedAt == nil {
		t.Fatalf("close issue = %+v err=%v", updated, err)
	}
	reopened, err := fx.service.ReopenWorkItem(ctx, alice, repo.ID, 1, apiMeta())
	if err != nil || reopened.State != "open" || reopened.ClosedAt != nil {
		t.Fatalf("reopen issue = %+v err=%v", reopened, err)
	}
	if _, err := fx.service.PatchWorkItem(ctx, alice, repo.ID, 1, service.PatchWorkItemInput{State: stringPtr("released")}, apiMeta()); model.Code(err) != "invalid_work_item_state" {
		t.Fatalf("invalid state transition code = %q", model.Code(err))
	}
	if _, err := fx.service.PatchWorkItem(ctx, alice, repo.ID, 1, service.PatchWorkItemInput{Title: stringPtr(" ")}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("empty patch title code = %q", model.Code(err))
	}
	if _, err := fx.service.PatchWorkItem(ctx, alice, repo.ID, 99, service.PatchWorkItemInput{Title: stringPtr("x")}, apiMeta()); model.Code(err) != "work_item_not_found" {
		t.Fatalf("missing patch code = %q", model.Code(err))
	}

	// Audit/domain events are recorded in the same transactions.
	var eventCounts = map[string]int{}
	rows, err := fx.db.QueryContext(ctx, `SELECT action FROM audit_events WHERE action LIKE 'issue.%'`)
	if err != nil {
		t.Fatalf("query issue events: %v", err)
	}
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			t.Fatalf("scan issue event: %v", err)
		}
		eventCounts[action]++
	}
	rows.Close()
	for _, action := range []string{"issue.opened", "issue.title_changed", "issue.body_edited", "issue.checklist_toggled", "issue.field_changed", "issue.closed", "issue.reopened"} {
		if eventCounts[action] == 0 {
			t.Fatalf("missing expected issue event %q: %v", action, eventCounts)
		}
	}
	if eventCounts["issue.opened"] != 3 {
		t.Fatalf("issue.opened count = %d, want 3", eventCounts["issue.opened"])
	}
	var fieldMetadata string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'issue.field_changed' ORDER BY id ASC LIMIT 1`).Scan(&fieldMetadata); err != nil {
		t.Fatalf("load field_changed metadata: %v", err)
	}
	if !strings.Contains(fieldMetadata, `"changedFields"`) || !strings.Contains(fieldMetadata, `"labels"`) ||
		!strings.Contains(fieldMetadata, `"priority"`) || !strings.Contains(fieldMetadata, `"needs_review"`) {
		t.Fatalf("unexpected field_changed metadata: %s", fieldMetadata)
	}
	var titleMetadata string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'issue.title_changed'`).Scan(&titleMetadata); err != nil {
		t.Fatalf("load title_changed metadata: %v", err)
	}
	if !strings.Contains(titleMetadata, `"oldTitle":"Tolerance issue"`) || !strings.Contains(titleMetadata, `"newTitle":"Updated tolerance issue"`) {
		t.Fatalf("unexpected title_changed metadata: %s", titleMetadata)
	}
}

func TestWorkItemRelationsCommentsLinkedPathsAndPermissions(t *testing.T) {
	fx, owner, alice, bob, dave, repo := workItemFixture(t)
	ctx := context.Background()
	for i, title := range []string{"One", "Two", "Three"} {
		if _, err := fx.service.CreateIssue(ctx, alice, repo.ID, service.CreateIssueInput{
			IssueType: "defect", Title: title,
		}, apiMeta()); err != nil {
			t.Fatalf("CreateIssue %d: %v", i+1, err)
		}
	}

	// Relations: acyclic, scoped, deterministic.
	rel, err := fx.service.AddWorkItemRelation(ctx, alice, repo.ID, 1, service.AddRelationInput{Type: "sub_issue", TargetNumber: 2}, apiMeta())
	if err != nil {
		t.Fatalf("add sub_issue 1->2: %v", err)
	}
	if rel.SrcNumber != 1 || rel.DstNumber != 2 || rel.RelationType != "sub_issue" || rel.ID == 0 {
		t.Fatalf("unexpected relation: %+v", rel)
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, alice, repo.ID, 2, service.AddRelationInput{RelationType: "sub_issue", TargetNumber: 3}, apiMeta()); err != nil {
		t.Fatalf("add sub_issue 2->3: %v", err)
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, alice, repo.ID, 1, service.AddRelationInput{RelationType: "sub_issue", TargetNumber: 2}, apiMeta()); model.Code(err) != "relation_exists" {
		t.Fatalf("duplicate relation code = %q", model.Code(err))
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, alice, repo.ID, 1, service.AddRelationInput{RelationType: "sub_issue", TargetNumber: 1}, apiMeta()); model.Code(err) != "invalid_relation" {
		t.Fatalf("self relation code = %q", model.Code(err))
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, alice, repo.ID, 3, service.AddRelationInput{RelationType: "sub_issue", TargetNumber: 1}, apiMeta()); model.Code(err) != "relation_cycle" {
		t.Fatalf("cycle 3->1 code = %q", model.Code(err))
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, alice, repo.ID, 2, service.AddRelationInput{RelationType: "sub_issue", TargetNumber: 1}, apiMeta()); model.Code(err) != "relation_cycle" {
		t.Fatalf("reverse cycle 2->1 code = %q", model.Code(err))
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, alice, repo.ID, 1, service.AddRelationInput{RelationType: "blocks", TargetNumber: 2}, apiMeta()); err != nil {
		t.Fatalf("add blocks 1->2: %v", err)
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, alice, repo.ID, 2, service.AddRelationInput{RelationType: "blocks", TargetNumber: 3}, apiMeta()); err != nil {
		t.Fatalf("add blocks 2->3: %v", err)
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, alice, repo.ID, 3, service.AddRelationInput{RelationType: "blocks", TargetNumber: 1}, apiMeta()); model.Code(err) != "relation_cycle" {
		t.Fatalf("blocks cycle code = %q", model.Code(err))
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, alice, repo.ID, 1, service.AddRelationInput{RelationType: "bad", TargetNumber: 2}, apiMeta()); model.Code(err) != "invalid_relation" {
		t.Fatalf("bad relation type code = %q", model.Code(err))
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, alice, repo.ID, 1, service.AddRelationInput{RelationType: "blocks", TargetNumber: 99}, apiMeta()); model.Code(err) != "work_item_not_found" {
		t.Fatalf("missing target code = %q", model.Code(err))
	}
	item, err := fx.service.GetWorkItem(ctx, bob, repo.ID, 1)
	if err != nil {
		t.Fatalf("GetWorkItem relations: %v", err)
	}
	if len(item.Relations) != 2 || item.Relations[0].RelationType != "blocks" || item.Relations[1].RelationType != "sub_issue" {
		t.Fatalf("unexpected relations on item 1: %+v", item.Relations)
	}
	removed, err := fx.service.RemoveWorkItemRelation(ctx, alice, repo.ID, 1, "sub_issue", 2, apiMeta())
	if err != nil || removed.RelationType != "sub_issue" {
		t.Fatalf("remove relation = %+v err=%v", removed, err)
	}
	if _, err := fx.service.RemoveWorkItemRelation(ctx, alice, repo.ID, 1, "sub_issue", 2, apiMeta()); model.Code(err) != "relation_not_found" {
		t.Fatalf("remove missing relation code = %q", model.Code(err))
	}

	// Comments: read/write permissions, author info, deterministic order.
	firstComment, err := fx.service.AddWorkItemComment(ctx, alice, repo.ID, 1, service.AddCommentInput{Body: "first comment"}, apiMeta())
	if err != nil {
		t.Fatalf("AddWorkItemComment first: %v", err)
	}
	if firstComment.ID == 0 || firstComment.AuthorID != alice.ID || firstComment.AuthorUsername != "alice" || firstComment.Body != "first comment" {
		t.Fatalf("unexpected comment: %+v", firstComment)
	}
	if _, err := fx.service.AddWorkItemComment(ctx, owner, repo.ID, 1, service.AddCommentInput{Body: "second comment"}, apiMeta()); err != nil {
		t.Fatalf("AddWorkItemComment second: %v", err)
	}
	if _, err := fx.service.AddWorkItemComment(ctx, alice, repo.ID, 1, service.AddCommentInput{Body: "  "}, apiMeta()); model.Code(err) != "invalid_comment" {
		t.Fatalf("empty comment code = %q", model.Code(err))
	}
	comments, err := fx.service.ListWorkItemComments(ctx, bob, repo.ID, 1)
	if err != nil || len(comments) != 2 || comments[0].Body != "first comment" || comments[1].Body != "second comment" || comments[1].AuthorUsername != "owner" {
		t.Fatalf("unexpected comments: %+v err=%v", comments, err)
	}
	if _, err := fx.service.AddWorkItemComment(ctx, bob, repo.ID, 1, service.AddCommentInput{Body: "nope"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob comment code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ListWorkItemComments(ctx, dave, repo.ID, 1); model.Code(err) != "forbidden" {
		t.Fatalf("dave comments code = %q, want forbidden", model.Code(err))
	}

	// Linked paths: valid repository paths, deterministic sorting, read/write gates.
	linked, err := fx.service.SetWorkItemLinkedPaths(ctx, alice, repo.ID, 1, service.SetLinkedPathsInput{
		Paths: []string{"z.txt", "a.txt", "a.txt"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("SetWorkItemLinkedPaths: %v", err)
	}
	if linked.Number != 1 || len(linked.Paths) != 2 || linked.Paths[0] != "a.txt" || linked.Paths[1] != "z.txt" {
		t.Fatalf("unexpected linked paths: %+v", linked)
	}
	if _, err := fx.service.SetWorkItemLinkedPaths(ctx, alice, repo.ID, 1, service.SetLinkedPathsInput{Paths: []string{"../escape"}}, apiMeta()); model.Code(err) != "invalid_path" {
		t.Fatalf("invalid linked path code = %q", model.Code(err))
	}
	gotPaths, err := fx.service.GetWorkItemLinkedPaths(ctx, bob, repo.ID, 1)
	if err != nil || len(gotPaths.Paths) != 2 || gotPaths.Paths[0] != "a.txt" {
		t.Fatalf("GetWorkItemLinkedPaths = %+v err=%v", gotPaths, err)
	}
	detail, err := fx.service.GetWorkItem(ctx, bob, repo.ID, 1)
	if err != nil || len(detail.LinkedPaths) != 2 || detail.LinkedPaths[0] != "a.txt" {
		t.Fatalf("detail linked paths = %+v err=%v", detail, err)
	}
	if _, err := fx.service.SetWorkItemLinkedPaths(ctx, bob, repo.ID, 1, service.SetLinkedPathsInput{Paths: []string{"a.txt"}}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob linked paths write code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.SetWorkItemLinkedPaths(ctx, alice, repo.ID, 1, service.SetLinkedPathsInput{Paths: []string{}}, apiMeta()); err != nil {
		t.Fatalf("clear linked paths: %v", err)
	}

	// Work item events for relations/comments/linked paths audit.
	for _, action := range []string{"issue.relation_added", "issue.relation_removed", "issue.comment_added", "issue.linked_paths_updated"} {
		var count int
		if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(&count); err != nil || count == 0 {
			t.Fatalf("expected audit action %q, count=%d err=%v", action, count, err)
		}
	}
}

func stringPtr(value string) *string {
	return &value
}
