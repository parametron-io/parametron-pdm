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
  blockers in fixed order: `repository_archived`, `repository_read_only`,
  `forbidden` (viewer merge permission), `branch_not_found`, `branch_in_use`,
  `changes_requested_blocked`, `approval_required`, `workflow_guard_failed`
  (issues-pr then repo-lifecycle), `merge_conflict`. `ReleasePullRequest`
  acquires sorted source/target branch locks, re-reads repo/project/access,
  compiled policy, and PR under locks, calls the same evaluator, and returns
  the first blocker's error code/message/details; successful release uses the
  same evaluation outcome/guard results.
- Viewer-specific merge permission is a blocker (`forbidden` with missing and
  required permissions) while every PR-readable viewer can see all blockers.
  Read-only lifecycle state and archived repositories return distinct
  `repository_read_only` / `repository_archived` blockers and release errors.
  Workflow guard blockers include workflow, event, rule, guard, `failedGuards`,
  and guard-specific details; `locks_empty` includes active lock paths/owner/
  expiry context. Config-repo approval blockers report real `staleApprovals`
  and `ineligibleApprovals`.
- Conflict detection happens via the same hybrid-merge planner with merged
  object writes disabled on reads; conflict entries include
  `resolvable_by_resolution` and `resolution_options`, and blocker details mark
  resolution availability. Release with a valid resolution uses the same
  evaluator with input resolution so resolvable conflicts do not block.
- Workflow evaluation supports guard-failure audit dry-run; mergeability reads
  write no audit/notification/ref/PR/metadata/object state. Release records
  `workflow.guard_failed` only for the returned workflow blocker.

## Consequences

- Mergeability and release can never drift into two rule sets.
- Studio can render blockers from detail responses; unauthorized viewers see
  why they cannot merge without blocking them from reading the PR.
