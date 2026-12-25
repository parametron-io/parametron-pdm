package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"parametron/internal/pdm/model"
)

func workItemFieldHTTP(t *testing.T, item model.WorkItem, key string) any {
	t.Helper()
	raw, ok := item.Fields[key]
	if !ok {
		t.Fatalf("fields missing %q: %+v", key, item.Fields)
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode field %s: %v", key, err)
	}
	return value
}

func TestWorkItemIssueAPIFlowAndRBAC(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	alice, err := env.st.CreateUser(ctx, "alice", "alice@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := env.st.CreateUser(ctx, "bob", "bob@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	dave, err := env.st.CreateUser(ctx, "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["alice"] = alice
	tokens["bob"] = bob
	tokens["dave"] = dave
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/mechanical/members", env.token, map[string]any{
		"user_ids": []int64{alice.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("assign alice: %d %s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/product-team/members", env.token, map[string]any{
		"user_ids": []int64{bob.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("assign bob: %d %s", rec.Code, rec.Body.String())
	}

	// Validation and RBAC on create.
	rec := env.request(t, http.MethodPost, repoPath+"/work-items", "alice", map[string]any{
		"issue_type": "missing", "title": "x",
	})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_issue_type" {
		t.Fatalf("invalid issue type status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodPost, repoPath+"/work-items", "alice", map[string]any{
		"issue_type": "defect", "title": "x", "fields": map[string]any{"priority": "extreme"},
	})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_work_item_fields" {
		t.Fatalf("invalid fields status=%d body=%s", rec.Code, rec.Body.String())
	}
	var fieldErr errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &fieldErr); err != nil || fieldErr.Error.Details["diagnostics"] == nil {
		t.Fatalf("expected diagnostics in error details: %+v err=%v", fieldErr, err)
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/work-items", "bob", map[string]any{
		"issue_type": "defect", "title": "bob issue",
	}); rec.Code != http.StatusForbidden || decodeErrorCode(t, rec) != "forbidden" {
		t.Fatalf("bob create status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Create issue #1 with typed fields, labels, checklist body.
	rec = env.request(t, http.MethodPost, repoPath+"/work-items", "alice", map[string]any{
		"issue_type": "design-change",
		"title":      "  Tolerance issue  ",
		"body":       "- [ ] inspect\n- [ ] fix\n",
		"labels":     []string{"bug"},
		"fields": map[string]any{
			"priority":     "high",
			"assignee":     "alice",
			"due_date":     "2026-12-31",
			"needs_review": true,
			"owner_team":   "mechanical",
		},
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create issue status=%d body=%s", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != repoPath+"/work-items/1" {
		t.Fatalf("create Location = %q", loc)
	}
	var issue model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &issue); err != nil {
		t.Fatalf("decode issue: %v", err)
	}
	if issue.Number != 1 || issue.Kind != "issue" || issue.State != "open" || issue.Title != "Tolerance issue" ||
		issue.IssueTypeSlug != "design-change" || issue.AuthorID != alice.ID || len(issue.Labels) != 1 || issue.Labels[0] != "bug" {
		t.Fatalf("unexpected issue: %+v", issue)
	}
	if workItemFieldHTTP(t, issue, "card_status") != "backlog" || workItemFieldHTTP(t, issue, "priority") != "high" ||
		workItemFieldHTTP(t, issue, "needs_review") != true || workItemFieldHTTP(t, issue, "owner_team") != "mechanical" {
		t.Fatalf("unexpected issue fields: %+v", issue.Fields)
	}

	// Create issues #2 and #3 through the API.
	for i, issueType := range []string{"defect", "new-part"} {
		rec = env.request(t, http.MethodPost, repoPath+"/work-items", "alice", map[string]any{
			"issue_type_slug": issueType, "title": "Issue " + strconv.Itoa(i+2),
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("create issue %d status=%d body=%s", i+2, rec.Code, rec.Body.String())
		}
		var created model.WorkItem
		if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil || created.Number != i+2 {
			t.Fatalf("created issue %d = %+v err=%v", i+2, created, err)
		}
	}

	// List/filter ordering and read RBAC.
	rec = env.request(t, http.MethodGet, repoPath+"/work-items?kind=issue&state=open&issue_type=defect", "bob", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	var list struct {
		WorkItems []model.WorkItem `json:"work_items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.WorkItems) != 1 || list.WorkItems[0].Number != 2 {
		t.Fatalf("filtered list = %+v err=%v", list, err)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/work-items", "dave", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave list status=%d, want 403", rec.Code)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/work-items", "bob", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("full list status=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list.WorkItems) != 3 ||
		list.WorkItems[0].Number != 1 || list.WorkItems[2].Number != 3 {
		t.Fatalf("full list = %+v err=%v", list, err)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/work-items/1", "bob", nil); rec.Code != http.StatusOK {
		t.Fatalf("bob get issue status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/work-items/1", "dave", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("dave get issue status=%d, want 403", rec.Code)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/work-items/99", "bob", nil); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "work_item_not_found" {
		t.Fatalf("missing issue status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Patch title/body/fields/labels, close, reopen, invalid state.
	rec = env.request(t, http.MethodPatch, repoPath+"/work-items/1", "alice", map[string]any{
		"title":  "Updated tolerance issue",
		"body":   "- [x] inspect\n- [ ] fix\n",
		"labels": []string{"enhancement"},
		"fields": map[string]any{"priority": "low", "needs_review": nil},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch issue status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &issue); err != nil {
		t.Fatalf("decode patched issue: %v", err)
	}
	if issue.Title != "Updated tolerance issue" || len(issue.Labels) != 1 || issue.Labels[0] != "enhancement" ||
		workItemFieldHTTP(t, issue, "priority") != "low" || workItemFieldHTTP(t, issue, "needs_review") != false {
		t.Fatalf("unexpected patched issue: %+v fields=%+v", issue, issue.Fields)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/work-items/1/close", "alice", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("close issue status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &issue); err != nil || issue.State != "closed" || issue.ClosedAt == nil {
		t.Fatalf("closed issue = %+v err=%v", issue, err)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/work-items/1/reopen", "alice", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("reopen issue status=%d", rec.Code)
	}
	var reopened model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &reopened); err != nil || reopened.State != "open" || reopened.ClosedAt != nil {
		t.Fatalf("reopened issue = %+v err=%v", reopened, err)
	}
	if rec = env.request(t, http.MethodPatch, repoPath+"/work-items/1", "alice", map[string]any{"state": "released"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "invalid_work_item_state" {
		t.Fatalf("invalid state status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Comments API.
	rec = env.request(t, http.MethodPost, repoPath+"/work-items/1/comments", "alice", map[string]any{"body": "first comment"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("add comment status=%d body=%s", rec.Code, rec.Body.String())
	}
	var comment model.WorkItemComment
	if err := json.Unmarshal(rec.Body.Bytes(), &comment); err != nil || comment.AuthorUsername != "alice" || comment.Body != "first comment" {
		t.Fatalf("comment = %+v err=%v", comment, err)
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/work-items/1/comments", "bob", map[string]any{"body": "nope"}); rec.Code != http.StatusForbidden {
		t.Fatalf("bob comment status=%d, want 403", rec.Code)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/work-items/1/comments", "bob", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list comments status=%d", rec.Code)
	}
	var comments struct {
		Comments []model.WorkItemComment `json:"comments"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &comments); err != nil || len(comments.Comments) != 1 || comments.Comments[0].Body != "first comment" {
		t.Fatalf("comments = %+v err=%v", comments, err)
	}

	// Relations API with cycle/duplicate/missing checks and removal.
	rec = env.request(t, http.MethodPost, repoPath+"/work-items/1/relations", "alice", map[string]any{
		"relation_type": "sub_issue", "target_number": 2,
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("add relation status=%d body=%s", rec.Code, rec.Body.String())
	}
	var relation model.WorkItemRelation
	if err := json.Unmarshal(rec.Body.Bytes(), &relation); err != nil || relation.SrcNumber != 1 || relation.DstNumber != 2 || relation.RelationType != "sub_issue" {
		t.Fatalf("relation = %+v err=%v", relation, err)
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/work-items/2/relations", "alice", map[string]any{
		"type": "sub_issue", "target_number": 1,
	}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "relation_cycle" {
		t.Fatalf("cycle relation status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/work-items/1/relations", "alice", map[string]any{
		"relation_type": "sub_issue", "target_number": 2,
	}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "relation_exists" {
		t.Fatalf("duplicate relation status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/work-items/1/relations", "alice", map[string]any{
		"relation_type": "blocks", "target_number": 3,
	}); rec.Code != http.StatusCreated {
		t.Fatalf("blocks relation status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, repoPath+"/work-items/1", "bob", nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &issue); err != nil || len(issue.Relations) != 2 {
		t.Fatalf("issue relations = %+v err=%v", issue.Relations, err)
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/work-items/1/relations/sub_issue/2", "alice", nil); rec.Code != http.StatusOK {
		t.Fatalf("remove relation status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/work-items/1/relations/sub_issue/2", "alice", nil); rec.Code != http.StatusNotFound || decodeErrorCode(t, rec) != "relation_not_found" {
		t.Fatalf("remove missing relation status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Linked paths API.
	rec = env.request(t, http.MethodPut, repoPath+"/work-items/1/linked-paths", "alice", map[string]any{
		"paths": []string{"z.txt", "a.txt", "a.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("set linked paths status=%d body=%s", rec.Code, rec.Body.String())
	}
	var linked struct {
		WorkItemID int64    `json:"work_item_id"`
		Number     int      `json:"number"`
		Paths      []string `json:"paths"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &linked); err != nil || linked.Number != 1 || len(linked.Paths) != 2 ||
		linked.Paths[0] != "a.txt" || linked.Paths[1] != "z.txt" {
		t.Fatalf("linked = %+v err=%v", linked, err)
	}
	if rec = env.request(t, http.MethodGet, repoPath+"/work-items/1/linked-paths", "bob", nil); rec.Code != http.StatusOK {
		t.Fatalf("get linked paths status=%d", rec.Code)
	}
	if rec = env.request(t, http.MethodPut, repoPath+"/work-items/1/linked-paths", "alice", map[string]any{"paths": []string{"../x"}}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_path" {
		t.Fatalf("invalid linked path status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPut, repoPath+"/work-items/1/linked-paths", "bob", map[string]any{"paths": []string{"a.txt"}}); rec.Code != http.StatusForbidden {
		t.Fatalf("bob linked path status=%d, want 403", rec.Code)
	}

	// Events recorded through HTTP flow.
	var eventRows int
	if err := env.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action IN ('issue.opened','issue.title_changed','issue.body_edited','issue.checklist_toggled','issue.field_changed','issue.closed','issue.reopened')`,
	).Scan(&eventRows); err != nil || eventRows < 8 {
		t.Fatalf("issue event count = %d err=%v, want >= 8", eventRows, err)
	}
}
