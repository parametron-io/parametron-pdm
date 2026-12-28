package httpapi

import (
	"context"
	"encoding/json"
	"testing"

	"parametron/internal/pdm/policy"
)

// allowDirectDefaultBranchForAPI is a fixture helper for unrelated HTTP tests
// that seed multiple commits directly on the default branch. It sets needed: 0
// in compiled policy; approval enforcement tests keep the default needed >= 1.
func allowDirectDefaultBranchForAPI(t *testing.T, env testEnv, projectSlug string) {
	t.Helper()
	ctx := context.Background()
	var projectID int64
	if err := env.db.QueryRowContext(ctx, `SELECT id FROM projects WHERE slug = ?`, projectSlug).Scan(&projectID); err != nil {
		t.Fatalf("load fixture project %q: %v", projectSlug, err)
	}
	var blob []byte
	if err := env.db.QueryRowContext(ctx, `SELECT policy_blob_json FROM compiled_policies WHERE project_id = ?`, projectID).Scan(&blob); err != nil {
		t.Fatalf("load compiled policy for fixture project %q: %v", projectSlug, err)
	}
	var compiled policy.CompiledPolicy
	if err := json.Unmarshal(blob, &compiled); err != nil {
		t.Fatalf("decode compiled policy for fixture project %q: %v", projectSlug, err)
	}
	needed := 0
	askAgain := true
	if compiled.Workflows.Approval == nil {
		compiled.Workflows.Approval = &policy.ApprovalPolicy{}
	}
	compiled.Workflows.Approval.Needed = &needed
	compiled.Workflows.Approval.AskAgain = &askAgain
	updated, err := json.Marshal(compiled)
	if err != nil {
		t.Fatalf("encode compiled policy for fixture project %q: %v", projectSlug, err)
	}
	if _, err := env.db.ExecContext(ctx, `UPDATE compiled_policies SET policy_blob_json = ? WHERE project_id = ?`, string(updated), projectID); err != nil {
		t.Fatalf("update compiled policy for fixture project %q: %v", projectSlug, err)
	}
}
