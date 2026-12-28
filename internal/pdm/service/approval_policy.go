package service

import (
	"context"
	"encoding/json"

	"parametron/internal/pdm/model"
	policypkg "parametron/internal/pdm/policy"
)

// EffectiveApprovalPolicy resolves the project's effective approval policy
// read-only. Missing compiled snapshots and legacy compiled policies without
// an approval section use the compatibility default; corrupt compiled policy
// data returns an error instead of treating the project as needing zero
// approvals.
func (s *Service) EffectiveApprovalPolicy(ctx context.Context, actor model.User, projectSlug string) (policypkg.EffectiveApprovalPolicy, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return policypkg.EffectiveApprovalPolicy{}, err
	}
	if !access.Visible {
		return policypkg.EffectiveApprovalPolicy{}, model.ErrForbidden
	}
	return s.effectiveApprovalPolicyForProject(ctx, project.ID)
}

func (s *Service) effectiveApprovalPolicyForProject(ctx context.Context, projectID int64) (policypkg.EffectiveApprovalPolicy, error) {
	compiledRow, err := s.store.GetCompiledPolicy(ctx, projectID)
	if err != nil {
		if model.Code(err) == "not_found" {
			return policypkg.ResolveEffectiveApprovalPolicy(nil)
		}
		return policypkg.EffectiveApprovalPolicy{}, model.NewError("storage_failed", "load compiled policy failed")
	}
	var compiled policypkg.CompiledPolicy
	if err := json.Unmarshal(compiledRow.PolicyBlob, &compiled); err != nil {
		return policypkg.EffectiveApprovalPolicy{}, model.NewError("storage_failed", "decode compiled policy failed")
	}
	resolved, err := policypkg.ResolveEffectiveApprovalPolicy(&compiled)
	if err != nil {
		return policypkg.EffectiveApprovalPolicy{}, model.NewError("storage_failed", "compiled approval policy is invalid")
	}
	return resolved, nil
}
