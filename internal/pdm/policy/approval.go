package policy

import (
	"errors"
	"strings"
)

const (
	// ApprovalPolicyFallbackReason is the stable reason returned when an
	// effective approval policy had to use the legacy compatibility default.
	ApprovalPolicyFallbackReason = "approval_policy_defaulted"
	// ApprovalManagersTeam is the built-in reviewers team used by the
	// compatibility default when it exists in compiled RBAC.
	ApprovalManagersTeam = "managers"
)

// ErrInvalidCompiledPolicy reports a compiled policy that cannot be safely
// interpreted for approval resolution.
var ErrInvalidCompiledPolicy = errors.New("compiled policy is invalid")

// EffectiveApprovalPolicy is the resolved approval requirement for a project.
// Team is the fallback/review team; an empty Team with Defaulted=true means
// only project owners may approve because the managers team is unavailable.
type EffectiveApprovalPolicy struct {
	Team      string `json:"team"`
	Needed    int    `json:"needed"`
	AskAgain  bool   `json:"ask_again"`
	Defaulted bool   `json:"defaulted"`
	Reason    string `json:"reason,omitempty"`
}

// ResolveEffectiveApprovalPolicy resolves the approval settings from a compiled
// policy snapshot without mutating any state. A nil compiled policy (project
// has no compiled snapshot yet) and a compiled policy without an approval
// section use the deterministic compatibility default (needed 1, ask_again
// true, managers team when present, otherwise owners only). Invalid compiled
// data returns an error and never silently resolves to zero approvals.
func ResolveEffectiveApprovalPolicy(compiled *CompiledPolicy) (EffectiveApprovalPolicy, error) {
	if compiled == nil {
		return fallbackApprovalPolicy(""), nil
	}
	if strings.TrimSpace(compiled.SchemaVersion) == "" {
		return EffectiveApprovalPolicy{}, ErrInvalidCompiledPolicy
	}
	if compiled.Workflows.Approval == nil {
		team := ""
		if compiledTeamExists(compiled, ApprovalManagersTeam) {
			team = ApprovalManagersTeam
		}
		return fallbackApprovalPolicy(team), nil
	}
	approval := compiled.Workflows.Approval
	if strings.TrimSpace(approval.Team) == "" || approval.Needed == nil || approval.AskAgain == nil {
		return EffectiveApprovalPolicy{}, ErrInvalidCompiledPolicy
	}
	if *approval.Needed < 0 || *approval.Needed > 3 {
		return EffectiveApprovalPolicy{}, ErrInvalidCompiledPolicy
	}
	if !compiledTeamExists(compiled, approval.Team) {
		return EffectiveApprovalPolicy{}, ErrInvalidCompiledPolicy
	}
	return EffectiveApprovalPolicy{
		Team:      approval.Team,
		Needed:    *approval.Needed,
		AskAgain:  *approval.AskAgain,
		Defaulted: false,
	}, nil
}

func compiledTeamExists(compiled *CompiledPolicy, slug string) bool {
	for _, team := range compiled.RBAC.Teams {
		if team.Slug == slug {
			return true
		}
	}
	return false
}

func fallbackApprovalPolicy(team string) EffectiveApprovalPolicy {
	return EffectiveApprovalPolicy{
		Team:      team,
		Needed:    1,
		AskAgain:  true,
		Defaulted: true,
		Reason:    ApprovalPolicyFallbackReason,
	}
}
