package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func rbacUser(t *testing.T, fx fixture, username string) model.User {
	t.Helper()
	user, err := fx.store.CreateUserWithRole(context.Background(), username, username+"@example.test", model.RoleManager)
	if err != nil {
		t.Fatalf("CreateUser(%s): %v", username, err)
	}
	return user
}

func ownedProject(t *testing.T, fx fixture, owner model.User, slug, visibility string) model.Project {
	t.Helper()
	project, err := fx.service.CreateProject(context.Background(), owner, service.CreateProjectInput{
		Slug: slug, Name: "Project " + slug, Visibility: visibility,
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject(%s, owner=%s): %v", slug, owner.Username, err)
	}
	if project.ConfigRepoID <= 0 || project.DegradedPolicy {
		t.Fatalf("unexpected bootstrapped project: %+v", project)
	}
	return project
}

func assignTeamMembers(t *testing.T, fx fixture, actor model.User, projectSlug, team string, input service.ReplaceTeamMembersInput) service.TeamMembersResult {
	t.Helper()
	result, err := fx.service.ReplaceTeamMembers(context.Background(), actor, projectSlug, team, input, apiMeta())
	if err != nil {
		t.Fatalf("ReplaceTeamMembers(%s, actor=%s): %v", team, actor.Username, err)
	}
	return result
}

func seedRepoFile(t *testing.T, fx fixture, actor model.User, repoID int64, path, key string, content []byte) string {
	t.Helper()
	digest := uploadObject(t, fx, content)
	checkout := mustCheckout(t, fx, actor, repoID, path)
	result, err := fx.service.Checkin(context.Background(), actor, repoID, service.CheckinInput{
		BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: key,
		Changes: []model.CheckinChange{{Path: path, Action: string(model.ActionAdd), SHA256: digest}},
	}, apiMeta())
	if err != nil {
		t.Fatalf("seed checkin: %v", err)
	}
	mustRelease(t, fx, actor, repoID, checkout.LockGroupID)
	return result.CommitSHA
}

func setRepoStatus(t *testing.T, fx fixture, repoID int64, actorID int64, status string) {
	t.Helper()
	encoded, err := json.Marshal(status)
	if err != nil {
		t.Fatalf("marshal status: %v", err)
	}
	if err := fx.store.SetRepoMetadataValue(context.Background(), store.SetRepoMetadataValueParams{
		RepoID: repoID, FieldKey: "status", ValueJSON: string(encoded),
		UpdatedBy: actorID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1",
		Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("SetRepoMetadataValue: %v", err)
	}
}

func updateConfigFile(t *testing.T, fx fixture, actor model.User, repoID int64, path string, content []byte, key string) string {
	t.Helper()
	return updateConfigFileWithReviewer(t, fx, actor, actor, repoID, path, content, key)
}

func updateConfigFileWithReviewer(t *testing.T, fx fixture, actor, reviewer model.User, repoID int64, path string, content []byte, key string) string {
	t.Helper()
	ctx := context.Background()
	branchName := "cfg-" + key
	if _, err := fx.service.CreateBranch(ctx, actor, repoID, service.CreateBranchInput{Name: branchName, StartPoint: "main"}, apiMeta()); err != nil {
		t.Fatalf("config branch %s: %v", branchName, err)
	}
	checkout, err := fx.service.Checkout(ctx, actor, repoID, service.CheckoutInput{Branch: branchName, Paths: []string{path}}, apiMeta())
	if err != nil {
		t.Fatalf("config checkout by %s: %v", actor.Username, err)
	}
	digest := uploadObject(t, fx, content)
	if _, err := fx.service.Checkin(ctx, actor, repoID, service.CheckinInput{
		Branch: branchName, BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: key,
		Changes: []model.CheckinChange{{Path: path, Action: string(model.ActionModify), SHA256: digest}},
	}, apiMeta()); err != nil {
		t.Fatalf("config branch checkin: %v", err)
	}
	if _, err := fx.service.ReleaseLockGroup(ctx, actor, repoID, checkout.LockGroupID, apiMeta()); err != nil {
		t.Fatalf("config lock release: %v", err)
	}
	pr, err := fx.service.CreatePullRequest(ctx, actor, repoID, service.CreatePullRequestInput{
		Title: "Config update " + key, Body: "config change", SourceBranch: branchName, TargetBranch: "main",
	}, apiMeta())
	if err != nil {
		t.Fatalf("config PR create: %v", err)
	}
	if _, err := fx.service.AddPullRequestReview(ctx, reviewer, repoID, pr.Number, service.AddPullRequestReviewInput{Status: "approved"}, apiMeta()); err != nil {
		t.Fatalf("config PR review: %v", err)
	}
	if _, err := fx.service.ReleasePullRequest(ctx, actor, repoID, pr.Number, service.ReleasePullRequestInput{}, apiMeta()); err != nil {
		t.Fatalf("config PR release: %v", err)
	}
	head, err := fx.service.GetBranch(ctx, actor, repoID, "main")
	if err != nil {
		t.Fatalf("config main head: %v", err)
	}
	return head.HeadCommitSHA
}

func TestRBACPermissionMatrixAndProjectVisibility(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	carol := rbacUser(t, fx, "carol")
	dave := rbacUser(t, fx, "dave")

	project := ownedProject(t, fx, owner, "work", "private")
	allowDirectDefaultBranchCheckinsForProject(t, fx.db, project.ID)
	repo, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("owner CreateRepository: %v", err)
	}
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, "work", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	assignTeamMembers(t, fx, owner, "work", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{carol.ID}})

	commit := seedRepoFile(t, fx, owner, repo.ID, "docs/a.txt", "seed-owner", []byte("owner-content\n"))

	// Owner (project_owner role) and instance admin can administer.
	if _, err := fx.service.GetProject(ctx, owner, "work"); err != nil {
		t.Fatalf("owner GetProject: %v", err)
	}
	if _, err := fx.service.ListRepositories(ctx, owner, "work"); err != nil {
		t.Fatalf("owner ListRepositories: %v", err)
	}
	if _, err := fx.service.ValidateProjectPolicy(ctx, owner, "work", nil); err != nil {
		t.Fatalf("owner ValidateProjectPolicy: %v", err)
	}
	if _, err := fx.service.ListProjectAuditEvents(ctx, owner, "work", ""); err != nil {
		t.Fatalf("owner ListProjectAuditEvents: %v", err)
	}
	if _, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "part-y"}, apiMeta()); err != nil {
		t.Fatalf("owner second CreateRepository: %v", err)
	}
	if _, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{CommitSHA: commit}, apiMeta()); err != nil {
		t.Fatalf("owner CreateJob: %v", err)
	}

	// Mechanical member: checkout/checkin/upload allowed, admin/policy/job-write forbidden.
	if _, err := fx.service.GetProject(ctx, alice, "work"); err != nil {
		t.Fatalf("alice GetProject: %v", err)
	}
	if _, err := fx.service.GetRepository(ctx, alice, "work", "part-x"); err != nil {
		t.Fatalf("alice GetRepository: %v", err)
	}
	repos, err := fx.service.ListRepositories(ctx, alice, "work")
	if err != nil || len(repos) < 2 {
		t.Fatalf("alice ListRepositories = %+v err=%v", repos, err)
	}
	if _, err := fx.service.CreateUploadTarget(ctx, alice, repo.ID, digestBytes([]byte("alice\n")), 6); err != nil {
		t.Fatalf("alice CreateUploadTarget: %v", err)
	}
	checkout := mustCheckout(t, fx, alice, repo.ID, "src/alice.txt")
	digest := uploadObject(t, fx, []byte("alice\n"))
	if _, err := fx.service.Checkin(ctx, alice, repo.ID, service.CheckinInput{
		BaseCommitSHA: checkout.BaseCommitSHA, IdempotencyKey: "alice-commit",
		Changes: []model.CheckinChange{{Path: "src/alice.txt", Action: "add", SHA256: digest}},
	}, apiMeta()); err != nil {
		t.Fatalf("alice Checkin: %v", err)
	}
	mustRelease(t, fx, alice, repo.ID, checkout.LockGroupID)

	if _, err := fx.service.CreateRepository(ctx, alice, "work", service.CreateRepositoryInput{Slug: "no"}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice CreateRepository code = %q, want forbidden (err=%v)", model.Code(err), err)
	}
	if _, err := fx.service.CreateJob(ctx, alice, repo.ID, service.CreateJobInput{CommitSHA: commit}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice CreateJob code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ValidateProjectPolicy(ctx, alice, "work", nil); model.Code(err) != "forbidden" {
		t.Fatalf("alice ValidateProjectPolicy code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ListProjectAuditEvents(ctx, alice, "work", ""); model.Code(err) != "forbidden" {
		t.Fatalf("alice ListProjectAuditEvents code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.Checkout(ctx, alice, project.ConfigRepoID, service.CheckoutInput{Paths: []string{"rbac/teams.yaml"}}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice config checkout code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ReplaceTeamMembers(ctx, alice, "work", "mechanical", service.ReplaceTeamMembersInput{}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice ReplaceTeamMembers code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ListTeamMembers(ctx, alice, "work", "mechanical"); err != nil {
		t.Fatalf("alice ListTeamMembers (member read): %v", err)
	}

	// Product team member: read-only ceiling.
	if _, err := fx.service.GetRepository(ctx, bob, "work", "part-x"); err != nil {
		t.Fatalf("bob GetRepository: %v", err)
	}
	if _, err := fx.service.GetRepository(ctx, bob, "work", model.ConfigRepoSlug); err != nil {
		t.Fatalf("bob GetRepository config: %v", err)
	}
	if _, err := fx.service.CreateUploadTarget(ctx, bob, repo.ID, digestBytes([]byte("bob\n")), 4); model.Code(err) != "forbidden" {
		t.Fatalf("bob CreateUploadTarget code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.Checkout(ctx, bob, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob Checkout code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.GetJob(ctx, bob, 1); err != nil {
		t.Fatalf("bob GetJob repo:read: %v", err)
	}

	// Manager: read/approve ceiling, no checkout/policy admin.
	if _, err := fx.service.GetRepository(ctx, carol, "work", "part-x"); err != nil {
		t.Fatalf("carol GetRepository: %v", err)
	}
	if _, err := fx.service.Checkout(ctx, carol, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("carol Checkout code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ValidateProjectPolicy(ctx, carol, "work", nil); model.Code(err) != "forbidden" {
		t.Fatalf("carol ValidateProjectPolicy code = %q, want forbidden", model.Code(err))
	}

	// Outsider: private project fully hidden.
	if _, err := fx.service.GetProject(ctx, dave, "work"); model.Code(err) != "forbidden" {
		t.Fatalf("dave GetProject code = %q, want forbidden", model.Code(err))
	}
	projects, err := fx.service.ListProjects(ctx, dave)
	if err != nil || len(projects) != 0 {
		t.Fatalf("dave ListProjects = %+v err=%v, want empty", projects, err)
	}
	if _, err := fx.service.GetRepository(ctx, dave, "work", "part-x"); model.Code(err) != "forbidden" {
		t.Fatalf("dave GetRepository code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.GetJob(ctx, dave, 1); model.Code(err) != "forbidden" {
		t.Fatalf("dave GetJob code = %q, want forbidden", model.Code(err))
	}

	// Instance admin keeps full access to private projects.
	if _, err := fx.service.GetProject(ctx, fx.user, "work"); err != nil {
		t.Fatalf("admin GetProject private: %v", err)
	}
	if _, err := fx.service.ListRepositories(ctx, fx.user, "work"); err != nil {
		t.Fatalf("admin ListRepositories: %v", err)
	}

	// Internal visibility grants baseline repo:read to signed-in non-members,
	// while private repositories inside the project stay hidden.
	owner2 := rbacUser(t, fx, "owner2")
	ownedProject(t, fx, owner2, "shared", "internal")
	internalRepo, err := fx.service.CreateRepository(ctx, owner2, "shared", service.CreateRepositoryInput{Slug: "shared-repo", Visibility: "internal"}, apiMeta())
	if err != nil {
		t.Fatalf("internal repo create: %v", err)
	}
	privateRepo, err := fx.service.CreateRepository(ctx, owner2, "shared", service.CreateRepositoryInput{Slug: "secret-repo", Visibility: "private"}, apiMeta())
	if err != nil {
		t.Fatalf("private repo create: %v", err)
	}
	if _, err := fx.service.GetProject(ctx, dave, "shared"); err != nil {
		t.Fatalf("dave GetProject internal: %v", err)
	}
	if _, err := fx.service.GetRepository(ctx, dave, "shared", "shared-repo"); err != nil {
		t.Fatalf("dave GetRepository internal: %v", err)
	}
	if _, err := fx.service.GetRepository(ctx, dave, "shared", "secret-repo"); model.Code(err) != "forbidden" {
		t.Fatalf("dave private repo code = %q, want forbidden", model.Code(err))
	}
	visibleRepos, err := fx.service.ListRepositories(ctx, dave, "shared")
	if err != nil {
		t.Fatalf("dave ListRepositories internal: %v", err)
	}
	foundInternal, foundPrivate := false, false
	for _, candidate := range visibleRepos {
		if candidate.ID == internalRepo.ID {
			foundInternal = true
		}
		if candidate.ID == privateRepo.ID {
			foundPrivate = true
		}
	}
	if !foundInternal || foundPrivate {
		t.Fatalf("dave visible repos internal=%v private=%v repo=%+v", foundInternal, foundPrivate, visibleRepos)
	}
	if _, err := fx.service.Checkout(ctx, dave, internalRepo.ID, service.CheckoutInput{Paths: []string{"x.txt"}}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("dave internal checkout code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.CreateUploadTarget(ctx, dave, internalRepo.ID, digestBytes([]byte("x")), 1); model.Code(err) != "forbidden" {
		t.Fatalf("dave internal upload code = %q, want forbidden", model.Code(err))
	}
}

func TestTeamMembershipAPIsAndAudit(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	dave := rbacUser(t, fx, "dave")
	ownedProject(t, fx, owner, "work", "private")

	result := assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID, alice.ID}})
	if len(result.Members) != 1 || result.Members[0].UserID != alice.ID || result.Members[0].Username != "alice" ||
		result.Members[0].AssignedBy == nil || *result.Members[0].AssignedBy != owner.ID {
		t.Fatalf("unexpected first membership result: %+v", result)
	}
	result = assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{
		UserIDs: []int64{bob.ID}, Usernames: []string{bob.Username},
	})
	if len(result.Members) != 1 || result.Members[0].UserID != bob.ID {
		t.Fatalf("unexpected replace result: %+v", result)
	}

	var metadataJSON string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'project.team_members_updated' ORDER BY id DESC LIMIT 1`,
	).Scan(&metadataJSON); err != nil {
		t.Fatalf("load membership audit: %v", err)
	}
	var metadata map[string]any
	if err := json.Unmarshal([]byte(metadataJSON), &metadata); err != nil {
		t.Fatalf("decode membership audit: %v", err)
	}
	added, _ := metadata["added"].([]any)
	removed, _ := metadata["removed"].([]any)
	if metadata["teamSlug"] != "mechanical" || len(added) != 1 || len(removed) != 1 {
		t.Fatalf("unexpected membership audit metadata: %+v", metadata)
	}

	// Member can read team members; outsider cannot; non-admin cannot assign.
	if got, err := fx.service.ListTeamMembers(ctx, bob, "work", "mechanical"); err != nil || len(got.Members) != 1 {
		t.Fatalf("bob ListTeamMembers = %+v err=%v", got, err)
	}
	if _, err := fx.service.ListTeamMembers(ctx, alice, "work", "mechanical"); model.Code(err) != "forbidden" {
		t.Fatalf("alice ListTeamMembers (non-member) code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ListTeamMembers(ctx, dave, "work", "mechanical"); model.Code(err) != "forbidden" {
		t.Fatalf("dave ListTeamMembers code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ReplaceTeamMembers(ctx, alice, "work", "mechanical", service.ReplaceTeamMembersInput{}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice ReplaceTeamMembers code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ReplaceTeamMembers(ctx, owner, "work", "missing-team", service.ReplaceTeamMembersInput{}, apiMeta()); model.Code(err) != "team_not_found" {
		t.Fatalf("unknown team code = %q, want team_not_found", model.Code(err))
	}
	if _, err := fx.service.ReplaceTeamMembers(ctx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{9999}}, apiMeta()); model.Code(err) != "user_not_found" {
		t.Fatalf("unknown user id code = %q, want user_not_found", model.Code(err))
	}
	if _, err := fx.service.ReplaceTeamMembers(ctx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{Usernames: []string{"ghost"}}, apiMeta()); model.Code(err) != "user_not_found" {
		t.Fatalf("unknown username code = %q, want user_not_found", model.Code(err))
	}
	cleared := assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{})
	if len(cleared.Members) != 0 {
		t.Fatalf("cleared members = %+v, want empty", cleared.Members)
	}
}

func TestWorkflowStateNarrowingVisibilityAndReadOnly(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	bob := rbacUser(t, fx, "bob")
	project := ownedProject(t, fx, owner, "work", "private")
	repo, err := fx.service.CreateRepository(ctx, owner, "work", service.CreateRepositoryInput{Slug: "part-x"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}
	assignTeamMembers(t, fx, owner, "work", "mechanical", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})
	assignTeamMembers(t, fx, owner, "work", "product-team", service.ReplaceTeamMembersInput{UserIDs: []int64{bob.ID}})
	commit := seedRepoFile(t, fx, owner, repo.ID, "docs/a.txt", "seed", []byte("content\n"))
	_ = project

	// in-revision: product-team cannot see the repository; mechanical still can.
	setRepoStatus(t, fx, repo.ID, owner.ID, "in-revision")
	if _, err := fx.service.GetRepository(ctx, bob, "work", "part-x"); model.Code(err) != "forbidden" {
		t.Fatalf("bob in-revision GetRepository code = %q, want forbidden", model.Code(err))
	}
	visible, err := fx.service.ListRepositories(ctx, bob, "work")
	if err != nil {
		t.Fatalf("bob in-revision ListRepositories: %v", err)
	}
	for _, candidate := range visible {
		if candidate.ID == repo.ID {
			t.Fatalf("bob in-revision ListRepositories leaked hidden repo: %+v", visible)
		}
	}
	if _, err := fx.service.Checkout(ctx, bob, repo.ID, service.CheckoutInput{Paths: []string{"docs/a.txt"}}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("bob in-revision Checkout code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.GetRepository(ctx, alice, "work", "part-x"); err != nil {
		t.Fatalf("alice in-revision GetRepository: %v", err)
	}
	aliceCheckout := mustCheckout(t, fx, alice, repo.ID, "in-revision.txt")
	mustRelease(t, fx, alice, repo.ID, aliceCheckout.LockGroupID)

	// Acquire a lock before a read-only state to verify lock release still works.
	preDoneCheckout := mustCheckout(t, fx, owner, repo.ID, "pre-done.txt")

	// done: read-only lifecycle state; done opens product_team visibility.
	setRepoStatus(t, fx, repo.ID, owner.ID, "done")
	if _, err := fx.service.GetRepository(ctx, bob, "work", "part-x"); err != nil {
		t.Fatalf("bob done GetRepository (visibility opens): %v", err)
	}
	if _, err := fx.service.Checkout(ctx, alice, repo.ID, service.CheckoutInput{Paths: []string{"alice-write.txt"}}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("alice done Checkout code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.CreateUploadTarget(ctx, alice, repo.ID, digestBytes([]byte("x")), 1); model.Code(err) != "forbidden" {
		t.Fatalf("alice done upload code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.Checkout(ctx, owner, repo.ID, service.CheckoutInput{Paths: []string{"owner-write.txt"}}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("owner done Checkout code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.CreateJob(ctx, owner, repo.ID, service.CreateJobInput{CommitSHA: commit}, apiMeta()); model.Code(err) != "forbidden" {
		t.Fatalf("owner done CreateJob code = %q, want forbidden", model.Code(err))
	}
	// Existing lock release remains allowed in read-only state.
	mustRelease(t, fx, owner, repo.ID, preDoneCheckout.LockGroupID)

	// Instance admin bypasses workflow narrowing.
	adminCheckout := mustCheckout(t, fx, fx.user, repo.ID, "admin-write.txt")
	mustRelease(t, fx, fx.user, repo.ID, adminCheckout.LockGroupID)

	// planned: writes allowed again.
	setRepoStatus(t, fx, repo.ID, owner.ID, "planned")
	if _, err := fx.service.GetRepository(ctx, bob, "work", "part-x"); err != nil {
		t.Fatalf("bob planned GetRepository: %v", err)
	}
	ownerCheckout := mustCheckout(t, fx, owner, repo.ID, "planned.txt")
	mustRelease(t, fx, owner, repo.ID, ownerCheckout.LockGroupID)

	var metadataAudits int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'repo.metadata_changed' AND scope_id = ?`, repo.ID).Scan(&metadataAudits); err != nil || metadataAudits != 4 {
		t.Fatalf("metadata audit count = %d err=%v, want 4 (first checkin workflow + 3 lifecycle writes)", metadataAudits, err)
	}
}

func TestPolicyCompileProtectionsOrphanedBindingAndSelfLockout(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	owner := rbacUser(t, fx, "owner")
	alice := rbacUser(t, fx, "alice")
	project := ownedProject(t, fx, owner, "work", "private")
	configRepoID := project.ConfigRepoID

	defaultFiles, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	originalTeams := defaultFiles["rbac/teams.yaml"]
	originalRoles := defaultFiles["rbac/roles.yaml"]

	// --- Orphaned binding: adding a team, assigning a member, then removing it.
	withCustomTeam := append([]byte{}, originalTeams...)
	withCustomTeam = append(withCustomTeam, []byte("  - slug: custom-team\n    name: Custom Team\n    description: Custom\n    role: mechanical\n")...)
	addCommit := updateConfigFile(t, fx, owner, configRepoID, "rbac/teams.yaml", withCustomTeam, "add-custom-team")
	loaded, err := fx.service.GetProject(ctx, owner, "work")
	if err != nil || loaded.DegradedPolicy {
		t.Fatalf("project after adding team: %+v err=%v", loaded, err)
	}
	compiledAfterAdd, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil || compiledAfterAdd.ConfigCommitSHA != addCommit {
		t.Fatalf("compiled policy after add: %+v err=%v", compiledAfterAdd, err)
	}
	assignTeamMembers(t, fx, owner, "work", "custom-team", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})

	removeCommit := updateConfigFile(t, fx, owner, configRepoID, "rbac/teams.yaml", originalTeams, "remove-custom-team")
	if removeCommit == addCommit {
		t.Fatal("remove team checkin did not advance config head")
	}
	degraded, err := fx.service.GetProject(ctx, owner, "work")
	if err != nil || !degraded.DegradedPolicy {
		t.Fatalf("project must be degraded on orphaned binding: %+v err=%v", degraded, err)
	}
	kept, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil || kept.ConfigCommitSHA != addCommit {
		t.Fatalf("last working compiled policy must stay active: %+v err=%v", kept, err)
	}
	var orphanMetadata string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'policy_compile_failed' AND scope_id = ? ORDER BY id DESC LIMIT 1`, project.ID,
	).Scan(&orphanMetadata); err != nil {
		t.Fatalf("load orphan failure audit: %v", err)
	}
	if !strings.Contains(orphanMetadata, `"orphaned_binding"`) || !strings.Contains(orphanMetadata, "custom-team") {
		t.Fatalf("unexpected orphan failure metadata: %s", orphanMetadata)
	}
	snapshot := snapshotStrings(defaultFiles)
	snapshot["rbac/teams.yaml"] = string(originalTeams)
	validation, err := fx.service.ValidateProjectPolicy(ctx, owner, "work", snapshot)
	if err != nil || validation.Valid {
		t.Fatalf("expected orphaned_binding validation failure: %+v err=%v", validation, err)
	}
	if !hasPolicyDiagnostic(validation, "orphaned_binding", "rbac/teams.yaml", "teams") {
		t.Fatalf("missing orphaned_binding diagnostic: %+v", validation.Diagnostics)
	}

	// --- Self-lockout compile rejection: owner role loses policy:admin, no
	// active member team grants it.
	project2 := ownedProject(t, fx, owner, "work-two", "private")
	rolesWithoutOwnerAdmin := strings.Replace(string(originalRoles), "      - policy:admin\n", "", 1)
	if rolesWithoutOwnerAdmin == string(originalRoles) {
		t.Fatal("failed to remove policy:admin from project_owner role")
	}
	updateConfigFile(t, fx, owner, project2.ConfigRepoID, "rbac/roles.yaml", []byte(rolesWithoutOwnerAdmin), "strip-owner-policy-admin")
	degraded2, err := fx.service.GetProject(ctx, owner, "work-two")
	if err != nil || !degraded2.DegradedPolicy {
		t.Fatalf("project2 must be degraded on self-lockout: %+v err=%v", degraded2, err)
	}
	compiled2, err := fx.store.GetCompiledPolicy(ctx, project2.ID)
	if err != nil || compiled2.ConfigCommitSHA == "" {
		t.Fatalf("project2 compiled policy: %+v err=%v", compiled2, err)
	}
	if compiled2.UpdatedAt == "" {
		t.Fatalf("project2 compiled policy missing timestamp")
	}
	var lockoutMetadata string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'policy_compile_failed' AND scope_id = ? ORDER BY id DESC LIMIT 1`, project2.ID,
	).Scan(&lockoutMetadata); err != nil {
		t.Fatalf("load self-lockout audit: %v", err)
	}
	if !strings.Contains(lockoutMetadata, `"self_lockout"`) {
		t.Fatalf("unexpected self-lockout metadata: %s", lockoutMetadata)
	}
	snapshot2 := snapshotStrings(defaultFiles)
	snapshot2["rbac/roles.yaml"] = rolesWithoutOwnerAdmin
	validation2, err := fx.service.ValidateProjectPolicy(ctx, owner, "work-two", snapshot2)
	if err != nil || validation2.Valid || !hasPolicyDiagnostic(validation2, "self_lockout", "rbac/roles.yaml", "roles") {
		t.Fatalf("expected self_lockout validation failure: %+v err=%v", validation2, err)
	}

	// --- Self-lockout acceptance with an active policy:admin team member and
	// membership protection rejecting removal of the last active actor.
	project3 := ownedProject(t, fx, owner, "work-three", "private")
	teamsWithPolicyAdminManager := strings.Replace(string(originalTeams), "    role: manager\n", "    role: policy_admin\n", 1)
	if teamsWithPolicyAdminManager == string(originalTeams) {
		t.Fatal("failed to remap managers team to policy_admin role")
	}
	updateConfigFile(t, fx, owner, project3.ConfigRepoID, "rbac/teams.yaml", []byte(teamsWithPolicyAdminManager), "managers-policy-admin")
	assignTeamMembers(t, fx, owner, "work-three", "managers", service.ReplaceTeamMembersInput{UserIDs: []int64{alice.ID}})

	// Perform the config edit as owner with the remaining active policy admin
	// (alice) approving so owner loses policy:admin only after release.
	updateConfigFileWithReviewer(t, fx, owner, alice, project3.ConfigRepoID, "rbac/roles.yaml", []byte(rolesWithoutOwnerAdmin), "owner-demoted-active-admin")
	loaded3, err := fx.service.GetProject(ctx, owner, "work-three")
	if err != nil || loaded3.DegradedPolicy {
		t.Fatalf("project3 must remain healthy with active manager admin: %+v err=%v", loaded3, err)
	}
	if _, err := fx.service.ValidateProjectPolicy(ctx, owner, "work-three", nil); model.Code(err) != "forbidden" {
		t.Fatalf("demoted owner ValidateProjectPolicy code = %q, want forbidden", model.Code(err))
	}
	if _, err := fx.service.ValidateProjectPolicy(ctx, alice, "work-three", nil); err != nil {
		t.Fatalf("active manager admin ValidateProjectPolicy: %v", err)
	}
	if _, err := fx.service.ReplaceTeamMembers(ctx, alice, "work-three", "managers", service.ReplaceTeamMembersInput{}, apiMeta()); model.Code(err) != "self_lockout" {
		t.Fatalf("removing last active policy:admin code = %q, want self_lockout", model.Code(err))
	}
	remaining, err := fx.service.ListTeamMembers(ctx, fx.user, "work-three", "managers")
	if err != nil || len(remaining.Members) != 1 || remaining.Members[0].UserID != alice.ID {
		t.Fatalf("membership changed despite self_lockout: %+v err=%v", remaining, err)
	}
}

func snapshotStrings(files map[string][]byte) map[string]string {
	snapshot := make(map[string]string, len(files))
	for path, content := range files {
		snapshot[path] = string(content)
	}
	return snapshot
}

func hasPolicyDiagnostic(result policypkg.ValidationResult, code, file, path string) bool {
	for _, diag := range result.Diagnostics {
		if diag.Code == code && diag.File == file && diag.Path == path {
			return true
		}
	}
	return false
}
