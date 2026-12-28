package service_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
)

type approvalStateSnapshot struct {
	compiledExists bool
	compiledBlob   string
	compiledUpdate string
	configHead     string
	configBranches string
}

func captureApprovalState(t *testing.T, fx fixture, projectID, configRepoID int64) approvalStateSnapshot {
	t.Helper()
	ctx := context.Background()
	snapshot := approvalStateSnapshot{}
	row, err := fx.store.GetCompiledPolicy(ctx, projectID)
	if err != nil {
		if model.Code(err) != "not_found" {
			t.Fatalf("GetCompiledPolicy: %v", err)
		}
	} else {
		snapshot.compiledExists = true
		snapshot.compiledBlob = string(row.PolicyBlob)
		snapshot.compiledUpdate = row.UpdatedAt
	}
	repoDir := gitstore.BarePath(fx.gitRoot, configRepoID)
	head, exists, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil || !exists {
		t.Fatalf("config Head: head=%q exists=%v err=%v", head, exists, err)
	}
	snapshot.configHead = head
	branches, err := gitstore.ListBranches(ctx, repoDir)
	if err != nil {
		t.Fatalf("config ListBranches: %v", err)
	}
	parts := make([]string, 0, len(branches))
	for _, branch := range branches {
		parts = append(parts, branch.Name+":"+branch.Commit)
	}
	snapshot.configBranches = strings.Join(parts, ",")
	return snapshot
}

func TestEffectiveApprovalPolicyReadOnlyResolution(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	project := ownedProject(t, fx, owner, "compat", "private")
	ctx := context.Background()
	assertState := func(label string, before approvalStateSnapshot) {
		t.Helper()
		after := captureApprovalState(t, fx, project.ID, project.ConfigRepoID)
		if after != before {
			t.Fatalf("%s mutated state:\n before=%+v\n after=%+v", label, before, after)
		}
	}

	// Default template has an explicit approval section.
	before := captureApprovalState(t, fx, project.ID, project.ConfigRepoID)
	resolved, err := fx.service.EffectiveApprovalPolicy(ctx, owner, project.Slug)
	if err != nil {
		t.Fatalf("EffectiveApprovalPolicy explicit: %v", err)
	}
	if resolved.Team != "managers" || resolved.Needed != 1 || !resolved.AskAgain || resolved.Defaulted || resolved.Reason != "" {
		t.Fatalf("unexpected explicit resolution: %+v", resolved)
	}
	assertState("explicit resolution", before)

	// Explicit needed: 0 is authoritative.
	workflow := defaultSnapshot(t)["workflows/repo-lifecycle.yaml"]
	zeroWorkflow := strings.Replace(workflow, "  needed: 1\n", "  needed: 0\n", 1)
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(zeroWorkflow), "approval-zero")
	before = captureApprovalState(t, fx, project.ID, project.ConfigRepoID)
	resolved, err = fx.service.EffectiveApprovalPolicy(ctx, owner, project.Slug)
	if err != nil {
		t.Fatalf("EffectiveApprovalPolicy needed zero: %v", err)
	}
	if resolved.Team != "managers" || resolved.Needed != 0 || !resolved.AskAgain || resolved.Defaulted || resolved.Reason != "" {
		t.Fatalf("unexpected needed-zero resolution: %+v", resolved)
	}
	assertState("needed-zero resolution", before)

	// Missing approval section falls back to needed 1 / ask_again true with managers present.
	const approvalBlock = "approval:\n  team: managers\n  needed: 1\n  ask_again: true\n"
	noApproval := strings.Replace(workflow, approvalBlock, "", 1)
	updateConfigFile(t, fx, owner, project.ConfigRepoID, "workflows/repo-lifecycle.yaml", []byte(noApproval), "approval-missing")
	before = captureApprovalState(t, fx, project.ID, project.ConfigRepoID)
	resolved, err = fx.service.EffectiveApprovalPolicy(ctx, owner, project.Slug)
	if err != nil {
		t.Fatalf("EffectiveApprovalPolicy fallback: %v", err)
	}
	if resolved.Team != "managers" || resolved.Needed != 1 || !resolved.AskAgain || !resolved.Defaulted ||
		resolved.Reason != policypkg.ApprovalPolicyFallbackReason {
		t.Fatalf("unexpected managers fallback: %+v", resolved)
	}
	assertState("missing approval fallback", before)

	// Without a managers team in compiled RBAC, fallback is owners-only.
	row, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy for managers removal: %v", err)
	}
	var compiled policypkg.CompiledPolicy
	if err := json.Unmarshal(row.PolicyBlob, &compiled); err != nil {
		t.Fatalf("decode compiled policy: %v", err)
	}
	filteredTeams := make([]policypkg.Team, 0, len(compiled.RBAC.Teams))
	for _, team := range compiled.RBAC.Teams {
		if team.Slug != policypkg.ApprovalManagersTeam {
			filteredTeams = append(filteredTeams, team)
		}
	}
	compiled.RBAC.Teams = filteredTeams
	blobWithoutManagers, err := json.Marshal(compiled)
	if err != nil {
		t.Fatalf("marshal compiled policy without managers: %v", err)
	}
	if _, err := fx.db.ExecContext(ctx, `UPDATE compiled_policies SET policy_blob_json = ? WHERE project_id = ?`, string(blobWithoutManagers), project.ID); err != nil {
		t.Fatalf("store compiled policy without managers: %v", err)
	}
	before = captureApprovalState(t, fx, project.ID, project.ConfigRepoID)
	resolved, err = fx.service.EffectiveApprovalPolicy(ctx, owner, project.Slug)
	if err != nil {
		t.Fatalf("EffectiveApprovalPolicy owners-only fallback: %v", err)
	}
	if resolved.Team != "" || resolved.Needed != 1 || !resolved.AskAgain || !resolved.Defaulted ||
		resolved.Reason != policypkg.ApprovalPolicyFallbackReason {
		t.Fatalf("unexpected owners-only fallback: %+v", resolved)
	}
	assertState("owners-only fallback", before)
}

func TestEffectiveApprovalPolicyMissingCompiledPolicyIsReadOnlyFallback(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	project := ownedProject(t, fx, owner, "nocopisy", "private")
	ctx := context.Background()
	if _, err := fx.db.ExecContext(ctx, `DELETE FROM compiled_policies WHERE project_id = ?`, project.ID); err != nil {
		t.Fatalf("delete compiled policy: %v", err)
	}
	before := captureApprovalState(t, fx, project.ID, project.ConfigRepoID)
	if before.compiledExists {
		t.Fatal("compiled policy should be absent")
	}
	resolved, err := fx.service.EffectiveApprovalPolicy(ctx, owner, project.Slug)
	if err != nil {
		t.Fatalf("EffectiveApprovalPolicy missing compiled policy: %v", err)
	}
	if resolved.Team != "" || resolved.Needed != 1 || !resolved.AskAgain || !resolved.Defaulted ||
		resolved.Reason != policypkg.ApprovalPolicyFallbackReason {
		t.Fatalf("unexpected missing-policy fallback: %+v", resolved)
	}
	after := captureApprovalState(t, fx, project.ID, project.ConfigRepoID)
	if after != before {
		t.Fatalf("missing-policy fallback mutated state: before=%+v after=%+v", before, after)
	}
}

func TestEffectiveApprovalPolicyRejectsCorruptCompiledPolicy(t *testing.T) {
	fx := newFixture(t)
	owner := rbacUser(t, fx, "owner")
	project := ownedProject(t, fx, owner, "corrupt", "private")
	ctx := context.Background()

	originalRow, err := fx.store.GetCompiledPolicy(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetCompiledPolicy initial: %v", err)
	}
	originalBlob := string(originalRow.PolicyBlob)

	cases := []struct {
		name    string
		corrupt func(context.Context) error
	}{
		{
			name: "invalid JSON",
			corrupt: func(ctx context.Context) error {
				_, err := fx.db.ExecContext(ctx, `UPDATE compiled_policies SET policy_blob_json = ? WHERE project_id = ?`, "{bad", project.ID)
				return err
			},
		},
		{
			name: "malformed approval fields",
			corrupt: func(ctx context.Context) error {
				var compiled policypkg.CompiledPolicy
				if err := json.Unmarshal([]byte(originalBlob), &compiled); err != nil {
					return err
				}
				invalid := 4
				compiled.Workflows.Approval.Needed = &invalid
				blob, err := json.Marshal(compiled)
				if err != nil {
					return err
				}
				_, err = fx.db.ExecContext(ctx, `UPDATE compiled_policies SET policy_blob_json = ? WHERE project_id = ?`, string(blob), project.ID)
				return err
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := fx.db.ExecContext(ctx, `UPDATE compiled_policies SET policy_blob_json = ? WHERE project_id = ?`, originalBlob, project.ID); err != nil {
				t.Fatalf("restore compiled policy: %v", err)
			}
			if err := tc.corrupt(ctx); err != nil {
				t.Fatalf("corrupt compiled policy: %v", err)
			}
			before := captureApprovalState(t, fx, project.ID, project.ConfigRepoID)
			resolved, err := fx.service.EffectiveApprovalPolicy(ctx, owner, project.Slug)
			if err == nil {
				t.Fatalf("expected corrupt policy error, got resolution %+v", resolved)
			}
			if model.Code(err) != "storage_failed" {
				t.Fatalf("corrupt policy error code = %q, want storage_failed (err=%v)", model.Code(err), err)
			}
			after := captureApprovalState(t, fx, project.ID, project.ConfigRepoID)
			if after != before {
				t.Fatalf("corrupt policy resolution mutated state: before=%+v after=%+v", before, after)
			}
		})
	}
}
