package policy

import (
	"errors"
	"testing"
)

func intPtr(value int) *int    { return &value }
func boolPtr(value bool) *bool { return &value }

func approvalFixtures() *CompiledPolicy {
	return &CompiledPolicy{
		SchemaVersion: CompiledSchemaVersion,
		RBAC: RBACPolicy{Teams: []Team{
			{Slug: "mechanical", Name: "Mechanical"},
			{Slug: "managers", Name: "Managers"},
		}},
	}
}

func TestResolveEffectiveApprovalPolicyFallback(t *testing.T) {
	t.Run("no compiled policy", func(t *testing.T) {
		resolved, err := ResolveEffectiveApprovalPolicy(nil)
		if err != nil {
			t.Fatalf("ResolveEffectiveApprovalPolicy(nil): %v", err)
		}
		if resolved.Team != "" || resolved.Needed != 1 || !resolved.AskAgain || !resolved.Defaulted ||
			resolved.Reason != ApprovalPolicyFallbackReason {
			t.Fatalf("unexpected fallback resolution: %+v", resolved)
		}
	})

	t.Run("missing approval with managers team", func(t *testing.T) {
		resolved, err := ResolveEffectiveApprovalPolicy(approvalFixtures())
		if err != nil {
			t.Fatalf("ResolveEffectiveApprovalPolicy: %v", err)
		}
		if resolved.Team != "managers" || resolved.Needed != 1 || !resolved.AskAgain || !resolved.Defaulted ||
			resolved.Reason != ApprovalPolicyFallbackReason {
			t.Fatalf("unexpected managers fallback resolution: %+v", resolved)
		}
	})

	t.Run("missing approval without managers team", func(t *testing.T) {
		compiled := &CompiledPolicy{
			SchemaVersion: CompiledSchemaVersion,
			RBAC:          RBACPolicy{Teams: []Team{{Slug: "mechanical", Name: "Mechanical"}}},
		}
		resolved, err := ResolveEffectiveApprovalPolicy(compiled)
		if err != nil {
			t.Fatalf("ResolveEffectiveApprovalPolicy: %v", err)
		}
		if resolved.Team != "" || resolved.Needed != 1 || !resolved.AskAgain || !resolved.Defaulted ||
			resolved.Reason != ApprovalPolicyFallbackReason {
			t.Fatalf("unexpected owners-only fallback resolution: %+v", resolved)
		}
	})
}

func TestResolveEffectiveApprovalPolicyExplicit(t *testing.T) {
	cases := []struct {
		name     string
		team     string
		needed   int
		askAgain bool
	}{
		{"needed zero", "mechanical", 0, false},
		{"needed one", "managers", 1, true},
		{"needed three", "mechanical", 3, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			compiled := approvalFixtures()
			compiled.Workflows.Approval = &ApprovalPolicy{
				Team: tc.team, Needed: intPtr(tc.needed), AskAgain: boolPtr(tc.askAgain),
			}
			resolved, err := ResolveEffectiveApprovalPolicy(compiled)
			if err != nil {
				t.Fatalf("ResolveEffectiveApprovalPolicy: %v", err)
			}
			if resolved.Team != tc.team || resolved.Needed != tc.needed || resolved.AskAgain != tc.askAgain ||
				resolved.Defaulted || resolved.Reason != "" {
				t.Fatalf("unexpected explicit resolution: %+v", resolved)
			}
		})
	}
}

func TestResolveEffectiveApprovalPolicyRejectsInvalidCompiledPolicy(t *testing.T) {
	withApproval := func(approval *ApprovalPolicy) *CompiledPolicy {
		compiled := approvalFixtures()
		compiled.Workflows.Approval = approval
		return compiled
	}
	cases := []struct {
		name     string
		compiled *CompiledPolicy
	}{
		{"empty schema version", &CompiledPolicy{}},
		{"missing team", withApproval(&ApprovalPolicy{Needed: intPtr(1), AskAgain: boolPtr(true)})},
		{"empty team", withApproval(&ApprovalPolicy{Team: "  ", Needed: intPtr(1), AskAgain: boolPtr(true)})},
		{"unknown team", withApproval(&ApprovalPolicy{Team: "missing", Needed: intPtr(1), AskAgain: boolPtr(true)})},
		{"missing needed", withApproval(&ApprovalPolicy{Team: "managers", AskAgain: boolPtr(true)})},
		{"missing ask again", withApproval(&ApprovalPolicy{Team: "managers", Needed: intPtr(1)})},
		{"needed negative", withApproval(&ApprovalPolicy{Team: "managers", Needed: intPtr(-1), AskAgain: boolPtr(true)})},
		{"needed too high", withApproval(&ApprovalPolicy{Team: "managers", Needed: intPtr(4), AskAgain: boolPtr(true)})},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ResolveEffectiveApprovalPolicy(tc.compiled)
			if !errors.Is(err, ErrInvalidCompiledPolicy) {
				t.Fatalf("error = %v, want ErrInvalidCompiledPolicy", err)
			}
		})
	}
}
