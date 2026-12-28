# ADR 0044: Unified Pull Request Mergeability and Release Readiness Evaluation

- Status: Accepted
- Date: 2026-12-28

## Context

PR detail needed an authoritative "can this merge, and why not" checklist for
Studio without duplicating release rules, while release itself must re-check
everything under branch locks. Reads must never mutate refs, PR state,
metadata, audit, notifications, or merged objects, and list responses must not
compute conflicts or mergeability.

## Decision

- `GetPullRequest` attaches a `mergeability` object only to open PR detail
  responses: `mergeable` plus ordered `blockers` (`code`, `message`, `details`).
  Closed/released PRs omit mergeability; `ListPullRequests` never computes or
  returns mergeability/conflicts.
- One shared read-only evaluator (`evaluateMergeReadiness`) computes all
  blockers in fixed order: `repository_archived`/`project_archived` (details
  identify `source: repository|project`), `repository_read_only`, `forbidden`
  (viewer merge permission), `branch_not_found`, `branch_in_use`,
  `changes_requested_blocked`, `approval_required`, `workflow_guard_failed`
  (every matching failed issues-pr rule then every matching failed
  repo-lifecycle rule as separate blockers; failed-rule actions are never
  applied), `merge_conflict`. `ReleasePullRequest` first checks repository
  visibility and underlying merge permission before reading the PR or taking
  branch locks (so unauthorized callers get `forbidden` for open, merged, and
  missing PR numbers alike), then acquires sorted source/target branch locks,
  re-reads repo/project/access, compiled policy, and PR under locks, repeats
  the access check, calls the same evaluator, and returns the first blocker's
  error code/message/details; successful release uses the same evaluation
  outcome/guard results.
- Viewer-specific merge permission is a blocker (`forbidden` with missing and
  required permissions) while every PR-readable viewer can see all blockers.
  Read-only lifecycle state and archived repositories/projects return distinct
  `repository_read_only` / `repository_archived` / `project_archived` blockers
  and release errors with archive source. Reviewer eligibility for approvals
  and changes-requested blockers ignores archived and read-only lifecycle
  state (`allowsIgnoringLifecycle`, using full permissions), so valid approvals
  remain valid and outstanding changes-requested requests never disappear in
  archived projects, archived repositories, or done read-only repositories;
  merge itself remains blocked by that state. Workflow guard blockers include
  workflow, event, rule, guard, `failedGuards`, and guard-specific details;
  `locks_empty` includes active lock path, ownerId, ownerUsername,
  lockGroupId, and expiry context. Config-repo approval blockers report real
  `staleApprovals` and `ineligibleApprovals`.
- Conflict detection happens via the same hybrid-merge planner with merged
  object writes disabled on reads; conflict entries include
  `resolvable_by_resolution` and `resolution_options`, and blocker details mark
  resolution availability. Release with a valid resolution uses the same
  evaluator with input resolution so resolvable conflicts do not block.
- Workflow evaluation supports guard-failure audit dry-run and collects every
  matching failed rule while skipping that rule's actions; mergeability reads
  write no audit/notification/ref/PR/metadata/object state. Release records
  `workflow.guard_failed` only for the returned workflow blocker.

## Consequences

- Mergeability and release can never drift into two rule sets.
- Studio can render blockers from detail responses; unauthorized viewers see
  why they cannot merge without blocking them from reading the PR, and
  archived/read-only lifecycle state no longer hides real approval or
  changes-requested status.
