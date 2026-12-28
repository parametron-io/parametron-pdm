package service_test

import (
	"context"
	"encoding/json"
	"testing"

	"parametron/internal/pdm/policy"
	"parametron/internal/pdm/storage"
)

// allowDirectDefaultBranchCheckinsForProject is a test fixture helper for
// legacy tests that intentionally seed multiple commits directly on the
// default branch while exercising unrelated behaviour. It sets the compiled
// approval policy to needed: 0; production enforcement tests keep needed >= 1.
func allowDirectDefaultBranchCheckinsForProject(t *testing.T, db *storage.DB, projectID int64) {
	t.Helper()
	ctx := context.Background()
	var blob []byte
	if err := db.QueryRowContext(ctx, `SELECT policy_blob_json FROM compiled_policies WHERE project_id = ?`, projectID).Scan(&blob); err != nil {
		t.Fatalf("load compiled policy for fixture project %d: %v", projectID, err)
	}
	var compiled policy.CompiledPolicy
	if err := json.Unmarshal(blob, &compiled); err != nil {
		t.Fatalf("decode compiled policy for fixture project %d: %v", projectID, err)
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
		t.Fatalf("encode compiled policy for fixture project %d: %v", projectID, err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE compiled_policies SET policy_blob_json = ? WHERE project_id = ?`, string(updated), projectID); err != nil {
		t.Fatalf("update compiled policy for fixture project %d: %v", projectID, err)
	}
}

func allowDirectDefaultBranchCheckinsForSlug(t *testing.T, db *storage.DB, slug string) {
	t.Helper()
	var projectID int64
	if err := db.QueryRowContext(context.Background(), `SELECT id FROM projects WHERE slug = ?`, slug).Scan(&projectID); err != nil {
		t.Fatalf("load fixture project slug %q: %v", slug, err)
	}
	allowDirectDefaultBranchCheckinsForProject(t, db, projectID)
}
