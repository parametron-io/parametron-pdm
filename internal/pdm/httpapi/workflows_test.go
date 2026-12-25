package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func TestRepositoryMetadataAndWorkflowAutomationHTTP(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	mainCommit := seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "main-workflow-seed", []byte("alpha\n"))

	// First check-in workflow transitions planned -> in-progress.
	rec := env.request(t, http.MethodGet, repoPath+"/metadata", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get metadata status = %d (body=%s)", rec.Code, rec.Body.String())
	}
	var metadata service.RepositoryMetadata
	if err := json.Unmarshal(rec.Body.Bytes(), &metadata); err != nil {
		t.Fatalf("decode metadata: %v", err)
	}
	if string(metadata.Fields["status"]) != `"in-progress"` {
		t.Fatalf("status after first checkin = %s, want in-progress", metadata.Fields["status"])
	}

	// Metadata validation failures.
	if rec = env.request(t, http.MethodPatch, repoPath+"/metadata", env.token, map[string]any{"nope": "x"}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_repo_metadata" {
		t.Fatalf("unknown metadata field status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPatch, repoPath+"/metadata", env.token, map[string]any{"priority": "mega"}); rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_repo_metadata" {
		t.Fatalf("invalid metadata option status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Missing passed job fails ci_passed guard with rule context.
	rec = env.request(t, http.MethodPatch, repoPath+"/metadata", env.token, map[string]any{"status": "in-review"})
	if rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "workflow_guard_failed" {
		t.Fatalf("transition without ci status=%d body=%s", rec.Code, rec.Body.String())
	}
	var guardEnvelope errorEnvelope
	if err := json.Unmarshal(rec.Body.Bytes(), &guardEnvelope); err != nil {
		t.Fatalf("decode guard error: %v", err)
	}
	if guardEnvelope.Error.Details["guard"] != "ci_passed" || guardEnvelope.Error.Details["rule"] != "submit-for-review" {
		t.Fatalf("guard details = %+v", guardEnvelope.Error.Details)
	}
	job, err := env.st.CreateJob(ctx, store.CreateJobParams{
		RepoID: repoID, CommitSHA: mainCommit, TriggerEvent: "manual", WorkflowName: "engine",
		ActorID: env.user.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if _, err := env.db.Exec(`UPDATE jobs SET status = 'passed', exit_code = 0, finished_at = ? WHERE id = ?`,
		time.Now().UTC().Format(time.RFC3339Nano), job.ID); err != nil {
		t.Fatalf("mark job passed: %v", err)
	}
	// Passing transition with wrapped and flat payloads via compiled rules.
	rec = env.request(t, http.MethodPatch, repoPath+"/metadata", env.token, map[string]any{
		"fields": map[string]any{"status": "in-review", "priority": "high"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("patch metadata status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &metadata); err != nil {
		t.Fatalf("decode patched metadata: %v", err)
	}
	if string(metadata.Fields["status"]) != `"in-review"` || string(metadata.Fields["priority"]) != `"high"` {
		t.Fatalf("patched metadata = %v", metadata.Fields)
	}
	// Unmatched transition rejected.
	if rec = env.request(t, http.MethodPatch, repoPath+"/metadata", env.token, map[string]any{"status": "done"}); rec.Code != http.StatusConflict || decodeErrorCode(t, rec) != "workflow_transition_not_allowed" {
		t.Fatalf("unmatched transition status=%d body=%s", rec.Code, rec.Body.String())
	}
	var appliedMetadata string
	if err := env.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'workflow.rule_applied' AND scope_id = ? AND metadata_json LIKE '%submit-for-review%'`, repoID,
	).Scan(&appliedMetadata); err != nil {
		t.Fatalf("load submit-for-review audit: %v", err)
	}
	if !strings.Contains(appliedMetadata, `"rule":"submit-for-review"`) || !strings.Contains(appliedMetadata, `"event":"manual.transition"`) {
		t.Fatalf("unexpected workflow audit: %s", appliedMetadata)
	}
	var metadataAuditCount int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.metadata_changed' AND scope_id = ?`, repoID).Scan(&metadataAuditCount); err != nil || metadataAuditCount < 2 {
		t.Fatalf("metadata audit count = %d err=%v", metadataAuditCount, err)
	}

	// PR open automation assigns a reviewer and sets card_status; approval
	// transitions repo status to done and review submission moves card_status to done.
	carol, err := env.st.CreateUser(ctx, "carol", "carol@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser carol: %v", err)
	}
	if rec = env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/managers/members", env.token, map[string]any{
		"user_ids": []int64{carol.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("assign managers: %d %s", rec.Code, rec.Body.String())
	}
	if rec = env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{"name": "feature"}); rec.Code != http.StatusCreated {
		t.Fatalf("create branch: %d %s", rec.Code, rec.Body.String())
	}
	_ = commitHTTPBranchFile(t, env, env.token, repoID, "feature", "docs/feature.txt", "workflow-pr-file", []byte("feature\n"), "add")
	rec = env.request(t, http.MethodPost, repoPath+"/pull-requests", env.token, map[string]any{
		"title": "Workflow PR", "source_branch": "feature", "target_branch": "main",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create PR status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pr model.WorkItem
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil {
		t.Fatalf("decode PR: %v", err)
	}
	if string(pr.Fields["card_status"]) != `"in-review"` || string(pr.Fields["assignee"]) != `"carol"` {
		t.Fatalf("PR workflow fields = %v", pr.Fields)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/pull-requests/"+strconv.Itoa(pr.Number)+"/reviews", env.token, map[string]any{
		"status": "approved",
	})
	if rec.Code != http.StatusCreated {
		t.Fatalf("approve review status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, repoPath+"/pull-requests/"+strconv.Itoa(pr.Number), env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get PR after review status=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &pr); err != nil {
		t.Fatalf("decode PR after review: %v", err)
	}
	if string(pr.Fields["card_status"]) != `"done"` {
		t.Fatalf("PR card_status after review = %s, want done", pr.Fields["card_status"])
	}
	rec = env.request(t, http.MethodGet, repoPath+"/metadata", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get metadata after approval status=%d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &metadata); err != nil {
		t.Fatalf("decode metadata after approval: %v", err)
	}
	if string(metadata.Fields["status"]) != `"done"` {
		t.Fatalf("status after approved PR = %s, want done", metadata.Fields["status"])
	}
	for _, rule := range []string{"approve-release", "request-review-status", "auto-assign-pr-reviewer"} {
		var count int
		if err := env.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM audit_events WHERE action = 'workflow.rule_applied' AND scope_id = ? AND metadata_json LIKE ?`,
			repoID, `%"rule":"`+rule+`"%`,
		).Scan(&count); err != nil || count < 1 {
			t.Fatalf("workflow rule %s audit count = %d err=%v", rule, count, err)
		}
	}
	var reviewerEvents int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'pr.reviewer_assigned' AND scope_id = ?`, repoID).Scan(&reviewerEvents); err != nil || reviewerEvents != 1 {
		t.Fatalf("pr.reviewer_assigned count = %d err=%v", reviewerEvents, err)
	}
}
