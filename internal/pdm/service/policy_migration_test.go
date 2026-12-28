package service_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func legacyWorkflowYAMLForTest(t *testing.T) string {
	t.Helper()
	files, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	workflow := string(files["workflows/repo-lifecycle.yaml"])
	approvalBlock := "approval:\n  team: managers\n  needed: 1\n  ask_again: true\n"
	if !strings.Contains(workflow, approvalBlock) {
		t.Fatal("default workflow missing approval block")
	}
	workflow = strings.Replace(workflow, approvalBlock, "", 1)
	workflow = strings.Replace(workflow, "  - name: approve-release\n    event: pr.merged\n", "  - name: approve-release\n    event: pr.approved\n", 1)
	legacyRule := "  - name: approve-release\n    event: pr.approved\n    when:\n      field: status\n      equals: in-review\n    guards:\n      - locks_empty\n      - metadata_required\n"
	customRule := "  - name: approve-release\n    event: pr.approved\n    when:\n      field: status\n      equals: in-review\n    guards:\n      - locks_empty\n"
	if !strings.Contains(workflow, legacyRule) {
		t.Fatal("default workflow missing legacy-style approve-release rule")
	}
	workflow = strings.Replace(workflow, legacyRule, customRule, 1)
	resubmitBlock := "  - name: resubmit-for-review\n    event: manual.transition\n    when:\n      field: status\n      equals: in-revision\n    guards:\n      - locks_empty\n    actions:\n      - type: set-repo-metadata\n        field: status\n        value: in-review\n"
	if !strings.Contains(workflow, resubmitBlock) {
		t.Fatal("default workflow missing resubmit-for-review rule")
	}
	workflow = strings.Replace(workflow, resubmitBlock, "", 1)
	return workflow
}

func migratedWorkflowYAMLFromLegacy(t *testing.T, legacy string) string {
	t.Helper()
	workflow := strings.Replace(legacy, "kind: RepoWorkflow\n", "kind: RepoWorkflow\napproval:\n  team: managers\n  needed: 1\n  ask_again: true\n", 1)
	workflow = strings.Replace(workflow, "  - name: approve-release\n    event: pr.approved\n", "  - name: approve-release\n    event: pr.merged\n", 1)
	resubmitBlock := "  - name: resubmit-for-review\n    event: manual.transition\n    when:\n      field: status\n      equals: in-revision\n    guards:\n      - locks_empty\n    actions:\n      - type: set-repo-metadata\n        field: status\n        value: in-review\n"
	workflow = strings.Replace(workflow, "  - name: start-revision\n", resubmitBlock+"  - name: start-revision\n", 1)
	if workflow == legacy {
		t.Fatal("migration workflow construction made no change")
	}
	return workflow
}

func compiledPolicyForTest(t *testing.T, fx fixture, projectID int64) (policypkg.CompiledPolicy, string) {
	t.Helper()
	row, err := fx.store.GetCompiledPolicy(context.Background(), projectID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy: %v", err)
	}
	var compiled policypkg.CompiledPolicy
	if err := json.Unmarshal(row.PolicyBlob, &compiled); err != nil {
		t.Fatalf("decode compiled policy: %v", err)
	}
	return compiled, string(row.PolicyBlob)
}

func findRepoRule(compiled policypkg.CompiledPolicy, name string) (int, *policypkg.RepoWorkflowRule) {
	for i := range compiled.Workflows.RepoLifecycle {
		if compiled.Workflows.RepoLifecycle[i].Name == name {
			return i, &compiled.Workflows.RepoLifecycle[i]
		}
	}
	return -1, nil
}

func openConfigWorkflowPR(t *testing.T, fx fixture, actor model.User, project model.Project, branch, key, content string) model.WorkItem {
	t.Helper()
	ctx := context.Background()
	if _, err := fx.service.CreateBranch(ctx, actor, project.ConfigRepoID, service.CreateBranchInput{Name: branch, StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("config branch %s: %v", branch, err)
	}
	path := "workflows/repo-lifecycle.yaml"
	checkout, err := fx.service.Checkout(ctx, actor, project.ConfigRepoID, service.CheckoutInput{Branch: branch, Paths: []string{path}}, apiMeta())
	if err != nil {
		t.Fatalf("config checkout %s: %v", branch, err)
	}
	digest := uploadObject(t, fx, []byte(content))
	if _, err := fx.service.Checkin(ctx, actor, project.ConfigRepoID, service.CheckinInput{
		Branch: branch, BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: key,
		Changes: []model.CheckinChange{{Path: path, Action: string(model.ActionModify), SHA256: digest}},
	}, apiMeta()); err != nil {
		t.Fatalf("config checkin %s: %v", branch, err)
	}
	if _, err := fx.service.ReleaseLockGroup(ctx, actor, project.ConfigRepoID, checkout.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("config lock release: %v", err)
	}
	pr, err := fx.service.CreatePullRequest(ctx, actor, project.ConfigRepoID, service.CreatePullRequestInput{
		Title: "Policy migration " + key, SourceBranch: branch, TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("config PR create: %v", err)
	}
	return pr
}

func TestLegacyPolicyMigrationStuckRepoAndTwoRevisionCompletion(t *testing.T) {
	fx, owner, alice, bob, carol, _, project, repo, _ := workflowRepoFixture(t)
	ctx := context.Background()
	legacyYAML := legacyWorkflowYAMLForTest(t)
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(legacyYAML), "legacy-policy-fixture")
	legacyCompiled, legacyBlob := compiledPolicyForTest(t, fx, project.ID)
	if legacyCompiled.Workflows.Approval != nil {
		t.Fatalf("legacy fixture should not have approval section: %+v", legacyCompiled.Workflows.Approval)
	}
	if _, rule := findRepoRule(legacyCompiled, "approve-release"); rule == nil || rule.Event != "pr.approved" || len(rule.Guards) != 1 || rule.Guards[0] != "locks_empty" {
		t.Fatalf("unexpected legacy approve-release rule: %+v", rule)
	}
	if idx, _ := findRepoRule(legacyCompiled, "resubmit-for-review"); idx >= 0 {
		t.Fatal("legacy fixture should not contain resubmit-for-review")
	}
	configMainBefore := branchHead(t, fx, project.ConfigRepoID, "main")

	// Legacy behavior: in-review + approval sets done/read-only and blocks merge.
	setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
	pr := openFeaturePR(t, fx, owner, repo.ID, "legacy-feature", "legacy-feature-1", "docs/legacy-feature.txt", []byte("legacy\n"))
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("legacy approve: %v", err)
	}
	meta, err := fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "done" {
		t.Fatalf("legacy approval status = %+v err=%v, want done", meta, err)
	}
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("legacy done checkout code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("stuck legacy merge code = %q, want forbidden", model.Code(err))
	}
	_, blobAfterApproval := compiledPolicyForTest(t, fx, project.ID)
	if blobAfterApproval != legacyBlob {
		t.Fatal("legacy approval silently rewrote compiled policy")
	}
	if got := branchHead(t, fx, project.ConfigRepoID, "main"); got != configMainBefore {
		t.Fatal("legacy approval changed config repository")
	}

	// Migration config PR: approval is required before policy changes.
	migratedYAML := migratedWorkflowYAMLFromLegacy(t, legacyYAML)
	migPR := openConfigWorkflowPR(t, fx, owner, project, "cfg-migrate-policy", "cfg-migrate-policy-1", migratedYAML)
	if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, migPR.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "approval_required" {
		t.Fatalf("migration PR without approval code = %q, want approval_required", model.Code(err))
	}
	_, blobStillLegacy := compiledPolicyForTest(t, fx, project.ID)
	if blobStillLegacy != legacyBlob {
		t.Fatal("unapproved migration PR changed compiled policy")
	}
	if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, migPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("sole policy admin migration approval: %v", err)
	}
	if metadata := latestAuditMetadata(t, fx, "pr.approved", project.ConfigRepoID); !strings.Contains(metadata, `"solePolicyAdminException":true`) {
		t.Fatalf("sole policy admin approval audit missing exception: %s", metadata)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, migPR.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("migration config PR release: %v", err)
	}
	if metadata := latestAuditMetadata(t, fx, "pr.merged", project.ConfigRepoID); !strings.Contains(metadata, `"solePolicyAdminException":true`) {
		t.Fatalf("sole policy admin migration merge audit missing exception: %s", metadata)
	}
	migratedCompiled, _ := compiledPolicyForTest(t, fx, project.ID)
	if migratedCompiled.Workflows.Approval == nil || migratedCompiled.Workflows.Approval.Team != "managers" ||
		migratedCompiled.Workflows.Approval.Needed == nil || *migratedCompiled.Workflows.Approval.Needed != 1 ||
		migratedCompiled.Workflows.Approval.AskAgain == nil || !*migratedCompiled.Workflows.Approval.AskAgain {
		t.Fatalf("migrated approval policy = %+v", migratedCompiled.Workflows.Approval)
	}
	approveIdx, approveRule := findRepoRule(migratedCompiled, "approve-release")
	resubmitIdx, resubmitRule := findRepoRule(migratedCompiled, "resubmit-for-review")
	startIdx, _ := findRepoRule(migratedCompiled, "start-revision")
	if approveRule == nil || approveRule.Event != "pr.merged" || len(approveRule.Guards) != 1 || approveRule.Guards[0] != "locks_empty" {
		t.Fatalf("migrated approve-release rule did not preserve custom guard: %+v", approveRule)
	}
	if resubmitRule == nil || resubmitIdx > startIdx || resubmitIdx < approveIdx {
		t.Fatalf("resubmit-for-review order approve=%d resubmit=%d start=%d", approveIdx, resubmitIdx, startIdx)
	}

	// Unstick the legacy done/read-only repository and merge the existing approved PR.
	if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-revision"`)},
	}, apiMeta()); err != nil {
		t.Fatalf("unstick start-revision: %v", err)
	}
	if _, err := fx.service.GetRepository(ctx, bob, "work", "part-x"); model.Code(err) != "forbidden" {
		t.Fatalf("product-team in-revision visibility code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-review"`)},
	}, apiMeta()); err != nil {
		t.Fatalf("unstick resubmit-for-review: %v", err)
	}
	if _, err := fx.service.GetRepository(ctx, bob, "work", "part-x"); err != nil {
		t.Fatalf("product-team should see repo after resubmit: %v", err)
	}
	released, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil || released.State != "released" {
		t.Fatalf("merge previously stuck approved PR = %+v err=%v", released, err)
	}
	meta, err = fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "done" {
		t.Fatalf("status after stuck PR merge = %+v err=%v, want done", meta, err)
	}
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("merged repo should be read-only: code=%q", model.Code(err))
	}

	// Two revision cycles complete normally after migration.
	for revision := 1; revision <= 2; revision++ {
		if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
			Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-revision"`)},
		}, apiMeta()); err != nil {
			t.Fatalf("revision %d start-revision: %v", revision, err)
		}
		if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
			Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-review"`)},
		}, apiMeta()); err != nil {
			t.Fatalf("revision %d resubmit-for-review: %v", revision, err)
		}
		if _, err := fx.service.GetRepository(ctx, bob, "work", "part-x"); err != nil {
			t.Fatalf("revision %d product-team visibility: %v", revision, err)
		}
		branch := fmt.Sprintf("revision-%d", revision)
		revisionPR := openFeaturePR(t, fx, owner, repo.ID, branch, fmt.Sprintf("revision-%d-1", revision), fmt.Sprintf("docs/revision-%d.txt", revision), []byte(fmt.Sprintf("revision %d\n", revision)))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, revisionPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("revision %d approval: %v", revision, err)
		}
		merged, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, revisionPR.Number, service.ReleasePullRequestInput{}, apiMeta())
		if err != nil || merged.State != "released" {
			t.Fatalf("revision %d merge = %+v err=%v", revision, merged, err)
		}
		meta, err = fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
		if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "done" {
			t.Fatalf("revision %d status = %+v err=%v, want done", revision, meta, err)
		}
		if _, err := fx.service.GetRepository(ctx, bob, "work", "part-x"); err != nil {
			t.Fatalf("revision %d product-team visible after done: %v", revision, err)
		}
	}
	finalCompiled, _ := compiledPolicyForTest(t, fx, project.ID)
	if _, rule := findRepoRule(finalCompiled, "approve-release"); rule == nil || rule.Event != "pr.merged" || len(rule.Guards) != 1 || rule.Guards[0] != "locks_empty" {
		t.Fatalf("custom guard lost after revisions: %+v", rule)
	}
}

func TestInvalidMigrationConfigPRKeepsLegacyPolicyUntilCorrected(t *testing.T) {
	fx, owner, _, _, _, _, project, _, _ := workflowRepoFixture(t)
	ctx := context.Background()
	legacyYAML := legacyWorkflowYAMLForTest(t)
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(legacyYAML), "legacy-invalid-fixture")
	_, legacyBlob := compiledPolicyForTest(t, fx, project.ID)
	invalidYAML := strings.Replace(migratedWorkflowYAMLFromLegacy(t, legacyYAML), "    event: pr.merged\n", "    event: pr.unknown\n", 1)
	invalidPR := openConfigWorkflowPR(t, fx, owner, project, "cfg-invalid-migration", "cfg-invalid-migration-1", invalidYAML)
	if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, invalidPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve invalid config PR: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, invalidPR.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("invalid config PR release should complete with degraded policy: %v", err)
	}
	loaded, err := fx.service.GetProject(ctx, owner, project.Slug)
	if err != nil || !loaded.DegradedPolicy {
		t.Fatalf("project degraded after invalid migration = %+v err=%v", loaded, err)
	}
	_, activeBlob := compiledPolicyForTest(t, fx, project.ID)
	if activeBlob != legacyBlob {
		t.Fatal("invalid migration changed active compiled policy")
	}
	var failures int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'policy_compile_failed' AND scope_id = ?`, project.ID).Scan(&failures); err != nil || failures != 1 {
		t.Fatalf("policy_compile_failed count=%d err=%v, want 1", failures, err)
	}
	correctedYAML := migratedWorkflowYAMLFromLegacy(t, legacyYAML)
	fixedPR := openConfigWorkflowPR(t, fx, owner, project, "cfg-fixed-migration", "cfg-fixed-migration-1", correctedYAML)
	if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, fixedPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve fixed config PR: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, fixedPR.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release fixed config PR: %v", err)
	}
	loaded, err = fx.service.GetProject(ctx, owner, project.Slug)
	if err != nil || loaded.DegradedPolicy {
		t.Fatalf("project still degraded after fixed migration = %+v err=%v", loaded, err)
	}
	compiled, _ := compiledPolicyForTest(t, fx, project.ID)
	if _, rule := findRepoRule(compiled, "approve-release"); rule == nil || rule.Event != "pr.merged" {
		t.Fatalf("fixed migration did not apply pr.merged completion: %+v", rule)
	}
}
