package service_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func forkSourceFixture(t *testing.T) (fixture, model.User, model.Project, model.Repository, string) {
	t.Helper()
	fx := newFixture(t)
	ctx := context.Background()
	owner := rbacUser(t, fx, "owner")
	sourceProject := ownedProject(t, fx, owner, "library", "private")
	sourceRepo, err := fx.service.CreateRepository(ctx, owner, "library", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository source: %v", err)
	}
	commit := seedRepoFiles(t, fx, sourceRepo.ID, "fork-source-seed", map[string][]byte{
		"docs/a.txt":       []byte("base\n"),
		"prm.project.json": []byte(`{"version":"1.0"}`),
	})
	return fx, owner, sourceProject, sourceRepo, commit
}

func TestHardForkProvenanceIndependenceQuotaAndVisibility(t *testing.T) {
	fx, owner, sourceProject, sourceRepo, sourceCommit := forkSourceFixture(t)
	allowDirectDefaultBranchCheckinsForProject(t, fx.db, sourceProject.ID)
	ctx := context.Background()
	// Add durable artifact + record package context on source before fork.
	if _, err := fx.service.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "customer", Name: "Customer", Visibility: "public"}, apiMeta()); err != nil {
		t.Fatalf("CreateProject customer: %v", err)
	}
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "customer")
	sourceDir := gitstore.BarePath(fx.gitRoot, sourceRepo.ID)
	packageFixture := buildIngestPackage(t, fx, []byte("FORK-STEP\n"))
	job, token := pickRecordJob(t, fx, sourceRepo.ID, sourceCommit)
	if _, err := fx.service.CompleteRunnerJob(ctx, job.ID, token, service.JobCompletionInput{
		Status: "passed", ExitCode: 0, NormalizedRecord: json.RawMessage(packageFixture.manifest),
		Artifacts: []service.JobCompletionArtifact{{
			Name: "products/Box/Box.step", ContentType: "model/step",
			SizeBytes: int64(len(packageFixture.artifactContent)), SHA256: packageFixture.artifactSHA,
		}},
		RecordPackage: packageFixture.upload,
	}, apiMeta()); err != nil {
		t.Fatalf("source CompleteRunnerJob: %v", err)
	}

	// Target quota failure prevents creating fork repository/Git path.
	if _, err := fx.service.UpdateProjectStorageQuota(ctx, fx.user, "customer", int64Ptr(0), apiMeta()); err != nil {
		t.Fatalf("set customer quota: %v", err)
	}
	if _, err := fx.service.ForkRepository(ctx, owner, sourceRepo.ID, service.ForkRepositoryInput{
		Project: "customer", Slug: "part-x-fork", Visibility: "private",
	}, apiMeta()); model.Code(err) != "quota_exceeded" {
		t.Fatalf("over-quota fork code = %q err=%v", model.Code(err), err)
	}
	repos, err := fx.service.ListRepositories(ctx, owner, "customer")
	if err != nil {
		t.Fatalf("list target repos: %v", err)
	}
	for _, repo := range repos {
		if repo.Slug == "part-x-fork" {
			t.Fatalf("rejected fork repository was created: %+v", repo)
		}
	}
	if _, err := fx.service.UpdateProjectStorageQuota(ctx, fx.user, "customer", nil, apiMeta()); err != nil {
		t.Fatalf("unlimited customer quota: %v", err)
	}
	// Visibility rule: internal/public fork from private source rejected.
	if _, err := fx.service.ForkRepository(ctx, owner, sourceRepo.ID, service.ForkRepositoryInput{
		Project: "customer", Slug: "part-x-public", Visibility: "internal",
	}, apiMeta()); model.Code(err) != "fork_visibility_exceeds_source" {
		t.Fatalf("visibility fork code = %q err=%v", model.Code(err), err)
	}
	// Config repo fork prohibited.
	if _, err := fx.service.ForkRepository(ctx, owner, sourceProject.ConfigRepoID, service.ForkRepositoryInput{
		Project: "customer", Slug: "config-fork",
	}, apiMeta()); model.Code(err) != "config_repo_fork_prohibited" {
		t.Fatalf("config repo fork code = %q err=%v", model.Code(err), err)
	}
	// Non-admin target project actor forbidden (create second user and private target project).
	other := rbacUser(t, fx, "other")
	ownedProject(t, fx, other, "other-project", "private")
	if _, err := fx.service.ForkRepository(ctx, owner, sourceRepo.ID, service.ForkRepositoryInput{
		Project: "other-project", Slug: "part-x-fork",
	}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("non-admin target fork code = %q err=%v", model.Code(err), err)
	}

	forked, err := fx.service.ForkRepository(ctx, owner, sourceRepo.ID, service.ForkRepositoryInput{
		Project: "customer", Slug: "part-x-fork",
	}, apiMeta())
	if err != nil {
		t.Fatalf("ForkRepository: %v", err)
	}
	if forked.ProjectID == sourceRepo.ProjectID || forked.ForkedFromRepoID == nil || *forked.ForkedFromRepoID != sourceRepo.ID ||
		forked.ForkedFromLabel != "library/part-x" || forked.ForkedFromSHA != sourceCommit ||
		forked.Visibility != model.VisibilityPrivate || forked.DefaultBranch != "main" {
		t.Fatalf("unexpected fork repository: %+v", forked)
	}
	forkDir := gitstore.BarePath(fx.gitRoot, forked.ID)
	tagCommit, tagExists, err := gitstore.ResolveTag(ctx, forkDir, "forked-from/library/part-x")
	if err != nil || !tagExists || tagCommit != sourceCommit {
		t.Fatalf("fork provenance tag = %q exists=%v err=%v", tagCommit, tagExists, err)
	}
	// Fork copied bare Git branches and initial history.
	forkHead, exists, err := gitstore.Head(ctx, forkDir, "main")
	if err != nil || !exists || forkHead != sourceCommit {
		t.Fatalf("fork main head = %q exists=%v err=%v", forkHead, exists, err)
	}
	if _, statErr := os.Stat(sourceDir); statErr != nil {
		t.Fatalf("source bare repo missing: %v", statErr)
	}
	// Fork has independent durable lfs/artifact/record-package context.
	var forkedRecords, sourceRecords, forkedPackages int
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM normalized_records WHERE repo_id = ?`, forked.ID).Scan(&forkedRecords)
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM normalized_records WHERE repo_id = ?`, sourceRepo.ID).Scan(&sourceRecords)
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_packages WHERE repo_id = ?`, forked.ID).Scan(&forkedPackages)
	if sourceRecords == 0 || forkedRecords != sourceRecords || forkedPackages != 1 {
		t.Fatalf("forked record copy source=%d fork=%d packages=%d", sourceRecords, forkedRecords, forkedPackages)
	}
	forkedRecordList, err := fx.service.ListRecords(ctx, owner, forked.ID, store.RecordQueryFilter{Limit: 50})
	if err != nil || forkedRecordList.Total != sourceRecords {
		t.Fatalf("forked records query = %+v err=%v", forkedRecordList, err)
	}
	var forkedArtifacts, forkedLFS int
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifacts WHERE repo_id = ?`, forked.ID).Scan(&forkedArtifacts)
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM lfs_objects WHERE repo_id = ?`, forked.ID).Scan(&forkedLFS)
	if forkedArtifacts != 1 || forkedLFS == 0 {
		t.Fatalf("forked artifacts=%d lfs=%d", forkedArtifacts, forkedLFS)
	}
	// Independence: source advances, fork main stays at forked commit.
	_ = commitBranchFile(t, fx, owner, sourceRepo.ID, "main", "fork-source-after", "docs/source-only.txt", []byte("source only\n"), "add")
	sourceAdvanced := branchHead(t, fx, sourceRepo.ID, "main")
	forkAfter, _, _ := gitstore.Head(ctx, forkDir, "main")
	if sourceAdvanced == sourceCommit || forkAfter != sourceCommit {
		t.Fatalf("fork not independent: source=%q fork=%q", sourceAdvanced, forkAfter)
	}
	var auditMeta string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'repo.forked' AND scope_id = ?`, forked.ID).Scan(&auditMeta); err != nil {
		t.Fatalf("load repo.forked audit: %v", err)
	}
	if !strings.Contains(auditMeta, `"forkedFromLabel":"library/part-x"`) || !strings.Contains(auditMeta, `"provenanceTag":"forked-from/library/part-x"`) ||
		!strings.Contains(auditMeta, `"forkedFromSha":"`+sourceCommit+`"`) {
		t.Fatalf("unexpected fork audit: %s", auditMeta)
	}
	// Duplicate target slug rejected.
	if _, err := fx.service.ForkRepository(ctx, owner, sourceRepo.ID, service.ForkRepositoryInput{
		Project: "customer", Slug: "part-x-fork",
	}, apiMeta()); model.Code(err) != "repository_exists" {
		t.Fatalf("duplicate fork code = %q", model.Code(err))
	}
}

func TestForkSyncPreviewApplyIdempotenceRecordsAndConflictResolution(t *testing.T) {
	fx, owner, sourceProject, sourceRepo, sourceCommit := forkSourceFixture(t)
	allowDirectDefaultBranchCheckinsForProject(t, fx.db, sourceProject.ID)
	ctx := context.Background()
	initialPackage := buildIngestPackage(t, fx, []byte("INITIAL-STEP\n"))
	initialJob, initialToken := pickRecordJob(t, fx, sourceRepo.ID, sourceCommit)
	if _, err := fx.service.CompleteRunnerJob(ctx, initialJob.ID, initialToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0, NormalizedRecord: json.RawMessage(initialPackage.manifest),
		Artifacts: []service.JobCompletionArtifact{{
			Name: "products/Box/Box.step", ContentType: "model/step",
			SizeBytes: int64(len(initialPackage.artifactContent)), SHA256: initialPackage.artifactSHA,
		}},
		RecordPackage: initialPackage.upload,
	}, apiMeta()); err != nil {
		t.Fatalf("initial CompleteRunnerJob: %v", err)
	}
	if _, err := fx.service.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "customer", Name: "Customer"}, apiMeta()); err != nil {
		t.Fatalf("CreateProject customer: %v", err)
	}
	allowDirectDefaultBranchCheckinsForSlug(t, fx.db, "customer")
	forked, err := fx.service.ForkRepository(ctx, owner, sourceRepo.ID, service.ForkRepositoryInput{
		Project: "customer", Slug: "part-x-fork",
	}, apiMeta())
	if err != nil {
		t.Fatalf("ForkRepository: %v", err)
	}
	// Up-to-date preview/apply.
	upToDate, err := fx.service.PreviewRepoSync(ctx, owner, forked.ID, service.SyncPreviewInput{}, apiMeta())
	if err != nil || !upToDate.UpToDate || upToDate.SourceSHA != sourceCommit || upToDate.TargetSHA != sourceCommit {
		t.Fatalf("up-to-date preview = %+v err=%v", upToDate, err)
	}
	if _, err := fx.service.ApplyRepoSync(ctx, owner, forked.ID, service.SyncApplyInput{PlanID: upToDate.ID, Confirm: false}, apiMeta()); model.Code(err) != "sync_confirmation_required" {
		t.Fatalf("unconfirmed apply code = %q", model.Code(err))
	}
	if _, err := fx.service.ApplyRepoSync(ctx, owner, forked.ID, service.SyncApplyInput{PlanID: upToDate.ID, Confirm: true}, apiMeta()); model.Code(err) != "sync_up_to_date" {
		t.Fatalf("up-to-date apply code = %q", model.Code(err))
	}
	// Non-fork repo cannot preview sync.
	if _, err := fx.service.PreviewRepoSync(ctx, owner, sourceRepo.ID, service.SyncPreviewInput{}, apiMeta()); model.Code(err) != "not_a_fork" {
		t.Fatalf("non-fork preview code = %q", model.Code(err))
	}

	// Source advances with a file change and a record package for the new commit.
	sourceCommit2 := commitBranchFile(t, fx, owner, sourceRepo.ID, "main", "fork-source-change", "docs/upstream.txt", []byte("upstream\n"), "add")
	packageFixture := buildIngestPackage(t, fx, []byte("SYNC-STEP\n"))
	sourceJob, sourceToken := pickRecordJob(t, fx, sourceRepo.ID, sourceCommit2)
	if _, err := fx.service.CompleteRunnerJob(ctx, sourceJob.ID, sourceToken, service.JobCompletionInput{
		Status: "passed", ExitCode: 0, NormalizedRecord: json.RawMessage(packageFixture.manifest),
		Artifacts: []service.JobCompletionArtifact{{
			Name: "products/Box/Box.step", ContentType: "model/step",
			SizeBytes: int64(len(packageFixture.artifactContent)), SHA256: packageFixture.artifactSHA,
		}},
		RecordPackage: packageFixture.upload,
	}, apiMeta()); err != nil {
		t.Fatalf("source CompleteRunnerJob 2: %v", err)
	}
	// Fork independently advances its main branch too (disjoint file).
	forkHeadBeforeSync := branchHead(t, fx, forked.ID, "main")
	_ = commitBranchFile(t, fx, owner, forked.ID, "main", "fork-local-change", "docs/fork-local.txt", []byte("fork local\n"), "add")
	forkHeadBeforeSync = branchHead(t, fx, forked.ID, "main")

	plan, err := fx.service.PreviewRepoSync(ctx, owner, forked.ID, service.SyncPreviewInput{}, apiMeta())
	if err != nil {
		t.Fatalf("PreviewRepoSync: %v", err)
	}
	if plan.Status != "previewed" || plan.BaseSHA != sourceCommit || plan.SourceSHA != sourceCommit2 ||
		plan.TargetSHA != forkHeadBeforeSync || len(plan.Commits) == 0 || len(plan.ChangedFiles) != 1 ||
		plan.ChangedFiles[0].Path != "docs/upstream.txt" || plan.ChangedFiles[0].Action != "add" ||
		len(plan.Conflicts) != 0 || len(plan.RecordPackages) != 1 || plan.PlanHash == "" {
		t.Fatalf("unexpected sync plan: %+v", plan)
	}
	if plan.RecordPackages[0].CommitSHA != sourceCommit2 || plan.RecordPackages[0].RecordCount != 6 {
		t.Fatalf("sync plan record package refs = %+v", plan.RecordPackages)
	}
	// Stage-2 apply requires explicit confirmation.
	if _, err := fx.service.ApplyRepoSync(ctx, owner, forked.ID, service.SyncApplyInput{PlanID: plan.ID, Confirm: false}, apiMeta()); model.Code(err) != "sync_confirmation_required" {
		t.Fatalf("apply unconfirmed code = %q", model.Code(err))
	}
	result, err := fx.service.ApplyRepoSync(ctx, owner, forked.ID, service.SyncApplyInput{PlanID: plan.ID, Confirm: true}, apiMeta())
	if err != nil {
		t.Fatalf("ApplyRepoSync: %v", err)
	}
	if result.Plan.Status != "applied" || result.Plan.ResultBranch == "" || result.Plan.ResultCommitSHA == "" ||
		result.Plan.SnapshotRef == "" || result.Plan.ResultPRNumber == nil ||
		result.PullRequest.SourceBranch != result.Plan.ResultBranch || result.PullRequest.TargetBranch != "main" ||
		result.PullRequest.State != "open" {
		t.Fatalf("sync apply result = %+v", result)
	}
	var syncMark int64
	if err := fx.db.QueryRowContext(ctx, `SELECT size_measure_mark FROM repositories WHERE id = ?`, forked.ID).Scan(&syncMark); err != nil || syncMark == 0 {
		t.Fatalf("fork measurement mark after sync = %d err=%v, want > 0", syncMark, err)
	}
	// Fork default branch unchanged until PR release; sync branch and snapshot exist.
	forkDir := gitstore.BarePath(fx.gitRoot, forked.ID)
	currentForkHead, _, _ := gitstore.Head(ctx, forkDir, "main")
	if currentForkHead != forkHeadBeforeSync {
		t.Fatalf("sync mutated fork main directly: %q want %q", currentForkHead, forkHeadBeforeSync)
	}
	syncHead, syncExists, err := gitstore.Head(ctx, forkDir, result.Plan.ResultBranch)
	if err != nil || !syncExists || syncHead != result.Plan.ResultCommitSHA {
		t.Fatalf("sync branch head = %q exists=%v err=%v", syncHead, syncExists, err)
	}
	snapshotCommit, snapshotExists, err := gitstore.ResolveTag(ctx, forkDir, result.Plan.SnapshotRef)
	if err != nil || !snapshotExists || snapshotCommit != forkHeadBeforeSync {
		t.Fatalf("snapshot tag = %q exists=%v err=%v", snapshotCommit, snapshotExists, err)
	}
	// Record/artifact associations copied for the synced source commit.
	var forkRecords, forkPackages, forkArtifacts int
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM normalized_records WHERE repo_id = ?`, forked.ID).Scan(&forkRecords)
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM record_packages WHERE repo_id = ?`, forked.ID).Scan(&forkPackages)
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifacts WHERE repo_id = ?`, forked.ID).Scan(&forkArtifacts)
	if forkRecords != 12 || forkPackages != 2 || forkArtifacts != 2 {
		t.Fatalf("fork copied record context records=%d packages=%d artifacts=%d", forkRecords, forkPackages, forkArtifacts)
	}
	var auditMeta string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'repo.synced' AND scope_id = ? ORDER BY id DESC LIMIT 1`, forked.ID).Scan(&auditMeta); err != nil {
		t.Fatalf("load repo.synced audit: %v", err)
	}
	if !strings.Contains(auditMeta, `"syncBranch":"`+result.Plan.ResultBranch+`"`) || !strings.Contains(auditMeta, `"pullRequestNumber":1`) ||
		!strings.Contains(auditMeta, `"snapshotRef":"`+result.Plan.SnapshotRef+`"`) {
		t.Fatalf("unexpected repo.synced audit: %s", auditMeta)
	}
	// Idempotent replay returns the same applied plan/PR without duplicate branch/audit.
	replay, err := fx.service.ApplyRepoSync(ctx, owner, forked.ID, service.SyncApplyInput{PlanID: plan.ID, Confirm: true}, apiMeta())
	if err != nil || replay.Plan.ResultPRNumber == nil || *replay.Plan.ResultPRNumber != *result.Plan.ResultPRNumber ||
		replay.PullRequest.Number != result.PullRequest.Number {
		t.Fatalf("idempotent sync replay = %+v err=%v", replay, err)
	}
	var syncedAuditCount int
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.synced' AND scope_id = ?`, forked.ID).Scan(&syncedAuditCount)
	if syncedAuditCount != 1 {
		t.Fatalf("repo.synced audit count = %d, want 1", syncedAuditCount)
	}
	// Stale plan: preview, advance fork target, apply -> sync_plan_stale; plan marked stale.
	sourceCommit3 := commitBranchFile(t, fx, owner, sourceRepo.ID, "main", "fork-source-change-3", "docs/upstream2.txt", []byte("upstream2\n"), "add")
	_ = sourceCommit3
	stalePlan, err := fx.service.PreviewRepoSync(ctx, owner, forked.ID, service.SyncPreviewInput{}, apiMeta())
	if err != nil {
		t.Fatalf("preview stale scenario: %v", err)
	}
	_ = commitBranchFile(t, fx, owner, forked.ID, "main", "fork-local-stale", "docs/fork-local2.txt", []byte("fork2\n"), "add")
	if _, err := fx.service.ApplyRepoSync(ctx, owner, forked.ID, service.SyncApplyInput{PlanID: stalePlan.ID, Confirm: true}, apiMeta()); model.Code(err) != "sync_plan_stale" {
		t.Fatalf("stale apply code = %q err=%v", model.Code(err), err)
	}
	staleLoaded, err := fx.service.GetRepoSyncPlan(ctx, owner, forked.ID, stalePlan.ID)
	if err != nil || staleLoaded.Status != "stale" {
		t.Fatalf("stale plan = %+v err=%v", staleLoaded, err)
	}

	// Conflict scenario: both source and fork modify the same text line.
	conflictBase, err := fx.service.PreviewRepoSync(ctx, owner, forked.ID, service.SyncPreviewInput{}, apiMeta())
	if err != nil {
		t.Fatalf("preview conflict base: %v", err)
	}
	// Use current fork main as target; source adds a commit modifying docs/a.txt while fork also modifies it.
	// Sync the pending plan first would open another PR; instead create a fresh fork for a clean conflict test.
	conflictFork, err := fx.service.ForkRepository(ctx, owner, sourceRepo.ID, service.ForkRepositoryInput{Project: "customer", Slug: "conflict-fork"}, apiMeta())
	if err != nil {
		t.Fatalf("fork conflict repo: %v", err)
	}
	sourceConflictSHA := commitBranchFile(t, fx, owner, sourceRepo.ID, "main", "conflict-source", "docs/a.txt", []byte("source-conflict\n"), "modify")
	_ = conflictBase
	_ = commitBranchFile(t, fx, owner, conflictFork.ID, "main", "conflict-fork", "docs/a.txt", []byte("fork-conflict\n"), "modify")
	conflictPlan, err := fx.service.PreviewRepoSync(ctx, owner, conflictFork.ID, service.SyncPreviewInput{}, apiMeta())
	if err != nil {
		t.Fatalf("preview conflict: %v", err)
	}
	if len(conflictPlan.Conflicts) == 0 || conflictPlan.SourceSHA != sourceConflictSHA {
		t.Fatalf("conflict plan = %+v", conflictPlan)
	}
	if _, err := fx.service.ApplyRepoSync(ctx, owner, conflictFork.ID, service.SyncApplyInput{PlanID: conflictPlan.ID, Confirm: true}, apiMeta()); model.Code(err) != "sync_conflict" {
		t.Fatalf("conflict apply code = %q err=%v", model.Code(err), err)
	}
	var conflictAudit int
	_ = fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.sync_conflict' AND scope_id = ?`, conflictFork.ID).Scan(&conflictAudit)
	if conflictAudit != 1 {
		t.Fatalf("sync conflict audit count = %d, want 1", conflictAudit)
	}
	resolved, err := fx.service.ApplyRepoSync(ctx, owner, conflictFork.ID, service.SyncApplyInput{
		PlanID: conflictPlan.ID, Confirm: true, Resolution: "source",
	}, apiMeta())
	if err != nil || resolved.Plan.Status != "applied" || resolved.Plan.Resolution != "source" {
		t.Fatalf("conflict resolved apply = %+v err=%v", resolved, err)
	}
	// Preview/apply permissions: non-write member forbidden.
	mechanical := rbacUser(t, fx, "mechanical-user")
	assignTeamMembers(t, fx, owner, "customer", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{mechanical.ID}})
	if _, err := fx.service.PreviewRepoSync(ctx, mechanical, forked.ID, service.SyncPreviewInput{}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("mechanical preview code = %q, want forbidden", model.Code(err))
	}
	_ = time.Now
}
