package service_test

import (
	"bytes"
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
	"parametron/internal/pdm/service"
)

func defaultSnapshot(t *testing.T) map[string]string {
	t.Helper()
	files, err := policypkg.DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	snapshot := make(map[string]string, len(files))
	for path, data := range files {
		snapshot[path] = string(data)
	}
	return snapshot
}

func TestCreateProjectBootstrapsConfigRepositoryAndCompilesPolicy(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{
		Slug: "customer-a", Name: "Customer A", Visibility: "internal",
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if project.ConfigRepoID <= 0 || project.DegradedPolicy {
		t.Fatalf("unexpected project bootstrap state: %+v", project)
	}

	configRepo, err := fx.store.GetRepositoryByID(ctx, project.ConfigRepoID)
	if err != nil {
		t.Fatalf("GetRepositoryByID: %v", err)
	}
	if !configRepo.IsConfigRepo || configRepo.Slug != model.ConfigRepoSlug || configRepo.ProjectID != project.ID ||
		configRepo.DefaultBranch != "main" || configRepo.Visibility != model.VisibilityInternal {
		t.Fatalf("unexpected config repository: %+v", configRepo)
	}

	repoDir := gitstore.BarePath(fx.gitRoot, configRepo.ID)
	head, exists, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil || !exists || len(head) != 40 {
		t.Fatalf("config head = %q exists=%v err=%v", head, exists, err)
	}
	entries, err := gitstore.ListTreeFiles(ctx, repoDir, head)
	if err != nil {
		t.Fatalf("ListTreeFiles: %v", err)
	}
	expectedFiles := defaultSnapshot(t)
	expectedPaths := make([]string, 0, len(expectedFiles))
	for path := range expectedFiles {
		expectedPaths = append(expectedPaths, path)
	}
	sort.Strings(expectedPaths)
	if len(entries) != len(expectedPaths) {
		t.Fatalf("config tree entries = %d, want %d", len(entries), len(expectedPaths))
	}
	for i, entry := range entries {
		if entry.Path != expectedPaths[i] {
			t.Fatalf("entry[%d] path = %q, want %q", i, entry.Path, expectedPaths[i])
		}
		if entry.SHA256 != digestBytes([]byte(expectedFiles[entry.Path])) {
			t.Fatalf("entry %s digest mismatch", entry.Path)
		}
		content, err := fx.objects.Read(ctx, entry.SHA256)
		if err != nil || string(content) != expectedFiles[entry.Path] {
			t.Fatalf("entry %s content mismatch: err=%v", entry.Path, err)
		}
	}

	compiled, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy: %v", err)
	}
	if compiled.ConfigCommitSHA != head {
		t.Fatalf("compiled config commit = %q, want %q", compiled.ConfigCommitSHA, head)
	}
	filesBytes := make(map[string][]byte, len(expectedFiles))
	for path, content := range expectedFiles {
		filesBytes[path] = []byte(content)
	}
	expectedCompiled, result := policypkg.Compile(filesBytes)
	if !result.Valid {
		t.Fatalf("default snapshot invalid: %+v", result.Diagnostics)
	}
	expectedBlob, err := policypkg.MarshalCompiled(expectedCompiled)
	if err != nil {
		t.Fatalf("MarshalCompiled: %v", err)
	}
	if !bytes.Equal(compiled.PolicyBlob, expectedBlob) {
		t.Fatalf("stored compiled policy blob is not canonical:\n got=%s\nwant=%s", compiled.PolicyBlob, expectedBlob)
	}
	var decoded policypkg.CompiledPolicy
	if err := json.Unmarshal(compiled.PolicyBlob, &decoded); err != nil {
		t.Fatalf("decode stored policy: %v", err)
	}
	if decoded.SchemaVersion != policypkg.CompiledSchemaVersion || decoded.LockPolicy.HeartbeatIntervalMinutes != 15 {
		t.Fatalf("unexpected decoded policy: %+v", decoded)
	}
	if decoded.Workflows.Approval == nil || decoded.Workflows.Approval.Team != "managers" ||
		decoded.Workflows.Approval.Needed == nil || *decoded.Workflows.Approval.Needed != 1 ||
		decoded.Workflows.Approval.AskAgain == nil || !*decoded.Workflows.Approval.AskAgain {
		t.Fatalf("unexpected decoded approval policy: %+v", decoded.Workflows.Approval)
	}

	// The existing checkout/checkin/object-storage/audit flow backs the config repo.
	var configRepoCreated, configCheckins, compiledAudits int
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'repo.created' AND scope_id = ? AND metadata_json LIKE '%"isConfigRepo":true%'`,
		configRepo.ID).Scan(&configRepoCreated); err != nil {
		t.Fatalf("count config repo.created: %v", err)
	}
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'repo.checkin' AND scope_id = ?`, configRepo.ID,
	).Scan(&configCheckins); err != nil {
		t.Fatalf("count config checkin: %v", err)
	}
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'policy_compiled' AND scope_type = 'project' AND scope_id = ?`,
		project.ID).Scan(&compiledAudits); err != nil {
		t.Fatalf("count policy_compiled: %v", err)
	}
	if configRepoCreated != 1 || configCheckins != 1 || compiledAudits != 1 {
		t.Fatalf("config audit counts created=%d checkins=%d compiled=%d, want 1/1/1",
			configRepoCreated, configCheckins, compiledAudits)
	}
	var lfsCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM lfs_objects WHERE repo_id = ?`, configRepo.ID).Scan(&lfsCount); err != nil {
		t.Fatalf("count config lfs objects: %v", err)
	}
	if lfsCount != len(expectedPaths) {
		t.Fatalf("config lfs objects = %d, want %d", lfsCount, len(expectedPaths))
	}

	// Current head validates cleanly through the validate API hook.
	current, err := fx.service.ValidateProjectPolicy(ctx, fx.user, project.Slug, nil)
	if err != nil {
		t.Fatalf("ValidateProjectPolicy head: %v", err)
	}
	if !current.Valid || len(current.Diagnostics) != 0 {
		t.Fatalf("current head validation failed: %+v", current)
	}

	// Recompiling the same commit is an idempotent no-op.
	replay, err := fx.service.CompileProjectPolicy(ctx, fx.user, project.Slug, head, apiMeta())
	if err != nil {
		t.Fatalf("CompileProjectPolicy replay: %v", err)
	}
	if !replay.Valid || replay.Degraded || replay.ConfigCommitSHA != head {
		t.Fatalf("unexpected compile replay result: %+v", replay)
	}
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'policy_compiled' AND scope_id = ?`, project.ID).Scan(&compiledAudits); err != nil {
		t.Fatalf("count policy_compiled after replay: %v", err)
	}
	if compiledAudits != 1 {
		t.Fatalf("idempotent recompile recorded %d policy_compiled events, want 1", compiledAudits)
	}
	compiledAgain, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil || !bytes.Equal(compiledAgain.PolicyBlob, compiled.PolicyBlob) {
		t.Fatalf("compiled policy changed on replay: %+v err=%v", compiledAgain, err)
	}

	if _, err := fx.service.CompileProjectPolicy(ctx, fx.user, project.Slug, "not-a-sha", apiMeta()); model.Code(err) != "invalid_base_commit" {
		t.Fatalf("invalid commit code = %q, want invalid_base_commit", model.Code(err))
	}
	if _, err := fx.service.CompileProjectPolicy(ctx, fx.user, project.Slug, strings.Repeat("f", 40), apiMeta()); model.Code(err) != "invalid_commit" {
		t.Fatalf("missing commit code = %q, want invalid_commit", model.Code(err))
	}
}

func TestValidateProjectPolicySnapshotDoesNotPersist(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "customer-a", Name: "Customer A"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	before, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy: %v", err)
	}

	snapshot := defaultSnapshot(t)
	result, err := fx.service.ValidateProjectPolicy(ctx, fx.user, project.Slug, snapshot)
	if err != nil || !result.Valid || len(result.Diagnostics) != 0 {
		t.Fatalf("valid snapshot result = %+v err=%v", result, err)
	}

	invalid := defaultSnapshot(t)
	invalid["rbac/teams.yaml"] = strings.Replace(invalid["rbac/teams.yaml"], "role: mechanical", "role: missing-role", 1)
	invalid["policies/lock.yaml"] += "unknown_field: true\n"
	result, err = fx.service.ValidateProjectPolicy(ctx, fx.user, project.Slug, invalid)
	if err != nil {
		t.Fatalf("ValidateProjectPolicy invalid snapshot: %v", err)
	}
	if result.Valid || len(result.Diagnostics) == 0 {
		t.Fatalf("expected diagnostics for invalid snapshot: %+v", result)
	}
	codes := map[string]bool{}
	for _, diag := range result.Diagnostics {
		codes[diag.Code+"|"+diag.File+"|"+diag.Path] = true
	}
	for _, want := range []string{
		"unknown_field|policies/lock.yaml|unknown_field",
		"unknown_reference|rbac/teams.yaml|teams[0].role",
	} {
		if !codes[want] {
			t.Fatalf("missing diagnostic %q in %+v", want, result.Diagnostics)
		}
	}

	after, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy after validate: %v", err)
	}
	if after.ConfigCommitSHA != before.ConfigCommitSHA || !bytes.Equal(after.PolicyBlob, before.PolicyBlob) {
		t.Fatalf("validate must not persist compiled policy")
	}
	loaded, err := fx.service.GetProject(ctx, fx.user, project.Slug)
	if err != nil || loaded.DegradedPolicy {
		t.Fatalf("validate must not degrade project: %+v err=%v", loaded, err)
	}
}

func TestConfigPolicyDegradedFallbackAndRecovery(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	project, err := fx.service.CreateProject(ctx, fx.user, service.CreateProjectInput{Slug: "customer-a", Name: "Customer A"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	configRepoID := project.ConfigRepoID
	initial, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy: %v", err)
	}

	// Direct check-in to the config repository default branch is rejected after
	// the initial bootstrap compile.
	original := defaultSnapshot(t)["rbac/roles.yaml"]
	if _, err := fx.service.Checkin(ctx, fx.user, configRepoID, service.CheckinInput{
		BaseCommitSHA: initial.ConfigCommitSHA, IdempotencyKey: "config-direct-push",
		Changes: []model.CheckinChange{{Path: "rbac/roles.yaml", Action: "modify", SHA256: digestBytes([]byte(original))}},
	}, apiMeta()); model.Code(err) != "config_repo_pr_required" {
		t.Fatalf("direct config checkin code = %q, want config_repo_pr_required (err=%v)", model.Code(err), err)
	}

	invalidRoles := strings.Replace(original, "  - policy:admin\n", "", 1)
	if invalidRoles == original {
		t.Fatal("failed to construct invalid roles fixture")
	}
	// Invalid config merged through PR release still commits the Git change but
	// keeps the last working policy active and marks the project degraded.
	invalidCommit := updateConfigFile(t, fx, fx.user, configRepoID, "rbac/roles.yaml", []byte(invalidRoles), "config-invalid")

	degraded, err := fx.service.GetProject(ctx, fx.user, project.Slug)
	if err != nil {
		t.Fatalf("GetProject: %v", err)
	}
	if !degraded.DegradedPolicy {
		t.Fatalf("project must be degraded after invalid config PR release: %+v", degraded)
	}
	kept, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy after failure: %v", err)
	}
	if kept.ConfigCommitSHA != initial.ConfigCommitSHA || !bytes.Equal(kept.PolicyBlob, initial.PolicyBlob) {
		t.Fatalf("last working compiled policy must stay active: %+v", kept)
	}

	var failureMetadata string
	if err := fx.db.QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_events WHERE action = 'policy_compile_failed' AND scope_type = 'project' AND scope_id = ?`,
		project.ID).Scan(&failureMetadata); err != nil {
		t.Fatalf("load policy_compile_failed audit: %v", err)
	}
	if !strings.Contains(failureMetadata, `"configCommitSha":"`+invalidCommit+`"`) ||
		!strings.Contains(failureMetadata, `"diagnostics"`) ||
		!strings.Contains(failureMetadata, `"invalid_value"`) {
		t.Fatalf("unexpected policy_compile_failed metadata: %s", failureMetadata)
	}
	if !strings.Contains(failureMetadata, `"path":"permissions"`) {
		t.Fatalf("policy_compile_failed metadata missing diagnostic path: %s", failureMetadata)
	}
	// PR release event and branch cleanup accompanied the config merge.
	var prMergedCount int
	if err := fx.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = 'pr.merged' AND scope_id = ?`, configRepoID).Scan(&prMergedCount); err != nil || prMergedCount != 1 {
		t.Fatalf("config PR merged audit count = %d err=%v, want 1", prMergedCount, err)
	}

	// Fix the config through another PR; the next valid release recovers.
	fixCommit := updateConfigFile(t, fx, fx.user, configRepoID, "rbac/roles.yaml", []byte(original), "config-fix")
	if fixCommit == invalidCommit {
		t.Fatalf("fix commit did not advance config head")
	}

	recovered, err := fx.service.GetProject(ctx, fx.user, project.Slug)
	if err != nil || recovered.DegradedPolicy {
		t.Fatalf("project must recover after valid config: %+v err=%v", recovered, err)
	}
	compiled, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy recovered: %v", err)
	}
	if compiled.ConfigCommitSHA != fixCommit || !bytes.Equal(compiled.PolicyBlob, initial.PolicyBlob) {
		t.Fatalf("compiled policy not recovered: commit=%q want=%q", compiled.ConfigCommitSHA, fixCommit)
	}
	var compiledCount int
	if err := fx.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM audit_events WHERE action = 'policy_compiled' AND scope_id = ?`, project.ID,
	).Scan(&compiledCount); err != nil {
		t.Fatalf("count policy_compiled: %v", err)
	}
	if compiledCount != 2 {
		t.Fatalf("policy_compiled audit count = %d, want 2 (bootstrap + recovery)", compiledCount)
	}
}
