package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

func fixedNow(t *testing.T) time.Time {
	t.Helper()
	return time.Date(2026, 12, 25, 18, 0, 0, 0, time.UTC)
}

func TestSaveCompiledPolicyIsIdempotentAndRecordsAudit(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	project := createProject(t, st, user.ID, "policy-project", model.VisibilityPrivate)

	now := fixedNow(t)
	blob := `{"schema_version":"1.0","rbac":{"teams":[]}}`
	commit := strings.Repeat("a", 40)
	params := store.SaveCompiledPolicyParams{
		ProjectID: project.ID, ConfigCommitSHA: commit, PolicyBlobJSON: blob,
		ActorID: user.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: now,
	}
	if err := st.SaveCompiledPolicy(ctx, params); err != nil {
		t.Fatalf("SaveCompiledPolicy: %v", err)
	}
	loaded, err := st.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy: %v", err)
	}
	if loaded.ProjectID != project.ID || loaded.ConfigCommitSHA != commit || string(loaded.PolicyBlob) != blob || loaded.UpdatedAt == "" {
		t.Fatalf("unexpected compiled policy: %+v", loaded)
	}
	countAudit := func(action string) int {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(&count); err != nil {
			t.Fatalf("count %s: %v", action, err)
		}
		return count
	}
	if countAudit("policy_compiled") != 1 {
		t.Fatalf("policy_compiled count = %d, want 1", countAudit("policy_compiled"))
	}

	// Repeating the same commit and blob is an idempotent no-op.
	if err := st.SaveCompiledPolicy(ctx, params); err != nil {
		t.Fatalf("replay SaveCompiledPolicy: %v", err)
	}
	if countAudit("policy_compiled") != 1 {
		t.Fatalf("idempotent replay recorded duplicate audit: count=%d", countAudit("policy_compiled"))
	}

	// A new commit updates the snapshot and records a new compile event.
	commit2 := strings.Repeat("b", 40)
	params.ConfigCommitSHA = commit2
	params.PolicyBlobJSON = `{"schema_version":"1.0","rbac":{"teams":[{"slug":"x"}]}}`
	if err := st.SaveCompiledPolicy(ctx, params); err != nil {
		t.Fatalf("SaveCompiledPolicy updated: %v", err)
	}
	updated, err := st.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy updated: %v", err)
	}
	if updated.ConfigCommitSHA != commit2 || string(updated.PolicyBlob) != params.PolicyBlobJSON {
		t.Fatalf("unexpected updated compiled policy: %+v", updated)
	}
	if countAudit("policy_compiled") != 2 {
		t.Fatalf("policy_compiled count after update = %d, want 2", countAudit("policy_compiled"))
	}
}

func TestRecordPolicyCompileFailureKeepsWorkingPolicyAndDegradesProject(t *testing.T) {
	st, db := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	project := createProject(t, st, user.ID, "policy-project", model.VisibilityPrivate)
	now := fixedNow(t)
	commit1 := strings.Repeat("a", 40)
	if err := st.SaveCompiledPolicy(ctx, store.SaveCompiledPolicyParams{
		ProjectID: project.ID, ConfigCommitSHA: commit1, PolicyBlobJSON: `{"schema_version":"1.0"}`,
		ActorID: user.ID, Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("SaveCompiledPolicy: %v", err)
	}

	diagnosticsJSON := `[{"code":"invalid_value","file":"policies/lock.yaml","path":"lease_hours","message":"bad"}]`
	commit2 := strings.Repeat("b", 40)
	if err := st.RecordPolicyCompileFailure(ctx, store.RecordPolicyCompileFailureParams{
		ProjectID: project.ID, ConfigCommitSHA: commit2, DiagnosticsJSON: diagnosticsJSON,
		ActorID: user.ID, Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("RecordPolicyCompileFailure: %v", err)
	}
	loadedProject, err := st.GetProjectBySlug(ctx, "policy-project")
	if err != nil {
		t.Fatalf("GetProjectBySlug: %v", err)
	}
	if !loadedProject.DegradedPolicy {
		t.Fatalf("project must be degraded: %+v", loadedProject)
	}
	compiled, err := st.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy: %v", err)
	}
	if compiled.ConfigCommitSHA != commit1 || string(compiled.PolicyBlob) != `{"schema_version":"1.0"}` {
		t.Fatalf("last working policy must stay active: %+v", compiled)
	}
	var metadataJSON string
	if err := db.QueryRowContext(ctx, `SELECT metadata_json FROM audit_events WHERE action = 'policy_compile_failed'`).Scan(&metadataJSON); err != nil {
		t.Fatalf("load policy_compile_failed audit: %v", err)
	}
	if !strings.Contains(metadataJSON, `"configCommitSha":"`+commit2+`"`) ||
		!strings.Contains(metadataJSON, `"code":"invalid_value"`) ||
		!strings.Contains(metadataJSON, `"diagnosticCount":1`) {
		t.Fatalf("unexpected failure audit metadata: %s", metadataJSON)
	}

	// A subsequent valid compile clears degraded state and records compile.
	if err := st.SaveCompiledPolicy(ctx, store.SaveCompiledPolicyParams{
		ProjectID: project.ID, ConfigCommitSHA: commit2, PolicyBlobJSON: `{"schema_version":"1.0","ok":true}`,
		ActorID: user.ID, Origin: audit.OriginAPI, Now: now,
	}); err != nil {
		t.Fatalf("SaveCompiledPolicy recovery: %v", err)
	}
	loadedProject, err = st.GetProjectBySlug(ctx, "policy-project")
	if err != nil {
		t.Fatalf("GetProjectBySlug after recovery: %v", err)
	}
	if loadedProject.DegradedPolicy {
		t.Fatalf("project must no longer be degraded: %+v", loadedProject)
	}
}

func TestCompiledPolicyValidationRejectsInvalidInput(t *testing.T) {
	st, _ := openStore(t)
	ctx := context.Background()
	user := bootstrapUser(t, st)
	project := createProject(t, st, user.ID, "policy-project", model.VisibilityPrivate)
	if err := st.SaveCompiledPolicy(ctx, store.SaveCompiledPolicyParams{
		ProjectID: project.ID, ConfigCommitSHA: "not-a-sha", PolicyBlobJSON: `{}`,
	}); model.Code(err) != "invalid_commit" {
		t.Fatalf("invalid commit code = %q, want invalid_commit (err=%v)", model.Code(err), err)
	}
	if err := st.SaveCompiledPolicy(ctx, store.SaveCompiledPolicyParams{
		ProjectID: project.ID, ConfigCommitSHA: strings.Repeat("a", 40), PolicyBlobJSON: `{not json`,
	}); model.Code(err) != "invalid_request" {
		t.Fatalf("invalid blob code = %q, want invalid_request (err=%v)", model.Code(err), err)
	}
	if _, err := st.GetCompiledPolicy(ctx, 9999); model.Code(err) != "not_found" {
		t.Fatalf("missing compiled policy code = %q, want not_found (err=%v)", model.Code(err), err)
	}
}
