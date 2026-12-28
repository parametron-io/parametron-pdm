# ADR 0014: Workflow Engine for Repository Lifecycle and Issue/PR Automation

- Status: Accepted
- Date: 2026-12-25

## Context

Phase 2 task #18 executes compiled `.parametron/workflows/repo-lifecycle.yaml`
and `workflows/issues-pr.yaml`: events, guards, and actions governing repository
metadata lifecycle and Issue/PR automation without a CI runner, while never
widening RBAC/visibility ceilings.

## Decision

- **Rules and deterministic ordering:** Compiled rules preserve YAML rule order
  and are evaluated in that order for each matching event; conditions (`when`)
  are checked against evolving working metadata/fields, so earlier actions are
  visible to later rules deterministically. Actions execute in declared order.
  Each applied rule records `workflow.rule_applied` with workflow, rule, event,
  and ordered action descriptors; each failed guard records
  `workflow.guard_failed` and returns `409 workflow_guard_failed` with details
  `workflow`, `event`, `rule`, `guard`, `failedGuards`, and guard details
  (rule context).
- **Events:** `repo.first_checkin` fires after the first default-branch
  check-in commit (`locks_empty` excludes locks owned by the triggering actor
  so the actor's check-out lock does not block the event; failures are audited
  without failing the check-in). `manual.transition` fires when
  `PATCH /api/v1/repos/{r}/metadata` changes `status`: rules match the
  pre-transition metadata (with explicit non-status patch fields applied);
  guard failures abort with no metadata writes; if no rule applies or the
  resulting status mismatches the requested status, `409
  workflow_transition_not_allowed` is returned. `pr.approved` fires on approved
  PR reviews against repo lifecycle rules, evaluated before storing the review
  (guard failure prevents approval) with actions committed after review
  storage. `issue.opened`, `issue.field_changed`,
  `issue.sub_issues_completed`, `pr.opened`, `pr.review_submitted`,
  `pr.ci_completed`, and `pr.merged` evaluate issues-pr rules.
  `issue.sub_issues_completed` fires on a parent when its last open sub-issue
  closes; `pr.merged` rules are evaluated as pre-merge guards blocking PR
  release; `pr.ci_completed` runs best-effort when a runner job linked to a PR
  completes.
- **Guards:** `locks_empty` checks active non-expired locks (with the
  first-checkin actor exclusion above); `ci_passed` is opt-in and requires the
  latest job for the PR WorkItem (falling back to the latest repository job) to
  have status `passed`; the default repository workflow template does not
  include `ci_passed`, so runnerless projects can transition without a job;
  `metadata_required` requires every required
  `metadata/repo.yaml` field to have a non-empty effective value;
  `blocking-issues-closed` fails when any related `blocks` issue is not
  `closed`; `sub-issues-completed` fails when outgoing related `sub_issue`
  children are not `closed`/`released`. Workflow state narrowing (`done`
  read-only, `in-revision` team hiding) remains derived from persisted
  metadata by the compiled policy and can only narrow, never widen, RBAC or
  visibility ceilings; admin bypass and existing RBAC checks remain
  authoritative.
- **Actions:** Repo rules apply `set-repo-metadata` (schema-validated values
  persisted in `repo_metadata_values` with `repo.metadata_changed` audit),
  `set-repo-readonly`, and `hide-repo-from-teams` (narrowing derived from the
  co-located status transition). Issue/PR rules apply `set-work-item-field`
  (schema-validated typed fields including `card_status`/`priority` persisted
  through WorkItem metadata values with `issue/pr.field_changed` workflow
  domain events) and `assign-reviewer` (selects the first team member by
  ascending user id deterministically, writes the `assignee` user field, and
  emits `issue/pr.reviewer_assigned`). Workflow field updates also emit
  standard domain events with `source:"workflow"` and rule name for later
  notification integration.
- **Repository metadata API:** `PATCH /api/v1/repos/{r}/metadata` (and `GET`
  for effective values) validates flat or `{"fields": {...}}` payloads against
  `metadata/repo.yaml` (unknown field, invalid value/option/reference, missing
  required → `400 invalid_repo_metadata` diagnostics; null resets to schema
  default). Requires `repo:write` ignoring read-only narrowing (config repos
  also `policy:admin`). Status transitions run manual.transition rules,
  persist only changed values sorted by key, and record
  `repo.metadata_changed` plus `workflow.rule_applied` audit events.
- **Compile-time validation:** Existing policy compiler validation rejects
  unknown events, guards, actions, and repo/work-item fields/options/team
  references and preserves deterministic ordering; #18 adds coverage tests for
  unknown actions/guards/fields in both workflows.
- **Config repositories:** The repo-lifecycle first-checkin event is skipped
  for `.parametron` bootstrap/commits so policy repository itself is not
  treated as a product lifecycle repo; config PR gating from #17 stays intact.

## Consequences

- Repository lifecycle and Issue/PR automation runs deterministically inside
  PDM with auditable guard/action evidence and no external runner.
- Distinct errors (`workflow_guard_failed` 409 with rule context,
  `workflow_transition_not_allowed` 409, `invalid_repo_metadata` 400,
  `workflow_action_failed` 409) make policy rejections stable for clients.
- Effective metadata and typed field changes are persisted atomically through
  existing store helpers and remain visible to RBAC narrowing and API reads.

## Boundaries and follow-ups

- Generic external CI triggers/job definitions and shell/container executors
  remain out of scope; `pr.ci_completed` is driven by existing runner job
  completion.
- Project Manager Board/Table/Roadmap views, arbitrary scripts, and custom
  expressions outside the declared action/guard vocabulary are out of scope.
- Notification delivery consumes the emitted domain events in task #19.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [ADR 0008: Config Repository and Policy Compiler](0008-config-repository-and-policy-compiler.md)
- [ADR 0009: Declarative RBAC](0009-declarative-rbac-and-effective-permissions.md)
- [ADR 0012: WorkItem Core](0012-workitem-core-issues.md)
- [ADR 0013: Pull Request Lifecycle](0013-pull-request-lifecycle-and-hybrid-merge.md)
