# ADR 0035: Repository Approval Policy Schema

- Status: Accepted
- Date: 2026-12-28

## Context

The Step 1 PR-rule work needs a project-owned declaration for how many
approvals a pull request requires, which team reviews it, and whether a new
check-in invalidates prior approvals. Policy compilation currently has no
`approval` schema, so consumers cannot read the requirement from compiled
policy and Studio must not compute it.

## Decision

- `workflows/repo-lifecycle.yaml` accepts an optional `approval` object:
  ```yaml
  approval:
    team: managers
    needed: 1
    ask_again: true
  ```
- `team` must name a team declared in `rbac/teams.yaml`; `needed` is an
  integer from 0 through 3; `ask_again` is a boolean. All three values are
  required when the section is present. Unknown fields and malformed values
  produce deterministic validation diagnostics at `approval.*` paths.
- The section is compiled into `CompiledPolicy.workflows.approval` with
  canonical fields `team`, `needed`, and `ask_again`; an absent section
  compiles as absent so later compatibility work can distinguish migrated and
  legacy projects.
- New projects bootstrap the default template with
  `team: managers`, `needed: 1`, and `ask_again: true`.
- Runtime approval enforcement, legacy-policy compatibility fallback, and
  approval settings APIs are separate tasks; this decision only defines the
  schema and compiled representation.

## Consequences

- Policy validation rejects invalid approval declarations before commit and
  preserves the last working compiled policy through existing degraded-policy
  behavior.
- Compiled PDM policy is the source of truth for later PR merge checks and
  mergeability reporting.
