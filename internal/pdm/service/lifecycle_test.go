package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func countAuditAction(t *testing.T, fx fixture, action string) int {
	t.Helper()
	var count int
	if err := fx.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(&count); err != nil {
		t.Fatalf("count audit %s: %v", action, err)
	}
	return count
}

func TestProjectRepositoryUpdateRenameDisplayAndVisibility(t *testing.T) {
	fx, owner, alice, bob, dave, repo := workItemFixture(t)
	ctx := context.Background()

	// Project display/rename updates with audit and RBAC.
	updated, err := fx.service.UpdateProject(ctx, owner, "work", service.UpdateProjectInput{
		Name: strPtr("Work Renamed"), Description: strPtr("  lifecycle description  "),
	}, apiMeta())
	if err != nil || updated.Name != "Work Renamed" || updated.Description != "lifecycle description" {
		t.Fatalf("UpdateProject display = %+v err=%v", updated, err)
	}
	if countAuditAction(t, fx, "project.updated") != 1 {
		t.Fatal("project.updated audit missing")
	}
	if _, err := fx.service.UpdateProject(ctx, owner, "work", service.UpdateProjectInput{Slug: strPtr("work-renamed")}, apiMeta()); err != nil {
		t.Fatalf("rename project: %v", err)
	}
	if _, err := fx.service.GetProject(ctx, owner, "work"); model.Code(err) != "not_found" {
		t.Fatalf("old project slug code = %q", model.Code(err))
	}
	renamed, err := fx.service.GetProject(ctx, owner, "work-renamed")
	if err != nil || renamed.Slug != "work-renamed" || renamed.Name != "Work Renamed" {
		t.Fatalf("renamed project = %+v err=%v", renamed, err)
	}
	if countAuditAction(t, fx, "project.updated") != 2 {
		t.Fatal("project slug rename audit missing")
	}
	for _, actor := range []model.User{alice, bob, dave} {
		if _, err := fx.service.UpdateProject(ctx, actor, "work-renamed", service.UpdateProjectInput{Name: strPtr("nope")}, apiMeta()); model.Code(err) != "forbidden" {
			t.Fatalf("%s update project code = %q", actor.Username, model.Code(err))
		}
	}
	if _, err := fx.service.UpdateProject(ctx, owner, "work-renamed", service.UpdateProjectInput{}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("empty update project code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateProject(ctx, owner, "work-renamed", service.UpdateProjectInput{Slug: strPtr("Bad Slug")}, apiMeta()); model.Code(err) != "invalid_slug" {
		t.Fatalf("bad project slug code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateProject(ctx, owner, "work-renamed", service.UpdateProjectInput{Name: strPtr("  ")}, apiMeta()); model.Code(err) != "invalid_name" {
		t.Fatalf("bad project name code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateProject(ctx, owner, "work-renamed", service.UpdateProjectInput{Visibility: strPtr("secret")}, apiMeta()); model.Code(err) != "invalid_visibility" {
		t.Fatalf("bad project visibility code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateProject(ctx, owner, "work-renamed", service.UpdateProjectInput{Description: strPtr(strings.Repeat("x", 2100))}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("long description code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "other-project", Name: "Other"}, apiMeta()); err != nil {
		t.Fatalf("create other project: %v", err)
	}
	if _, err := fx.service.UpdateProject(ctx, owner, "work-renamed", service.UpdateProjectInput{Slug: strPtr("other-project")}, apiMeta()); model.Code(err) != "project_exists" {
		t.Fatalf("duplicate project slug code = %q", model.Code(err))
	}

	// Project visibility narrowing refuses when repositories are broader; enforced deterministically.
	publicProject, err := fx.service.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "public-proj", Name: "Public", Visibility: "public"}, apiMeta())
	if err != nil {
		t.Fatalf("create public project: %v", err)
	}
	publicRepo, err := fx.service.CreateRepository(ctx, owner, publicProject.Slug, service.CreateRepositoryInput{Slug: "public-repo", Visibility: "public"}, apiMeta())
	if err != nil {
		t.Fatalf("create public repo: %v", err)
	}
	if _, err := fx.service.UpdateProject(ctx, owner, publicProject.Slug, service.UpdateProjectInput{Visibility: strPtr("private")}, apiMeta()); model.Code(err) != "visibility_exceeds_project" {
		t.Fatalf("project visibility narrowing code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateRepository(ctx, owner, publicProject.Slug, publicRepo.Slug, service.UpdateRepositoryInput{Visibility: strPtr("private")}, apiMeta()); err != nil {
		t.Fatalf("narrow repo visibility: %v", err)
	}
	if _, err := fx.service.UpdateProject(ctx, owner, publicProject.Slug, service.UpdateProjectInput{Visibility: strPtr("private")}, apiMeta()); err != nil {
		t.Fatalf("narrow project visibility after repos: %v", err)
	}

	// Repository display/rename/visibility updates, config protection, RBAC.
	repoUpdatedBefore := countAuditAction(t, fx, "repo.updated")
	updatedRepo, err := fx.service.UpdateRepository(ctx, owner, "work-renamed", repo.Slug, service.UpdateRepositoryInput{
		Name: strPtr("Part Display"), Description: strPtr("  repo description "),
	}, apiMeta())
	if err != nil || updatedRepo.Name != "Part Display" || updatedRepo.Description != "repo description" {
		t.Fatalf("UpdateRepository display = %+v err=%v", updatedRepo, err)
	}
	if countAuditAction(t, fx, "repo.updated") != repoUpdatedBefore+1 {
		t.Fatalf("repo.updated audit count=%d want=%d", countAuditAction(t, fx, "repo.updated"), repoUpdatedBefore+1)
	}
	if _, err := fx.service.UpdateRepository(ctx, owner, "work-renamed", repo.Slug, service.UpdateRepositoryInput{Slug: strPtr("part-renamed"), Visibility: strPtr("private")}, apiMeta()); err != nil {
		t.Fatalf("rename repository: %v", err)
	}
	if _, err := fx.service.GetRepository(ctx, owner, "work-renamed", repo.Slug); model.Code(err) != "not_found" {
		t.Fatalf("old repo slug code = %q", model.Code(err))
	}
	renamedRepo, err := fx.service.GetRepository(ctx, owner, "work-renamed", "part-renamed")
	if err != nil || renamedRepo.Slug != "part-renamed" || renamedRepo.ID != repo.ID {
		t.Fatalf("renamed repo = %+v err=%v", renamedRepo, err)
	}
	if _, err := fx.service.CreateRepository(ctx, owner, "work-renamed", service.CreateRepositoryInput{Slug: "part-two"}, apiMeta()); err != nil {
		t.Fatalf("create second repo: %v", err)
	}
	if _, err := fx.service.UpdateRepository(ctx, owner, "work-renamed", "part-renamed", service.UpdateRepositoryInput{Slug: strPtr("part-two")}, apiMeta()); model.Code(err) != "repository_exists" {
		t.Fatalf("duplicate repo slug code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateRepository(ctx, owner, "work-renamed", "part-renamed", service.UpdateRepositoryInput{Visibility: strPtr("internal")}, apiMeta()); model.Code(err) != "visibility_exceeds_project" {
		t.Fatalf("repo visibility ceiling code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateRepository(ctx, owner, "work-renamed", "part-renamed", service.UpdateRepositoryInput{}, apiMeta()); model.Code(err) != "invalid_request" {
		t.Fatalf("empty repo update code = %q", model.Code(err))
	}
	for _, actor := range []model.User{alice, bob, dave} {
		if _, err := fx.service.UpdateRepository(ctx, actor, "work-renamed", "part-renamed", service.UpdateRepositoryInput{Name: strPtr("nope")}, apiMeta()); model.Code(err) != "forbidden" {
			t.Fatalf("%s update repo code = %q", actor.Username, model.Code(err))
		}
	}
	configRepo, err := fx.store.GetRepositoryBySlug(ctx, "work-renamed", model.ConfigRepoSlug)
	if err != nil {
		t.Fatalf("load config repo: %v", err)
	}
	if _, err := fx.service.UpdateRepository(ctx, owner, "work-renamed", configRepo.Slug, service.UpdateRepositoryInput{Slug: strPtr("config-renamed")}, apiMeta()); model.Code(err) != "config_repo_protected" {
		t.Fatalf("config repo slug update code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateRepository(ctx, owner, "work-renamed", configRepo.Slug, service.UpdateRepositoryInput{Name: strPtr("Config Renamed")}, apiMeta()); model.Code(err) != "config_repo_protected" {
		t.Fatalf("config repo name update code = %q", model.Code(err))
	}
}

func TestRepositoryAndProjectArchiveReadOnlyVisibilityAndUnarchive(t *testing.T) {
	fx, owner, alice, bob, dave, repo := workItemFixture(t)
	ctx := context.Background()
	_ = checkinBrowseFiles(t, fx, alice, repo.ID, "", "life-seed", map[string][]byte{"docs/a.txt": []byte("alpha\n")}, nil)

	// Archive repository: read-only, hidden from default collections, visible with include_archived.
	archived, err := fx.service.ArchiveRepository(ctx, owner, "work", repo.Slug, apiMeta())
	if err != nil || archived.ArchivedAt == nil {
		t.Fatalf("ArchiveRepository = %+v err=%v", archived, err)
	}
	if countAuditAction(t, fx, "repo.archived") != 1 {
		t.Fatal("repo.archived audit missing")
	}
	again, err := fx.service.ArchiveRepository(ctx, owner, "work", repo.Slug, apiMeta())
	if err != nil || again.ArchivedAt == nil || countAuditAction(t, fx, "repo.archived") != 1 {
		t.Fatalf("idempotent archive = %+v err=%v audit=%d", again, err, countAuditAction(t, fx, "repo.archived"))
	}
	list, err := fx.service.ListRepositories(ctx, owner, "work")
	if err != nil {
		t.Fatalf("ListRepositories active: %v", err)
	}
	for _, candidate := range list {
		if candidate.ID == repo.ID {
			t.Fatalf("archived repo leaked into default list: %+v", list)
		}
	}
	withArchived, err := fx.service.ListRepositoriesWithOptions(ctx, owner, "work", true)
	if err != nil {
		t.Fatalf("ListRepositories include archived: %v", err)
	}
	found := false
	for _, candidate := range withArchived {
		if candidate.ID == repo.ID && candidate.ArchivedAt != nil {
			found = true
		}
	}
	if !found {
		t.Fatalf("archived repo missing from include_archived list: %+v", withArchived)
	}
	if got, err := fx.service.GetRepository(ctx, bob, "work", repo.Slug); err != nil || got.ArchivedAt == nil {
		t.Fatalf("read archived repo = %+v err=%v", got, err)
	}
	if _, err := fx.service.ListRepositoryTree(ctx, bob, repo.ID, service.RepoTreeQuery{}); err != nil {
		t.Fatalf("read archived repo tree: %v", err)
	}
	if _, err := fx.service.ListRepositoryTree(ctx, dave, repo.ID, service.RepoTreeQuery{}); model.Code(err) != "forbidden" {
		t.Fatalf("outsider archived repo code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateIssue(ctx, alice, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "blocked"}, apiMeta()); model.Code(err) != "repository_archived" {
		t.Fatalf("archived create issue code = %q", model.Code(err))
	}
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta()); model.Code(err) != "repository_archived" {
		t.Fatalf("archived checkout code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateBranch(ctx, owner, repo.ID, service.CreateBranchInput{Name: "feature-x", StartPoint: "main"}, apiMeta()); model.Code(err) != "repository_archived" {
		t.Fatalf("archived create branch code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{}, apiMeta()); model.Code(err) != "repository_archived" {
		t.Fatalf("archived create job code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateRepositoryMetadata(ctx, owner, repo.ID, service.UpdateRepositoryMetadataInput{
		Fields: map[string]json.RawMessage{"status": json.RawMessage(`"in-progress"`)},
	}, apiMeta()); err == nil {
		t.Fatal("archived metadata update unexpectedly succeeded")
	}
	if _, err := fx.service.CreateWorkItemAttachmentUploadTarget(ctx, alice, repo.ID, 1, service.AddWorkItemAttachmentInput{
		Path: "docs/a.txt", ContentType: "text/plain", SHA256: browseDigest([]byte("aria")), SizeBytes: 4,
	}); err == nil {
		t.Fatal("archived attachment upload target unexpectedly succeeded")
	}
	configRepo, err := fx.store.GetRepositoryBySlug(ctx, "work", model.ConfigRepoSlug)
	if err != nil {
		t.Fatalf("load config repo: %v", err)
	}
	if _, err := fx.service.ArchiveRepository(ctx, owner, "work", configRepo.Slug, apiMeta()); model.Code(err) != "config_repo_protected" {
		t.Fatalf("archive config repo code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateRepository(ctx, owner, "work", repo.Slug, service.UpdateRepositoryInput{Name: strPtr("blocked")}, apiMeta()); model.Code(err) != "repository_archived" {
		t.Fatalf("update archived repo code = %q", model.Code(err))
	}
	unarchived, err := fx.service.UnarchiveRepository(ctx, owner, "work", repo.Slug, apiMeta())
	if err != nil || unarchived.ArchivedAt != nil || countAuditAction(t, fx, "repo.unarchived") != 1 {
		t.Fatalf("UnarchiveRepository = %+v err=%v", unarchived, err)
	}
	if _, err := fx.service.CreateIssue(ctx, alice, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "works"}, apiMeta()); err != nil {
		t.Fatalf("create issue after unarchive: %v", err)
	}

	// Archive project: all repositories effectively read-only, hidden from lists, unarchive restores.
	archivedProject, err := fx.service.ArchiveProject(ctx, owner, "work", apiMeta())
	if err != nil || archivedProject.ArchivedAt == nil || countAuditAction(t, fx, "project.archived") != 1 {
		t.Fatalf("ArchiveProject = %+v err=%v", archivedProject, err)
	}
	againProject, err := fx.service.ArchiveProject(ctx, owner, "work", apiMeta())
	if err != nil || countAuditAction(t, fx, "project.archived") != 1 {
		t.Fatalf("idempotent project archive = %+v err=%v audit=%d", againProject, err, countAuditAction(t, fx, "project.archived"))
	}
	projects, err := fx.service.ListProjects(ctx, owner)
	if err != nil {
		t.Fatalf("ListProjects: %v", err)
	}
	for _, candidate := range projects {
		if candidate.ID == archivedProject.ID {
			t.Fatalf("archived project leaked default list: %+v", projects)
		}
	}
	projectsWithArchived, err := fx.service.ListProjectsWithOptions(ctx, owner, true)
	if err != nil {
		t.Fatalf("ListProjectsWithOptions: %v", err)
	}
	foundProject := false
	for _, candidate := range projectsWithArchived {
		if candidate.ID == archivedProject.ID && candidate.ArchivedAt != nil {
			foundProject = true
		}
	}
	if !foundProject {
		t.Fatalf("archived project missing include list: %+v", projectsWithArchived)
	}
	if _, err := fx.service.ListRepositories(ctx, owner, "work"); err != nil {
		t.Fatalf("project archived ListRepositories: %v", err)
	}
	reposDefault, _ := fx.service.ListRepositories(ctx, owner, "work")
	for _, candidate := range reposDefault {
		if !candidate.IsConfigRepo {
			t.Fatalf("archived project repo leaked default list: %+v", reposDefault)
		}
	}
	if _, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "new-repo"}, apiMeta()); model.Code(err) != "project_archived" {
		t.Fatalf("archived project create repo code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateProject(ctx, owner, "work", service.UpdateProjectInput{Name: strPtr("blocked")}, apiMeta()); model.Code(err) != "project_archived" {
		t.Fatalf("archived project update code = %q", model.Code(err))
	}
	if _, err := fx.service.UpdateRepository(ctx, owner, "work", repo.Slug, service.UpdateRepositoryInput{Name: strPtr("blocked")}, apiMeta()); model.Code(err) != "project_archived" {
		t.Fatalf("archived project repo update code = %q", model.Code(err))
	}
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta()); model.Code(err) != "project_archived" {
		t.Fatalf("archived project checkout code = %q", model.Code(err))
	}
	if _, err := fx.service.CreateIssue(ctx, alice, repo.ID, service.CreateIssueInput{IssueType: "defect", Title: "blocked"}, apiMeta()); model.Code(err) != "project_archived" {
		t.Fatalf("archived project create issue code = %q", model.Code(err))
	}
	if _, err := fx.service.ArchiveRepository(ctx, owner, "work", repo.Slug, apiMeta()); model.Code(err) != "project_archived" {
		t.Fatalf("archive repo in archived project code = %q", model.Code(err))
	}
	if _, err := fx.service.ListRepositoryTree(ctx, alice, repo.ID, service.RepoTreeQuery{}); err != nil {
		t.Fatalf("read tree in archived project should remain readable: %v", err)
	}
	restored, err := fx.service.UnarchiveProject(ctx, owner, "work", apiMeta())
	if err != nil || restored.ArchivedAt != nil || countAuditAction(t, fx, "project.unarchived") != 1 {
		t.Fatalf("UnarchiveProject = %+v err=%v", restored, err)
	}
	if _, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "new-repo"}, apiMeta()); err != nil {
		t.Fatalf("create repo after unarchive project: %v", err)
	}
	if _, err := fx.service.UpdateProject(ctx, owner, "work", service.UpdateProjectInput{Name: strPtr("Restored")}, apiMeta()); err != nil {
		t.Fatalf("update after unarchive project: %v", err)
	}
}

func TestRepositoryDeleteLifecycleChecksForceForkProvenanceAndRetention(t *testing.T) {
	fx, owner, alice, bob, dave, repo := workItemFixture(t)
	ctx := context.Background()
	content := []byte("delete lifecycle content\n")
	commit := checkinBrowseFiles(t, fx, alice, repo.ID, "", "delete-seed", map[string][]byte{"docs/a.txt": content}, nil).CommitSHA

	if _, err := fx.service.DeleteRepository(ctx, owner, "work", repo.Slug, service.LifecycleDeleteInput{}, apiMeta()); model.Code(err) != "confirmation_required" {
		t.Fatalf("missing confirmation code = %q", model.Code(err))
	}
	for _, actor := range []model.User{alice, bob, dave} {
		if _, err := fx.service.DeleteRepository(ctx, actor, "work", repo.Slug, service.LifecycleDeleteInput{Confirm: true}, apiMeta()); model.Code(err) != "forbidden" {
			t.Fatalf("%s delete repo code = %q", actor.Username, model.Code(err))
		}
	}
	configRepo, err := fx.store.GetRepositoryBySlug(ctx, "work", model.ConfigRepoSlug)
	if err != nil {
		t.Fatalf("load config repo: %v", err)
	}
	if _, err := fx.service.DeleteRepository(ctx, owner, "work", configRepo.Slug, service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta()); model.Code(err) != "config_repo_protected" {
		t.Fatalf("delete config repo code = %q", model.Code(err))
	}
	// Active lock blocks deletion even with force; release clears it.
	lockCheckout, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
	if err != nil {
		t.Fatalf("checkout lock: %v", err)
	}
	if _, err := fx.service.DeleteRepository(ctx, owner, "work", repo.Slug, service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta()); model.Code(err) != "repository_has_active_locks" {
		t.Fatalf("active lock delete code = %q", model.Code(err))
	}
	if _, err := fx.service.ReleaseLockGroup(ctx, alice, repo.ID, lockCheckout.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("release lock: %v", err)
	}
	// Active job blocks deletion; cancellation clears it.
	job, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{
		CommitSHA: commit, RequiredEngineVersion: "dev", RequiredAdapters: []string{"freecad"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	if _, err := fx.service.DeleteRepository(ctx, owner, "work", repo.Slug, service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta()); model.Code(err) != "repository_has_active_jobs" {
		t.Fatalf("active job delete code = %q", model.Code(err))
	}
	if _, err := fx.service.CancelJob(ctx, owner, job.ID, "lifecycle test", apiMeta()); err != nil {
		t.Fatalf("CancelJob: %v", err)
	}
	// Open PR blocks deletion; closing clears it.
	pr, err := fx.store.CreateWorkItem(ctx, store.CreateWorkItemParams{
		RepoID: repo.ID, Kind: "pr", Title: "Open PR", State: "open", AuthorID: alice.ID,
		SourceBranch: "feature-pr", TargetBranch: "main", Origin: audit.OriginAPI, Now: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("create open PR: %v", err)
	}
	if _, err := fx.service.DeleteRepository(ctx, owner, "work", repo.Slug, service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta()); model.Code(err) != "repository_has_open_pull_requests" {
		t.Fatalf("open PR delete code = %q", model.Code(err))
	}
	if _, err := fx.db.ExecContext(ctx, `UPDATE work_items SET state = 'closed' WHERE id = ?`, pr.ID); err != nil {
		t.Fatalf("close PR: %v", err)
	}

	// Fork + sync plan provenance require force and survive source deletion.
	if _, err := fx.service.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "fork-target", Name: "Fork Target"}, apiMeta()); err != nil {
		t.Fatalf("create fork target project: %v", err)
	}
	fork, err := fx.service.ForkRepository(ctx, owner, repo.ID, service.ForkRepositoryInput{Project: "fork-target", Slug: "part-fork"}, apiMeta())
	if err != nil {
		t.Fatalf("ForkRepository: %v", err)
	}
	if _, err := fx.service.PreviewRepoSync(ctx, owner, fork.ID, service.SyncPreviewInput{}, apiMeta()); err != nil {
		t.Fatalf("PreviewRepoSync: %v", err)
	}
	if _, err := fx.service.DeleteRepository(ctx, owner, "work", repo.Slug, service.LifecycleDeleteInput{Confirm: true}, apiMeta()); model.Code(err) != "force_required" {
		t.Fatalf("fork provenance delete without force code = %q", model.Code(err))
	}
	quota := int64(1024 * 1024)
	if _, err := fx.service.UpdateProjectStorageQuota(ctx, fx.user, "work", &quota, apiMeta()); err != nil {
		t.Fatalf("set quota: %v", err)
	}
	usageBefore, err := fx.service.GetProjectStorageQuota(ctx, owner, "work")
	if err != nil || usageBefore.UsedBytes == 0 {
		t.Fatalf("quota usage before delete = %+v err=%v", usageBefore, err)
	}
	deleted, err := fx.service.DeleteRepository(ctx, owner, "work", repo.Slug, service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta())
	if err != nil || deleted.RepoID != repo.ID || deleted.Slug != repo.Slug || deleted.Name != "part-x" || !deleted.Forced ||
		deleted.ForkReferences != 1 || deleted.SyncPlans < 1 || deleted.DeletedAt == "" {
		t.Fatalf("DeleteRepository = %+v err=%v", deleted, err)
	}
	if _, err := fx.service.GetRepository(ctx, owner, "work", repo.Slug); model.Code(err) != "not_found" {
		t.Fatalf("deleted repo lookup code = %q", model.Code(err))
	}
	if _, err := fx.store.GetRepositoryByID(ctx, repo.ID); model.Code(err) != "not_found" {
		t.Fatalf("deleted repo id lookup code = %q", model.Code(err))
	}
	var retainedSlug, deletedAt string
	if err := fx.db.QueryRowContext(ctx, `SELECT slug, deleted_at FROM repositories WHERE id = ?`, repo.ID).Scan(&retainedSlug, &deletedAt); err != nil ||
		!strings.HasPrefix(retainedSlug, "deleted-") || deletedAt == "" {
		t.Fatalf("soft deleted row slug=%q deleted_at=%q err=%v", retainedSlug, deletedAt, err)
	}
	// Soft delete retains Git and objects; quota accounting excludes deleted repos.
	if _, err := fx.objects.Stat(ctx, browseDigest(content)); err != nil {
		t.Fatalf("retained object missing after soft delete: %v", err)
	}
	if _, err := fx.store.GetRepositoryByID(ctx, configRepo.ID); err != nil {
		t.Fatalf("config repo should remain: %v", err)
	}
	usageAfter, err := fx.service.GetProjectStorageQuota(ctx, owner, "work")
	if err != nil || usageAfter.UsedBytes != 0 {
		t.Fatalf("quota usage after delete = %+v err=%v", usageAfter, err)
	}
	// Slug is reusable after soft delete.
	recreated, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: repo.Slug}, apiMeta())
	if err != nil || recreated.ID == repo.ID || recreated.Slug != repo.Slug {
		t.Fatalf("recreate deleted repo slug = %+v err=%v", recreated, err)
	}
	// Fork retains provenance label/SHA and source-deleted marker; sync fails deterministically.
	forkAfter, err := fx.service.GetRepository(ctx, owner, "fork-target", "part-fork")
	if err != nil || forkAfter.ForkedFromRepoID == nil || *forkAfter.ForkedFromRepoID != repo.ID ||
		forkAfter.ForkedFromLabel != "work/part-x" || forkAfter.ForkedFromSHA != commit ||
		forkAfter.ForkedFromSourceDeletedAt == nil {
		t.Fatalf("fork provenance after source delete = %+v err=%v", forkAfter, err)
	}
	if _, err := fx.service.PreviewRepoSync(ctx, owner, fork.ID, service.SyncPreviewInput{}, apiMeta()); model.Code(err) != "fork_source_not_found" {
		t.Fatalf("fork sync after source delete code = %q", model.Code(err))
	}
	var deletedAuditMeta string
	if err := fx.db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'repo.deleted' ORDER BY id DESC LIMIT 1`).Scan(&deletedAuditMeta); err != nil ||
		!strings.Contains(deletedAuditMeta, `"forced":true`) || !strings.Contains(deletedAuditMeta, `"retention":"soft_delete"`) {
		t.Fatalf("repo.deleted audit metadata = %q err=%v", deletedAuditMeta, err)
	}
}

func TestProjectDeleteLifecycleChecksForceRetentionAndConfigProtection(t *testing.T) {
	fx, owner, alice, bob, _, _ := workItemFixture(t)
	ctx := context.Background()
	project, err := fx.service.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "proj-del", Name: "Project Delete"}, apiMeta())
	if err != nil {
		t.Fatalf("create project: %v", err)
	}
	repo, err := fx.service.CreateRepository(ctx, owner, project.Slug, service.CreateRepositoryInput{Slug: "r1"}, apiMeta())
	if err != nil {
		t.Fatalf("create project repo: %v", err)
	}
	commit := checkinBrowseFiles(t, fx, owner, repo.ID, "", "proj-del-seed", map[string][]byte{"docs/a.txt": []byte("project delete\n")}, nil).CommitSHA
	// Project delete authorization/config/confirmation.
	if _, err := fx.service.DeleteProject(ctx, owner, project.Slug, service.LifecycleDeleteInput{}, apiMeta()); model.Code(err) != "confirmation_required" {
		t.Fatalf("project missing confirm code = %q", model.Code(err))
	}
	if _, err := fx.service.DeleteProject(ctx, bob, project.Slug, service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("project outsider delete code = %q", model.Code(err))
	}
	configRepo, err := fx.store.GetRepositoryBySlug(ctx, project.Slug, model.ConfigRepoSlug)
	if err != nil {
		t.Fatalf("load config repo: %v", err)
	}
	if _, err := fx.service.DeleteRepository(ctx, owner, project.Slug, configRepo.Slug, service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta()); model.Code(err) != "config_repo_protected" {
		t.Fatalf("direct config repo delete code = %q", model.Code(err))
	}
	// Active lock blocks project deletion.
	lockCheckout, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta())
	if err != nil {
		t.Fatalf("project repo checkout: %v", err)
	}
	if _, err := fx.service.DeleteProject(ctx, owner, project.Slug, service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta()); model.Code(err) != "project_has_active_locks" {
		t.Fatalf("project active lock code = %q", model.Code(err))
	}
	if _, err := fx.service.ReleaseLockGroup(ctx, owner, repo.ID, lockCheckout.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("release project lock: %v", err)
	}
	// Active job blocks project deletion.
	job, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{
		CommitSHA: commit, RequiredEngineVersion: "dev", RequiredAdapters: []string{"freecad"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("project CreateJob: %v", err)
	}
	if _, err := fx.service.DeleteProject(ctx, owner, project.Slug, service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta()); model.Code(err) != "project_has_active_jobs" {
		t.Fatalf("project active job code = %q", model.Code(err))
	}
	if _, err := fx.service.CancelJob(ctx, owner, job.ID, "project lifecycle test", apiMeta()); err != nil {
		t.Fatalf("project CancelJob: %v", err)
	}
	// Open PR blocks project deletion.
	pr, err := fx.store.CreateWorkItem(ctx, store.CreateWorkItemParams{
		RepoID: repo.ID, Kind: "pr", Title: "Open PR", State: "open", AuthorID: alice.ID,
		SourceBranch: "feature-pr", TargetBranch: "main", Origin: audit.OriginAPI, Now: time.Now().UTC(),
	})
	if err != nil {
		t.Fatalf("project open PR: %v", err)
	}
	if _, err := fx.service.DeleteProject(ctx, owner, project.Slug, service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta()); model.Code(err) != "project_has_open_pull_requests" {
		t.Fatalf("project open PR code = %q", model.Code(err))
	}
	if _, err := fx.db.ExecContext(ctx, `UPDATE work_items SET state = 'closed' WHERE id = ?`, pr.ID); err != nil {
		t.Fatalf("close project PR: %v", err)
	}
	// Force required for project with non-config repository; empty project can delete without force.
	if _, err := fx.service.DeleteProject(ctx, owner, project.Slug, service.LifecycleDeleteInput{Confirm: true}, apiMeta()); model.Code(err) != "force_required" {
		t.Fatalf("project force required code = %q", model.Code(err))
	}
	emptyProject, err := fx.service.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "empty-del", Name: "Empty"}, apiMeta())
	if err != nil {
		t.Fatalf("create empty project: %v", err)
	}
	emptyDeleted, err := fx.service.DeleteProject(ctx, owner, emptyProject.Slug, service.LifecycleDeleteInput{Confirm: true}, apiMeta())
	if err != nil || len(emptyDeleted.Repositories) != 1 || !emptyDeleted.Repositories[0].IsConfigRepo {
		t.Fatalf("empty project delete = %+v err=%v", emptyDeleted, err)
	}
	if _, err := fx.service.GetProject(ctx, owner, emptyProject.Slug); model.Code(err) != "not_found" {
		t.Fatalf("deleted empty project code = %q", model.Code(err))
	}
	// Delete populated project with force: soft-delete retention, slug reuse, audit, fork provenance.
	forkTarget, err := fx.service.CreateProject(ctx, owner, service.CreateProjectInput{Slug: "proj-fork", Name: "Fork Project"}, apiMeta())
	if err != nil {
		t.Fatalf("create fork project: %v", err)
	}
	fork, err := fx.service.ForkRepository(ctx, owner, repo.ID, service.ForkRepositoryInput{Project: forkTarget.Slug, Slug: "r1-fork"}, apiMeta())
	if err != nil {
		t.Fatalf("fork project repo: %v", err)
	}
	if _, err := fx.service.PreviewRepoSync(ctx, owner, fork.ID, service.SyncPreviewInput{}, apiMeta()); err != nil {
		t.Fatalf("fork project sync preview: %v", err)
	}
	deleted, err := fx.service.DeleteProject(ctx, owner, project.Slug, service.LifecycleDeleteInput{Confirm: true, Force: true}, apiMeta())
	if err != nil || deleted.ProjectID != project.ID || deleted.Slug != project.Slug || !deleted.Forced ||
		deleted.ForkReferences != 1 || deleted.SyncPlans < 1 || len(deleted.Repositories) != 2 || deleted.DeletedAt == "" {
		t.Fatalf("DeleteProject = %+v err=%v", deleted, err)
	}
	if _, err := fx.service.GetProject(ctx, owner, project.Slug); model.Code(err) != "not_found" {
		t.Fatalf("deleted project code = %q", model.Code(err))
	}
	if _, err := fx.service.GetRepository(ctx, owner, project.Slug, "r1"); model.Code(err) != "not_found" {
		t.Fatalf("deleted project repo code = %q", model.Code(err))
	}
	var projDeletedAt string
	if err := fx.db.QueryRowContext(ctx, `SELECT deleted_at FROM projects WHERE id = ?`, project.ID).Scan(&projDeletedAt); err != nil || projDeletedAt == "" {
		t.Fatalf("project tombstone deleted_at=%q err=%v", projDeletedAt, err)
	}
	var repoDeleted int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM repositories WHERE project_id = ? AND deleted_at IS NOT NULL`, project.ID).Scan(&repoDeleted); err != nil || repoDeleted != 2 {
		t.Fatalf("project repo tombstones=%d err=%v", repoDeleted, err)
	}
	if countAuditAction(t, fx, "project.deleted") != 2 {
		t.Fatalf("project.deleted audit count=%d want=2", countAuditAction(t, fx, "project.deleted"))
	}
	forkAfter, err := fx.service.GetRepository(ctx, owner, forkTarget.Slug, "r1-fork")
	if err != nil || forkAfter.ForkedFromLabel != "proj-del/r1" || forkAfter.ForkedFromSHA != commit || forkAfter.ForkedFromSourceDeletedAt == nil {
		t.Fatalf("fork provenance after project delete = %+v err=%v", forkAfter, err)
	}
	if _, err := fx.service.PreviewRepoSync(ctx, owner, fork.ID, service.SyncPreviewInput{}, apiMeta()); model.Code(err) != "fork_source_not_found" {
		t.Fatalf("fork sync after project delete code = %q", model.Code(err))
	}
	// Project and repository slugs are reusable; retained objects still exist.
	recreatedProject, err := fx.service.CreateProject(ctx, owner, service.CreateProjectInput{Slug: project.Slug, Name: "Recreated"}, apiMeta())
	if err != nil || recreatedProject.ID == project.ID || recreatedProject.Slug != project.Slug {
		t.Fatalf("recreate project slug = %+v err=%v", recreatedProject, err)
	}
	if _, err := fx.service.CreateRepository(ctx, owner, project.Slug, service.CreateRepositoryInput{Slug: "r1"}, apiMeta()); err != nil {
		t.Fatalf("recreate repo slug after project delete: %v", err)
	}
	if _, err := fx.objects.Stat(ctx, browseDigest([]byte("project delete\n"))); err != nil {
		t.Fatalf("retained object after project soft delete missing: %v", err)
	}
}
