package service_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func passedJob(t *testing.T, fx fixture, actor model.User, repoID int64, commit string) model.Job {
	t.Helper()
	job, err := fx.service.CreateJob(context.Background(), actor, repoID, service.CreateJobInput{CommitSHA: commit}, apiMeta())
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if _, err := fx.db.Exec(`UPDATE jobs SET status = 'passed', exit_code = 0, finished_at = ? WHERE id = ?`,
		time.Now().UTC().Format(time.RFC3339Nano), job.ID); err != nil {
		t.Fatalf("mark job passed: %v", err)
	}
	return job
}

func workflowRepoFixture(t *testing.T) (fixture, model.User, model.User, model.User, model.User, model.User, model.Project, model.Repository, string) {
	t.Helper()
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	carol := rbacUser(t, fx, "carol")
	dave := rbacUser(t, fx, "dave")
	project := ownedProject(t, fx, owner, "work", "private")
	repo, err := fx.service.CreateRepository(context.Background(), owner, "work", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, "work", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}})
	commit := seedFilesBatch(t, fx, owner, repo.ID, "seed-workflow-main", map[string][]byte{
		"docs/a.txt": []byte("alpha\n"),
	})
	return fx, owner, alice, bob, carol, dave, project, repo, commit
}

func TestRepoLifecycleWorkflowTransitionsGuardsAndVisibility(t *testing.T) {
	fx, owner, alice, bob, carol, dave, _, repo, _ := workflowRepoFixture(t)
	ctx := context.Background()

	// repo.first_checkin fired during seed and transitions planned -> in-progress.
	meta, err := fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil {
		t.Fatalf("GetRepositoryMetadata: %v", err)
	}
	if got := decodeMetadataString(t, meta.Fields["status"]); got != "in-progress" {
		t.Fatalf("status after first checkin = %q, want in-progress", got)
	}
	var firstRuleAudit int
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'workflow.rule_applied' AND scope_id = ? AND metadata_json LIKE '%first-checkin-in-progress%'`, repo.ID,
	).Scan(&firstRuleAudit); err != nil || firstRuleAudit != 1 {
		t.Fatalf("first checkin rule audit = %d err=%v, want 1", firstRuleAudit, err)
	}

	// Guard failure locks_empty blocks manual.transition and leaves metadata intact.
	aliceCheckout := mustCheckout(t, fx, alice, repo.ID, "docs/a.txt")
	_, err = fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-review"`)},
	}, apiMeta())
	if model.Code(err) != "workflow_guard_failed" {
		t.Fatalf("transition with active lock code = %q, want workflow_guard_failed (err=%v)", model.Code(err), err)
	}
	var guardErr *model.Error
	if !errors.As(err, &guardErr) || guardErr.Details["rule"] != "submit-for-review" || guardErr.Details["guard"] != "locks_empty" ||
		guardErr.Details["workflow"] != "repo-lifecycle" || guardErr.Details["event"] != "manual.transition" {
		t.Fatalf("guard failure context = %+v", guardErr)
	}
	mustRelease(t, fx, alice, repo.ID, aliceCheckout.LockGroupID)
	meta, err = fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "in-progress" {
		t.Fatalf("status after blocked transition = %+v err=%v", meta, err)
	}
	var guardAudit metadataAuditRow
	if err := fx.db.QueryRowContext(ctx,
		`SELECT action, metadata_json FROM audit_events WHERE action = 'workflow.guard_failed' AND scope_id = ? ORDER BY id DESC LIMIT 1`, repo.ID,
	).Scan(&guardAudit.Action, &guardAudit.Metadata); err != nil {
		t.Fatalf("load guard failure audit: %v", err)
	}
	if !strings.Contains(guardAudit.Metadata, `"rule":"submit-for-review"`) || !strings.Contains(guardAudit.Metadata, `"locks_empty"`) {
		t.Fatalf("unexpected guard failure audit: %s", guardAudit.Metadata)
	}

	// Default workflow has no ci_passed guard: transition succeeds without a passed job.
	updated, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-review"`)},
	}, apiMeta())
	if err != nil {
		t.Fatalf("manual transition to in-review: %v", err)
	}
	if decodeMetadataString(t, updated.Fields["status"]) != "in-review" {
		t.Fatalf("status = %s, want in-review", updated.Fields["status"])
	}
	var appliedRules []string
	rows, err := fx.db.QueryContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'workflow.rule_applied' AND scope_id = ? ORDER BY id ASC`, repo.ID)
	if err != nil {
		t.Fatalf("query rule audit: %v", err)
	}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan rule audit: %v", err)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			if rule, ok := parsed["rule"].(string); ok {
				appliedRules = append(appliedRules, rule)
			}
		}
	}
	rows.Close()
	if len(appliedRules) != 2 || appliedRules[0] != "first-checkin-in-progress" || appliedRules[1] != "submit-for-review" {
		t.Fatalf("applied workflow rules = %v, want deterministic [first-checkin-in-progress submit-for-review]", appliedRules)
	}

	// Unmatched explicit status change is rejected (no manual rule produces it).
	if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"status": json.RawMessage(`"done"`)},
	}, apiMeta()); model.Code(err) != "workflow_transition_not_allowed" {
		t.Fatalf("unmatched transition code = %q", model.Code(err))
	}

	// Metadata schema validation.
	invalidCases := []struct {
		fields map[string]json.RawMessage
		code   string
	}{
		{map[string]json.RawMessage{"unknown_field": json.RawMessage(`"x"`)}, "invalid_repo_metadata"},
		{map[string]json.RawMessage{"status": json.RawMessage(`"bogus"`)}, "invalid_repo_metadata"},
		{map[string]json.RawMessage{"owner_team": json.RawMessage(`"missing-team"`)}, "invalid_repo_metadata"},
	}
	for _, tc := range invalidCases {
		if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{Fields: tc.fields}, apiMeta()); model.Code(err) != tc.code {
			t.Fatalf("metadata validation %+v code = %q, want %s", tc.fields, model.Code(err), tc.code)
		}
	}
	meta, err = fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{
			"priority":   json.RawMessage(`"high"`),
			"owner_team": json.RawMessage(`"mechanical"`),
		},
	}, apiMeta())
	if err != nil || decodeMetadataString(t, meta.Fields["priority"]) != "high" || decodeMetadataString(t, meta.Fields["owner_team"]) != "mechanical" {
		t.Fatalf("metadata update = %+v err=%v", meta, err)
	}

	// pr.merged lifecycle rule: approval alone keeps in-review status unchanged
	// and writable; a new check-in to the source branch is accepted.
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "feature-1", "docs/feature.txt", []byte("feature\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Lifecycle PR", SourceBranch: "feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	// PR auto-assign reviewer from managers + card_status from issues-pr workflow.
	if decodeMetadataString(t, pr.Fields["card_status"]) != "in-review" || decodeMetadataString(t, pr.Fields["assignee"]) != "carol" {
		t.Fatalf("PR pr.opened workflow fields = %v", pr.Fields)
	}
	approvalLockCheckout := mustCheckout(t, fx, alice, repo.ID, "docs/a.txt")
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve review in in-review repo: %v", err)
	}
	mustRelease(t, fx, alice, repo.ID, approvalLockCheckout.LockGroupID)
	meta, err = fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "in-review" {
		t.Fatalf("status after approval = %+v err=%v, want in-review", meta, err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "feature-2", "docs/feature-2.txt", []byte("feature two\n"), "add")
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("re-approve review after new source checkin: %v", err)
	}
	// Hold lock before merging: pr.merged approve-release guard locks_empty fails
	// without changing refs, PR state, or repository metadata.
	ownerLockCheckout := mustCheckout(t, fx, alice, repo.ID, "docs/a.txt")
	mainBeforeBlockedRelease := branchHead(t, fx, repo.ID, "main")
	_, err = fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if model.Code(err) != "workflow_guard_failed" {
		t.Fatalf("release with lock code = %q, want workflow_guard_failed (err=%v)", model.Code(err), err)
	}
	var wfErr *model.Error
	if !errors.As(err, &wfErr) || wfErr.Details["rule"] != "approve-release" || wfErr.Details["guard"] != "locks_empty" ||
		wfErr.Details["workflow"] != "repo-lifecycle" || wfErr.Details["event"] != "pr.merged" {
		t.Fatalf("release guard context = %+v", wfErr)
	}
	if headAfter := branchHead(t, fx, repo.ID, "main"); headAfter != mainBeforeBlockedRelease {
		t.Fatalf("blocked release moved main from %s to %s", mainBeforeBlockedRelease, headAfter)
	}
	blockedPR, err := fx.service.GetPullRequest(ctx, owner, repo.ID, pr.Number)
	if err != nil || blockedPR.State != "open" {
		t.Fatalf("blocked release PR = %+v err=%v", blockedPR, err)
	}
	if _, err := fx.service.GetBranch(ctx, owner, repo.ID, "feature"); err != nil {
		t.Fatalf("blocked release removed source branch: %v", err)
	}
	meta, err = fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "in-review" {
		t.Fatalf("blocked release changed metadata = %+v err=%v", meta, err)
	}
	mustRelease(t, fx, alice, repo.ID, ownerLockCheckout.LockGroupID)
	released, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil || released.State != "released" {
		t.Fatalf("merge release after guard cleared = %+v err=%v", released, err)
	}
	meta, err = fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "done" {
		t.Fatalf("status after pr.merged = %+v err=%v", meta, err)
	}
	// done is read-only: mechanical checkout fails; product-team visible.
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice done checkout code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.GetRepository(ctx, bob, "work", "part-x"); err != nil {
		t.Fatalf("bob done visibility: %v", err)
	}

	// start-revision guard pass/fail and in-revision visibility narrowing.
	adminCheckout := mustCheckout(t, fx, fx.user, repo.ID, "docs/admin.txt")
	if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-revision"`)},
	}, apiMeta()); model.Code(err) != "workflow_guard_failed" {
		t.Fatalf("start-revision with lock code = %q", model.Code(err))
	}
	mustRelease(t, fx, fx.user, repo.ID, adminCheckout.LockGroupID)
	revised, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-revision"`)},
	}, apiMeta())
	if err != nil || decodeMetadataString(t, revised.Fields["status"]) != "in-revision" {
		t.Fatalf("start-revision = %+v err=%v", revised, err)
	}
	if _, err := fx.service.GetRepository(ctx, bob, "work", "part-x"); model.Code(err) != "forbidden" {
		t.Fatalf("bob in-revision visibility code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.GetRepository(ctx, alice, "work", "part-x"); err != nil {
		t.Fatalf("alice in-revision should stay visible: %v", err)
	}
	if _, err := fx.service.GetRepository(ctx, dave, "work", "part-x"); model.Code(err) != "forbidden" {
		t.Fatalf("dave outsider code = %q", model.Code(err))
	}
	var workflowEvents int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action IN ('workflow.rule_applied','workflow.guard_failed') AND scope_id = ?`, repo.ID).Scan(&workflowEvents); err != nil || workflowEvents < 8 {
		t.Fatalf("workflow audit count = %d err=%v, want >= 8", workflowEvents, err)
	}
}

type metadataAuditRow struct {
	Action   string
	Metadata string
}

func TestExplicitCIPassedGuardRequiresPassedJob(t *testing.T) {
	fx, owner, _, _, _, _, project, repo, commit := workflowRepoFixture(t)
	ctx := context.Background()

	files, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	workflow := string(files["workflows/repo-lifecycle.yaml"])
	const marker = "  - name: submit-for-review\n    event: manual.transition\n    when:\n      field: status\n      equals: in-progress\n    guards:\n      - locks_empty\n"
	if !strings.Contains(workflow, marker) {
		t.Fatal("default repo-lifecycle template missing submit-for-review guard block")
	}
	workflow = strings.Replace(workflow, marker, marker+"      - ci_passed\n", 1)
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(workflow), "explicit-ci-guard")

	updateStatus := func() error {
		_, updateErr := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
			Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-review"`)},
		}, apiMeta())
		return updateErr
	}

	// No job: explicit ci_passed guard rejects transition.
	err = updateStatus()
	if model.Code(err) != "workflow_guard_failed" {
		t.Fatalf("transition with explicit ci guard and no job code = %q, want workflow_guard_failed (err=%v)", model.Code(err), err)
	}
	var guardErr *model.Error
	if !errors.As(err, &guardErr) || guardErr.Details["guard"] != "ci_passed" || guardErr.Details["rule"] != "submit-for-review" {
		t.Fatalf("explicit ci guard details = %+v", guardErr)
	}

	// Failed latest job: explicit ci_passed guard rejects transition.
	failedJob, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{CommitSHA: commit}, apiMeta())
	if err != nil {
		t.Fatalf("CreateJob failed: %v", err)
	}
	if _, err := fx.db.Exec(`UPDATE jobs SET status = 'failed', exit_code = 1, finished_at = ? WHERE id = ?`,
		time.Now().UTC().Format(time.RFC3339Nano), failedJob.ID); err != nil {
		t.Fatalf("mark job failed: %v", err)
	}
	err = updateStatus()
	if model.Code(err) != "workflow_guard_failed" {
		t.Fatalf("transition with explicit ci guard and failed job code = %q, want workflow_guard_failed (err=%v)", model.Code(err), err)
	}
	if !errors.As(err, &guardErr) || guardErr.Details["guard"] != "ci_passed" {
		t.Fatalf("explicit ci guard failed-job details = %+v", guardErr)
	}

	// Passed latest job: explicit ci_passed guard allows transition.
	_ = passedJob(t, fx, owner, repo.ID, commit)
	updated, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-review"`)},
	}, apiMeta())
	if err != nil {
		t.Fatalf("transition with explicit ci guard and passed job: %v", err)
	}
	if decodeMetadataString(t, updated.Fields["status"]) != "in-review" {
		t.Fatalf("status = %s, want in-review", updated.Fields["status"])
	}
}

func decodeMetadataString(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	if len(raw) == 0 {
		return ""
	}
	var value string
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatalf("decode metadata string %s: %v", string(raw), err)
	}
	return value
}

func TestIssuePRWorkflowFieldChangeOrderingSubIssuesAndPRGuards(t *testing.T) {
	fx, owner, alice, _, carol, _, project, repo, _ := workflowRepoFixture(t)
	ctx := context.Background()
	_ = carol
	_ = alice
	customWorkflow := `apiVersion: parametron.pdm/v1
kind: IssuePRWorkflow
rules:
  - name: field-high-first
    event: issue.field_changed
    when:
      field: priority
      equals: high
    actions:
      - type: set-work-item-field
        field: card_status
        value: in-review
  - name: field-high-second
    event: issue.field_changed
    when:
      field: priority
      equals: high
    actions:
      - type: set-work-item-field
        field: card_status
        value: done
  - name: sub-issues-done
    event: issue.sub_issues_completed
    actions:
      - type: set-work-item-field
        field: card_status
        value: done
  - name: opened-urgent-defect
    event: issue.opened
    when:
      issue_type: defect
      field: priority
      equals: urgent
    actions:
      - type: assign-reviewer
        team: mechanical
  - name: pr-opened-card
    event: pr.opened
    actions:
      - type: set-work-item-field
        field: card_status
        value: in-review
  - name: release-guards
    event: pr.merged
    guards:
      - blocking-issues-closed
      - sub-issues-completed
`
	_ = updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/issues-pr.yaml", []byte(customWorkflow), "workflow-custom")

	// issue.opened automation with condition + assign-reviewer.
	urgentIssue, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{
		IssueType: "defect", Title: "Urgent defect", Fields: map[string]json.RawMessage{"priority": json.RawMessage(`"urgent"`)},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue urgent: %v", err)
	}
	if decodeMetadataString(t, urgentIssue.Fields["assignee"]) != "alice" {
		t.Fatalf("urgent defect assignee = %v, want alice", urgentIssue.Fields["assignee"])
	}

	// issue.field_changed ordering: two matching rules apply in declared order.
	ordered, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "Ordering"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue ordering: %v", err)
	}
	patched, err := fx.service.PatchWorkItem(ctx, owner, repo.ID, ordered.Number, service.PatchWorkItemInput{
		Fields: map[string]json.RawMessage{"priority": json.RawMessage(`"high"`)},
	}, apiMeta())
	if err != nil {
		t.Fatalf("PatchWorkItem priority high: %v", err)
	}
	if decodeMetadataString(t, patched.Fields["card_status"]) != "done" {
		t.Fatalf("ordered field automation card_status = %v, want done", patched.Fields["card_status"])
	}
	var orderedRules []string
	rows, err := fx.db.QueryContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'workflow.rule_applied' AND scope_id = ? AND metadata_json LIKE '%field-high-%' ORDER BY id ASC`, repo.ID)
	if err != nil {
		t.Fatalf("query rule order: %v", err)
	}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatalf("scan rule order: %v", err)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(raw), &parsed); err == nil {
			if rule, ok := parsed["rule"].(string); ok {
				orderedRules = append(orderedRules, rule)
			}
		}
	}
	rows.Close()
	if len(orderedRules) != 2 || orderedRules[0] != "field-high-first" || orderedRules[1] != "field-high-second" {
		t.Fatalf("rule order = %v", orderedRules)
	}

	// issue.sub_issues_completed fires only when all sub-issues close.
	parent, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "Parent"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue parent: %v", err)
	}
	child1, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "Child 1"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue child1: %v", err)
	}
	child2, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "Child 2"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue child2: %v", err)
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, owner, repo.ID, parent.Number, service.AddRelationInput{RelationType: "sub_issue", TargetNumber: child1.Number}, apiMeta()); err != nil {
		t.Fatalf("add sub_issue child1: %v", err)
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, owner, repo.ID, parent.Number, service.AddRelationInput{RelationType: "sub_issue", TargetNumber: child2.Number}, apiMeta()); err != nil {
		t.Fatalf("add sub_issue child2: %v", err)
	}
	if _, err := fx.service.CloseWorkItem(ctx, owner, repo.ID, child1.Number, apiMeta()); err != nil {
		t.Fatalf("close child1: %v", err)
	}
	parentMid, err := fx.service.GetWorkItem(ctx, owner, repo.ID, parent.Number)
	if err != nil || decodeMetadataString(t, parentMid.Fields["card_status"]) != "backlog" {
		t.Fatalf("parent after one child closed = %+v err=%v", parentMid, err)
	}
	if _, err := fx.service.CloseWorkItem(ctx, owner, repo.ID, child2.Number, apiMeta()); err != nil {
		t.Fatalf("close child2: %v", err)
	}
	parentDone, err := fx.service.GetWorkItem(ctx, owner, repo.ID, parent.Number)
	if err != nil || decodeMetadataString(t, parentDone.Fields["card_status"]) != "done" {
		t.Fatalf("parent after all children closed = %+v err=%v", parentDone, err)
	}
	var subRuleCount int
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'workflow.rule_applied' AND scope_id = ? AND metadata_json LIKE '%"rule":"sub-issues-done"%'`, repo.ID,
	).Scan(&subRuleCount); err != nil || subRuleCount != 1 {
		t.Fatalf("sub-issues-done rule count = %d err=%v, want 1", subRuleCount, err)
	}

	// PR release blocked by open blocking issue and open sub-issue, then unblocked.
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature", StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("CreateBranch: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, repo.ID, "feature", "guard-pr-1", "docs/guard.txt", []byte("guard\n"), "add")
	pr, err := fx.service.CreatePullRequest(ctx, owner, repo.ID, service.CreatePullRequestInput{
		Title: "Guarded PR", SourceBranch: "feature", TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreatePullRequest: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("guarded PR approval: %v", err)
	}
	blocker, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "Blocker"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue blocker: %v", err)
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, owner, repo.ID, blocker.Number, service.AddRelationInput{RelationType: "blocks", TargetNumber: pr.Number}, apiMeta()); err != nil {
		t.Fatalf("add blocks relation: %v", err)
	}
	openSub, err := fx.service.CreateIssue(ctx, owner, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "Open sub"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateIssue open sub: %v", err)
	}
	if _, err := fx.service.AddWorkItemRelation(ctx, owner, repo.ID, pr.Number, service.AddRelationInput{RelationType: "sub_issue", TargetNumber: openSub.Number}, apiMeta()); err != nil {
		t.Fatalf("add pr sub_issue relation: %v", err)
	}
	_, err = fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if model.Code(err) != "workflow_guard_failed" {
		t.Fatalf("release with blockers code = %q, want workflow_guard_failed (err=%v)", model.Code(err), err)
	}
	var releaseGuardErr *model.Error
	if !errors.As(err, &releaseGuardErr) || releaseGuardErr.Details["rule"] != "release-guards" ||
		releaseGuardErr.Details["guard"] != "blocking-issues-closed" {
		t.Fatalf("release guard context = %+v", releaseGuardErr)
	}
	if _, err := fx.service.GetBranch(ctx, owner, repo.ID, "feature"); err != nil {
		t.Fatalf("blocked release deleted source branch: %v", err)
	}
	if _, err := fx.service.CloseWorkItem(ctx, owner, repo.ID, blocker.Number, apiMeta()); err != nil {
		t.Fatalf("close blocker: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "workflow_guard_failed" {
		t.Fatalf("release with open sub-issue code = %q", model.Code(err))
	} else if !errors.As(err, &releaseGuardErr) || releaseGuardErr.Details["guard"] != "sub-issues-completed" {
		t.Fatalf("sub-issue guard context = %+v", releaseGuardErr)
	}
	if _, err := fx.service.CloseWorkItem(ctx, owner, repo.ID, openSub.Number, apiMeta()); err != nil {
		t.Fatalf("close openSub: %v", err)
	}
	released, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil || released.State != "released" {
		t.Fatalf("release after resolving guards = %+v err=%v", released, err)
	}
	if _, err := fx.service.GetBranch(ctx, owner, repo.ID, "feature"); model.Code(err) != "branch_not_found" {
		t.Fatalf("source branch cleanup after guarded release code = %q", model.Code(err))
	}
	// Ensure workflow pr.merged rule applied audit exists.
	var releaseRuleAudit int
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'workflow.rule_applied' AND scope_id = ? AND metadata_json LIKE '%"rule":"release-guards"%'`, repo.ID,
	).Scan(&releaseRuleAudit); err != nil || releaseRuleAudit != 1 {
		t.Fatalf("release-guards rule audit = %d err=%v, want 1", releaseRuleAudit, err)
	}
	// Field automation on issue.field_changed emits standard domain event.
	var fieldEvent string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'issue.field_changed' AND scope_id = ? AND metadata_json LIKE '%"source":"workflow"%' AND metadata_json LIKE '%"rule":"field-high-first"%' ORDER BY id ASC LIMIT 1`, repo.ID,
	).Scan(&fieldEvent); err != nil {
		t.Fatalf("load workflow issue.field_changed audit: %v", err)
	}
	if !strings.Contains(fieldEvent, `"source":"workflow"`) || !strings.Contains(fieldEvent, `"rule":"field-high-first"`) {
		t.Fatalf("unexpected workflow field_changed metadata: %s", fieldEvent)
	}
}

func TestWorkflowCompileValidationUnknownActionsGuardsFields(t *testing.T) {
	files, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	files["workflows/issues-pr.yaml"] = []byte(`apiVersion: parametron.pdm/v1
kind: IssuePRWorkflow
rules:
  - name: bad-issue-rule
    event: issue.opened
    when:
      field: nope_field
      equals: x
    guards:
      - unknown-guard
    actions:
      - type: unknown-action
  - name: bad-field-action
    event: issue.opened
    actions:
      - type: set-work-item-field
        field: missing_field
        value: x
`)
	_, result := policypkg.Compile(files)
	if result.Valid {
		t.Fatal("compile must reject unknown guard/action/field")
	}
	paths := map[string]string{}
	for _, diag := range result.Diagnostics {
		paths[diag.File+"|"+diag.Path] = diag.Code
	}
	for _, expected := range []string{
		"workflows/issues-pr.yaml|rules[0].when.field",
		"workflows/issues-pr.yaml|rules[0].guards[0]",
		"workflows/issues-pr.yaml|rules[0].actions[0].type",
		"workflows/issues-pr.yaml|rules[1].actions[0].field",
	} {
		if _, ok := paths[expected]; !ok {
			t.Fatalf("missing diagnostic for %s in %v", expected, paths)
		}
	}
	files["workflows/repo-lifecycle.yaml"] = []byte(`apiVersion: parametron.pdm/v1
kind: RepoWorkflow
rules:
  - name: bad-repo-rule
    event: repo.first_checkin
    when:
      field: nope
      equals: x
    guards:
      - bad-guard
    actions:
      - type: set-repo-metadata
        field: nope_value
        value: x
`)
	_, repoResult := policypkg.Compile(files)
	if repoResult.Valid {
		t.Fatal("compile must reject repo workflow unknown field/guard")
	}
	repoPaths := map[string]string{}
	for _, diag := range repoResult.Diagnostics {
		if diag.File == "workflows/repo-lifecycle.yaml" {
			repoPaths[diag.Path] = diag.Code
		}
	}
	for _, expectedPath := range []string{"rules[0].when.field", "rules[0].guards[0]", "rules[0].actions[0].field"} {
		if _, ok := repoPaths[expectedPath]; !ok {
			t.Fatalf("missing repo workflow diagnostic for %s in %v", expectedPath, repoPaths)
		}
	}
}
