package service

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
)

// UpdateRepositoryMetadataInput is the API input for PATCH repository metadata.
type UpdateRepositoryMetadataInput struct {
	Fields map[string]json.RawMessage `json:"fields"`
}

// RepositoryMetadata is the effective repository metadata response.
type RepositoryMetadata struct {
	RepoID int64                      `json:"repo_id"`
	Fields map[string]json.RawMessage `json:"fields"`
}

// GetRepositoryMetadata returns effective repository metadata (schema
// defaults overlaid by stored values).
func (s *Service) GetRepositoryMetadata(ctx context.Context, actor model.User, repoID int64) (RepositoryMetadata, error) {
	repo, project, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return RepositoryMetadata{}, err
	}
	if !decision.allows(PermissionRepoRead) {
		return RepositoryMetadata{}, model.ErrForbidden
	}
	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		return RepositoryMetadata{}, wrapPolicyStorageError(err)
	}
	effective, err := s.loadEffectiveRepoMetadata(ctx, repo.ID, compiled)
	if err != nil {
		return RepositoryMetadata{}, err
	}
	return RepositoryMetadata{RepoID: repo.ID, Fields: effective}, nil
}

// UpdateRepositoryMetadata validates and applies repository metadata updates
// against metadata/repo.yaml fields and evaluates manual.transition workflow
// rules, guards, and actions. Audit events repo.metadata_changed and
// workflow.rule_applied/workflow.guard_failed are recorded.
func (s *Service) UpdateRepositoryMetadata(
	ctx context.Context,
	actor model.User,
	repoID int64,
	input UpdateRepositoryMetadataInput,
	meta RequestMeta,
) (RepositoryMetadata, error) {
	repo, project, decision, err := s.repoAccessForID(ctx, actor, repoID)
	if err != nil {
		return RepositoryMetadata{}, err
	}
	if decision.Archived {
		return RepositoryMetadata{}, decision.archivedError()
	}
	if !decision.allowsIgnoringReadOnly(PermissionRepoWrite) {
		return RepositoryMetadata{}, model.ErrForbidden
	}
	if repo.IsConfigRepo && !decision.allows(PermissionPolicyAdmin) {
		return RepositoryMetadata{}, model.ErrForbidden
	}
	if len(input.Fields) == 0 {
		return RepositoryMetadata{}, model.NewError("invalid_request", "at least one metadata field is required")
	}
	compiled, err := s.loadCompiledPolicy(ctx, project.ID)
	if err != nil {
		return RepositoryMetadata{}, wrapPolicyStorageError(err)
	}
	wctx := workItemContext{repo: repo, project: project, compiled: compiled, access: decision}
	stored, err := s.store.GetRepoMetadataValues(ctx, repo.ID)
	if err != nil {
		return RepositoryMetadata{}, model.NewError("storage_failed", "load repository metadata failed")
	}
	current := s.effectiveRepoMetadata(compiled, stored)
	working := copyRawMap(current)
	teams := make(map[string]struct{}, len(compiled.RBAC.Teams))
	for _, team := range compiled.RBAC.Teams {
		teams[team.Slug] = struct{}{}
	}
	diagnostics := make([]model.WorkItemFieldDiagnostic, 0)
	keys := make([]string, 0, len(input.Fields))
	for key := range input.Fields {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		field, known := repoMetadataField(compiled, key)
		if !known {
			diagnostics = append(diagnostics, model.WorkItemFieldDiagnostic{
				Field: key, Code: "unknown_field", Message: "field is not defined in metadata/repo.yaml",
			})
			continue
		}
		raw := input.Fields[key]
		if len(raw) == 0 || string(raw) == "null" {
			if field.Default != nil {
				canonical, err := json.Marshal(field.Default)
				if err != nil {
					return RepositoryMetadata{}, model.NewError("storage_failed", "encode default metadata value failed")
				}
				working[key] = canonical
			} else {
				delete(working, key)
			}
			continue
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			diagnostics = append(diagnostics, model.WorkItemFieldDiagnostic{
				Field: key, Code: "invalid_value", Message: "value must be valid JSON",
			})
			continue
		}
		diag, err := s.validateWorkItemFieldValue(ctx, wctx, field, value, teams)
		if err != nil {
			return RepositoryMetadata{}, err
		}
		if diag != nil {
			diagnostics = append(diagnostics, *diag)
			continue
		}
		canonical, err := json.Marshal(value)
		if err != nil {
			diagnostics = append(diagnostics, model.WorkItemFieldDiagnostic{
				Field: key, Code: "invalid_value", Message: "value cannot be encoded",
			})
			continue
		}
		working[key] = canonical
	}
	for _, field := range compiled.Metadata.Repo.Fields {
		if !field.Required {
			continue
		}
		raw, ok := working[field.Key]
		if !ok || len(raw) == 0 || string(raw) == "null" {
			diagnostics = append(diagnostics, model.WorkItemFieldDiagnostic{
				Field: field.Key, Code: "missing_required", Message: "required field is missing",
			})
		}
	}
	if len(diagnostics) > 0 {
		sort.SliceStable(diagnostics, func(i, j int) bool {
			if diagnostics[i].Field != diagnostics[j].Field {
				return diagnostics[i].Field < diagnostics[j].Field
			}
			if diagnostics[i].Code != diagnostics[j].Code {
				return diagnostics[i].Code < diagnostics[j].Code
			}
			return diagnostics[i].Message < diagnostics[j].Message
		})
		return RepositoryMetadata{}, model.NewErrorWithDetails("invalid_repo_metadata", "repository metadata is invalid", map[string]any{
			"diagnostics": diagnostics,
		})
	}
	now := time.Now().UTC()
	statusBefore := rawStringValue(current["status"])
	statusAfter := rawStringValue(working["status"])
	_, statusProvided := input.Fields["status"]
	statusChanged := statusProvided && !jsonRawEqual(current["status"], working["status"])
	ruleEvents := []audit.Event{}
	finalWorking := working
	if statusChanged {
		// Rules evaluate conditions against pre-transition metadata with
		// explicit non-status fields applied; actions drive the new state.
		ruleWorking := copyRawMap(current)
		for _, key := range keys {
			if key == "status" {
				continue
			}
			raw, ok := working[key]
			if !ok || len(raw) == 0 || string(raw) == "null" {
				delete(ruleWorking, key)
			} else {
				ruleWorking[key] = append(json.RawMessage(nil), raw...)
			}
		}
		applied, events, err := s.evaluateRepoWorkflowRules(ctx, wctx, "manual.transition", ruleWorking, actor, meta, now, false, nil, true)
		if err != nil {
			return RepositoryMetadata{}, err
		}
		if len(applied) == 0 {
			return RepositoryMetadata{}, model.NewErrorWithDetails("workflow_transition_not_allowed", "repository metadata transition is not allowed by compiled workflow rules", map[string]any{
				"from": statusBefore, "to": statusAfter,
			})
		}
		resulting := rawStringValue(ruleWorking["status"])
		if resulting != statusAfter {
			return RepositoryMetadata{}, model.NewErrorWithDetails("workflow_transition_not_allowed", "repository metadata transition does not match compiled workflow transition", map[string]any{
				"from": statusBefore, "requested": statusAfter, "resulting": resulting,
			})
		}
		finalWorking = ruleWorking
		ruleEvents = events
	}
	if err := s.commitRepoMetadataChanges(ctx, repo, current, finalWorking, ruleEvents, actor.ID, meta, now); err != nil {
		return RepositoryMetadata{}, err
	}
	return RepositoryMetadata{RepoID: repo.ID, Fields: finalWorking}, nil
}

// decodeStatusString is a small helper for status comparisons.
func decodeStatusString(raw json.RawMessage) string {
	return strings.TrimSpace(rawStringValue(raw))
}
