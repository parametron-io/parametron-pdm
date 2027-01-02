package service_test

import (
	"context"
	"strings"
	"testing"

	"parametron/internal/pdm/service"
)

func TestRunnerCredentialAuditsIncludeRunnerName(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	name := "credential-search-runner"
	runner := registerTestRunner(t, fx, "runner-token", service.RunnerRegistrationInput{
		Name: name, OS: "linux", EngineVersion: "dev", Adapters: []string{"freecad"},
		LicenseSlots: 1, Scope: "global",
	})
	if _, err := fx.service.RotateRunnerCredential(ctx, fx.user, runner.ID, "rotated", apiMeta()); err != nil {
		t.Fatalf("RotateRunnerCredential: %v", err)
	}
	if _, err := fx.service.RevokeRunnerCredentials(ctx, fx.user, runner.ID, apiMeta()); err != nil {
		t.Fatalf("RevokeRunnerCredentials: %v", err)
	}
	rows, err := fx.db.QueryContext(ctx,
		`SELECT action, COALESCE(metadata_json, '') FROM audit_events
		 WHERE action IN ('runner.credential_issued', 'runner.credential_rotated', 'runner.credential_revoked')`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var action, metadata string
		if err := rows.Scan(&action, &metadata); err != nil {
			t.Fatal(err)
		}
		seen[action] = true
		if !strings.Contains(metadata, `"name":"`+name+`"`) {
			t.Fatalf("audit %s missing runner name: %s", action, metadata)
		}
	}
	for _, action := range []string{"runner.credential_issued", "runner.credential_rotated", "runner.credential_revoked"} {
		if !seen[action] {
			t.Fatalf("missing audit action %s", action)
		}
	}
}
