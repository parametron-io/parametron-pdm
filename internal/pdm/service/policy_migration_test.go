package service_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func legacyWorkflowYAMLForTest(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("testdata/legacy-repo-lifecycle-85fe840.yaml")
	if err != nil {
		t.Fatalf("read legacy template fixture: %v", err)
	}
	return string(data)
}

func migratedWorkflowYAMLFromLegacy(t *testing.T, legacy, approvalTeam string, removeCIPassed bool) string {
	t.Helper()
	workflow := strings.Replace(legacy, "kind: RepoWorkflow\n", "kind: RepoWorkflow\napproval:\n  team: "+approvalTeam+"\n  needed: 1\n  ask_again: true\n", 1)
	workflow = strings.Replace(workflow, "  - name: approve-release\n    event: pr.approved\n", "  - name: approve-release\n    event: pr.merged\n", 1)
	if removeCIPassed {
		submitBefore := "  - name: submit-for-review\n    event: manual.transition\n    when:\n      field: status\n      equals: in-progress\n    guards:\n      - locks_empty\n      - ci_passed\n"
		submitAfter := "  - name: submit-for-review\n    event: manual.transition\n    when:\n      field: status\n      equals: in-progress\n    guards:\n      - locks_empty\n"
		if !strings.Contains(workflow, submitBefore) {
			t.Fatal("legacy workflow missing submit-for-review ci_passed guard")
		}
		workflow = strings.Replace(workflow, submitBefore, submitAfter, 1)
		approveBefore := "  - name: approve-release\n    event: pr.merged\n    when:\n      field: status\n      equals: in-review\n    guards:\n      - locks_empty\n      - ci_passed\n      - metadata_required\n"
		approveAfter := "  - name: approve-release\n    event: pr.merged\n    when:\n      field: status\n      equals: in-review\n    guards:\n      - locks_empty\n      - metadata_required\n"
		if !strings.Contains(workflow, approveBefore) {
			t.Fatal("legacy workflow missing approve-release ci_passed guard")
		}
		workflow = strings.Replace(workflow, approveBefore, approveAfter, 1)
	}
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
	fx, owner, alice, bob, carol, _, project, repo, commit := workflowRepoFixture(t)
	ctx := context.Background()
	legacyYAML := legacyWorkflowYAMLForTest(t)
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(legacyYAML), "legacy-policy-fixture")
	legacyCompiled, legacyBlob := compiledPolicyForTest(t, fx, project.ID)
	if legacyCompiled.Workflows.Approval != nil {
		t.Fatalf("legacy fixture should not have approval section: %+v", legacyCompiled.Workflows.Approval)
	}
	if _, rule := findRepoRule(legacyCompiled, "approve-release"); rule == nil || rule.Event != "pr.approved" ||
		len(rule.Guards) != 3 || rule.Guards[0] != "locks_empty" || rule.Guards[1] != "ci_passed" || rule.Guards[2] != "metadata_required" {
		t.Fatalf("unexpected legacy approve-release rule: %+v", rule)
	}
	if _, rule := findRepoRule(legacyCompiled, "submit-for-review"); rule == nil || len(rule.Guards) != 2 || rule.Guards[1] != "ci_passed" {
		t.Fatalf("unexpected legacy submit-for-review rule: %+v", rule)
	}
	if idx, _ := findRepoRule(legacyCompiled, "resubmit-for-review"); idx >= 0 {
		t.Fatal("legacy fixture should not contain resubmit-for-review")
	}
	configMainBefore := branchHead(t, fx, project.ConfigRepoID, "main")

	// Legacy ci_passed guard blocks in-review without a CI job.
	_, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-review"`)},
	}, apiMeta())
	if model.Code(err) != "workflow_guard_failed" {
		t.Fatalf("legacy transition without CI job code = %q, want workflow_guard_failed", model.Code(err))
	}
	var guardErr *model.Error
	if !errorsAs(err, &guardErr) || guardErr.Details["guard"] != "ci_passed" || guardErr.Details["rule"] != "submit-for-review" {
		t.Fatalf("legacy CI guard context = %+v", guardErr)
	}

	// Legacy behavior with a passed CI job: approval sets done/read-only and blocks merge.
	_ = passedJob(t, fx, owner, repo.ID, commit)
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
	if _, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); model.Code(err) != "repository_read_only" {
		t.Fatalf("stuck legacy merge code = %q, want repository_read_only", model.Code(err))
	}
	_, blobAfterApproval := compiledPolicyForTest(t, fx, project.ID)
	if blobAfterApproval != legacyBlob {
		t.Fatal("legacy approval silently rewrote compiled policy")
	}
	if got := branchHead(t, fx, project.ConfigRepoID, "main"); got != configMainBefore {
		t.Fatal("legacy approval changed config repository")
	}

	// Migration config PR: approval is required before policy changes.
	migratedYAML := migratedWorkflowYAMLFromLegacy(t, legacyYAML, "managers", true)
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
	if approveRule == nil || approveRule.Event != "pr.merged" || len(approveRule.Guards) != 2 ||
		approveRule.Guards[0] != "locks_empty" || approveRule.Guards[1] != "metadata_required" {
		t.Fatalf("migrated approve-release rule should keep metadata_required and drop ci_passed: %+v", approveRule)
	}
	if submitIdx, submitRule := findRepoRule(migratedCompiled, "submit-for-review"); submitRule == nil || submitIdx >= 0 && len(submitRule.Guards) != 1 || submitRule.Guards[0] != "locks_empty" {
		t.Fatalf("migrated submit-for-review rule should drop ci_passed: %+v", submitRule)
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

	// Fresh repository without any CI job completes an initial version and two
	// revision cycles after migration (ci_passed removed from both rules).
	noCIRepo, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "no-ci"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository no-ci: %v", err)
	}
	_ = seedRepoFile(t, fx, owner, noCIRepo.ID, "docs/seed.txt", "migration-no-ci-seed", []byte("seed\n"))
	setRepositoryWorkflowStatus(t, fx, owner, noCIRepo.ID, "in-review")
	mergeCycle := func(branch, key string) {
		t.Helper()
		pr := openFeaturePR(t, fx, owner, noCIRepo.ID, branch, key, fmt.Sprintf("docs/%s.txt", branch), []byte(branch+"\n"))
		if _, err := fx.service.AddPullRequestReview(ctx, carol, noCIRepo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
			t.Fatalf("%s approval: %v", branch, err)
		}
		merged, err := fx.service.ReleasePullRequest(ctx, owner, noCIRepo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
		if err != nil || merged.State != "released" {
			t.Fatalf("%s merge = %+v err=%v", branch, merged, err)
		}
		repoMeta, err := fx.service.GetRepositoryMetadata(ctx, owner, noCIRepo.ID)
		if err != nil || decodeMetadataString(t, repoMeta.Fields["status"]) != "done" {
			t.Fatalf("%s status = %+v err=%v, want done", branch, repoMeta, err)
		}
		if _, err := fx.service.GetRepository(ctx, bob, "work", "no-ci"); err != nil {
			t.Fatalf("%s product-team visible after done: %v", branch, err)
		}
	}
	mergeCycle("initial-v1", "initial-v1-1")
	for revision := 1; revision <= 2; revision++ {
		if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, noCIRepo.ID, service.UpdateRepositoryMetadataInput{
			Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-revision"`)},
		}, apiMeta()); err != nil {
			t.Fatalf("revision %d start-revision: %v", revision, err)
		}
		if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, noCIRepo.ID, service.UpdateRepositoryMetadataInput{
			Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-review"`)},
		}, apiMeta()); err != nil {
			t.Fatalf("revision %d resubmit-for-review: %v", revision, err)
		}
		if _, err := fx.service.GetRepository(ctx, bob, "work", "no-ci"); err != nil {
			t.Fatalf("revision %d product-team visibility: %v", revision, err)
		}
		mergeCycle(fmt.Sprintf("revision-%d", revision), fmt.Sprintf("revision-%d-1", revision))
	}
	var noCIJobs int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE repo_id = ?`, noCIRepo.ID).Scan(&noCIJobs); err != nil || noCIJobs != 0 {
		t.Fatalf("no-ci repo job count=%d err=%v, want 0", noCIJobs, err)
	}
	finalCompiled, _ := compiledPolicyForTest(t, fx, project.ID)
	if _, rule := findRepoRule(finalCompiled, "approve-release"); rule == nil || rule.Event != "pr.merged" || len(rule.Guards) != 2 || rule.Guards[1] != "metadata_required" {
		t.Fatalf("migrated approve-release rule changed after revisions: %+v", rule)
	}
}

func TestLegacyMigrationProjectWithoutManagersTeamUsesExistingTeam(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	carol := rbacUser(t, fx, "carol")
	ctx := context.Background()
	project := ownedProject(t, fx, owner, "nomanagers", "private")
	files, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	teams := string(files["rbac/teams.yaml"])
	managersBlock := "  - slug: managers\n    name: Managers\n    description: Reviewers and release approvers\n    role: manager"
	if !strings.Contains(teams, managersBlock) {
		t.Fatal("default teams.yaml missing managers team")
	}
	teams = strings.Replace(teams, managersBlock, "  - slug: reviewers\n    name: Reviewers\n    description: Reviewers and release approvers\n    role: manager", 1)
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "rbac/teams.yaml", []byte(teams), "replace-managers-with-reviewers")
	issuesPR := strings.ReplaceAll(string(files["workflows/issues-pr.yaml"]), "team: managers", "team: reviewers")
	if issuesPR == string(files["workflows/issues-pr.yaml"]) {
		t.Fatal("default issues-pr workflow missing managers reference")
	}
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/issues-pr.yaml", []byte(issuesPR), "replace-managers-issues-pr")
	notifications := strings.ReplaceAll(string(files["notifications/rules.yaml"]), "team: managers", "team: reviewers")
	if notifications == string(files["notifications/rules.yaml"]) {
		t.Fatal("default notification rules missing managers reference")
	}
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "notifications/rules.yaml", []byte(notifications), "replace-managers-notifications")
	legacyYAML := legacyWorkflowYAMLForTest(t)
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(legacyYAML), "nomanagers-legacy-policy")
	loadedHealthy, err := fx.service.GetProject(ctx, owner, project.Slug)
	if err != nil || loadedHealthy.DegradedPolicy {
		t.Fatalf("project without managers team fixture degraded: %+v err=%v", loadedHealthy, err)
	}
	assignTeamMembers(t, fx, owner, project.Slug, "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, project.Slug, "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	assignTeamMembers(t, fx, owner, project.Slug, "reviewers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}})
	_, legacyBlob := compiledPolicyForTest(t, fx, project.ID)

	// Blindly using managers fails policy validation (unknown_reference) and
	// keeps the legacy compiled policy active.
	naiveYAML := migratedWorkflowYAMLFromLegacy(t, legacyYAML, "managers", true)
	naivePR := openConfigWorkflowPR(t, fx, owner, project, "cfg-naive-managers", "cfg-naive-managers", naiveYAML)
	if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, naivePR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve naive migration PR: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, naivePR.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release naive migration PR with degraded compile: %v", err)
	}
	loaded, err := fx.service.GetProject(ctx, owner, project.Slug)
	if err != nil || !loaded.DegradedPolicy {
		t.Fatalf("project should be degraded after missing managers team: %+v err=%v", loaded, err)
	}
	_, activeBlob := compiledPolicyForTest(t, fx, project.ID)
	if activeBlob != legacyBlob {
		t.Fatal("naive missing-team migration changed active compiled policy")
	}
	var failureMeta string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'policy_compile_failed' AND scope_id = ? ORDER BY id DESC LIMIT 1`, project.ID).Scan(&failureMeta); err != nil {
		t.Fatalf("load policy_compile_failed audit: %v", err)
	}
	if !strings.Contains(failureMeta, `"code":"unknown_reference"`) {
		t.Fatalf("expected unknown_reference diagnostic, got %s", failureMeta)
	}

	// Corrected migration references the existing reviewers team.
	correctedYAML := migratedWorkflowYAMLFromLegacy(t, legacyYAML, "reviewers", true)
	fixedPR := openConfigWorkflowPR(t, fx, owner, project, "cfg-existing-reviewers", "cfg-existing-reviewers", correctedYAML)
	if _, err := fx.service.AddPullRequestReview(ctx, owner, project.ConfigRepoID, fixedPR.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("approve corrected migration PR: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, owner, project.ConfigRepoID, fixedPR.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("release corrected migration PR: %v", err)
	}
	loaded, err = fx.service.GetProject(ctx, owner, project.Slug)
	if err != nil || loaded.DegradedPolicy {
		t.Fatalf("project still degraded after existing-team migration: %+v err=%v", loaded, err)
	}
	compiled, _ := compiledPolicyForTest(t, fx, project.ID)
	if compiled.Workflows.Approval == nil || compiled.Workflows.Approval.Team != "reviewers" {
		t.Fatalf("migrated approval team = %+v, want reviewers", compiled.Workflows.Approval)
	}

	repo, err := fx.service.CreateRepository(ctx, owner, project.Slug, service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	_ = seedRepoFile(t, fx, owner, repo.ID, "docs/a.txt", "nomanagers-seed", []byte("seed\n"))
	setRepositoryWorkflowStatus(t, fx, owner, repo.ID, "in-review")
	pr := openFeaturePR(t, fx, owner, repo.ID, "reviewers-feature", "reviewers-feature", "docs/feature.txt", []byte("feature\n"))
	if _, err := fx.service.AddPullRequestReview(ctx, carol, repo.ID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("reviewers approval: %v", err)
	}
	released, err := fx.service.ReleasePullRequest(ctx, owner, repo.ID, pr.Number, service.ReleasePullRequestInput{}, apiMeta())
	if err != nil || released.State != "released" {
		t.Fatalf("migrated existing-team release = %+v err=%v", released, err)
	}
	meta, err := fx.service.GetRepositoryMetadata(ctx, owner, repo.ID)
	if err != nil || decodeMetadataString(t, meta.Fields["status"]) != "done" {
		t.Fatalf("status after migration existing-team merge = %+v err=%v, want done", meta, err)
	}
}

func TestInvalidMigrationConfigPRKeepsLegacyPolicyUntilCorrected(t *testing.T) {
	fx, owner, _, _, _, _, project, _, _ := workflowRepoFixture(t)
	ctx := context.Background()
	legacyYAML := legacyWorkflowYAMLForTest(t)
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(legacyYAML), "legacy-invalid-fixture")
	_, legacyBlob := compiledPolicyForTest(t, fx, project.ID)
	invalidYAML := strings.Replace(migratedWorkflowYAMLFromLegacy(t, legacyYAML, "managers", true), "    event: pr.merged\n", "    event: pr.unknown\n", 1)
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
	correctedYAML := migratedWorkflowYAMLFromLegacy(t, legacyYAML, "managers", true)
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
