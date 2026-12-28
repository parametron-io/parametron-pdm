# ADR 0038: Approval Policy Enforcement and Last Check-In Actor Exclusion

- Status: Accepted
- Date: 2026-12-28

## Context

ADR 0035/0036 defined the approval policy schema and legacy compatibility
resolver, while ADR 0037 established the PR-author self-approval ban and the
sole `.parametron` policy-admin exception. Merge release did not yet enforce
the effective approval requirement on normal repositories or exclude the actor
who most recently checked in on the PR source branch from supplying the
approval for their own change.

## Decision

- `ReleasePullRequest` evaluates approvals after acquiring source/target branch
  locks and resolving the exact `sourceHead`/`targetHead` under those locks.
  Normal repositories use `Service`'s effective approval policy resolver
  (`approval` section or `approval_policy_defaulted` compatibility fallback).
- Required approvals are counted from each reviewer's latest non-`commented`
  decision, one per distinct reviewer. Reviewer eligibility is evaluated at
  merge time: the reviewer must currently have `repo:approve` and currently be
  a project owner or member of the configured approval team (owners only for
  the managed fallback when `managers` is absent); disabled reviewers and
  instance-admin-only users are not eligible. PR authors are excluded.
- The actor recorded by PDM's `checkin_intents` for the latest committed
  check-in on the PR source branch is excluded from counted approvals for both
  normal and `.parametron` PRs (source records are used, never Git author
  metadata). The `.parametron` sole active policy-admin exception still allows
  that admin's own current-head approval with `solePolicyAdminException` audit
  metadata. When `needed: 0`, normal-repository approval requirements are
  satisfied without review and the last-check-in ineligibility does not block
  merge.
- With `ask_again: true`, a counted approval must reference the current source
  head; with `ask_again: false`, an approval on current source history remains
  valid. Findings are recomputed against the live policy at merge time.
  `.parametron` config PRs keep their policy-admin requirement (at least one,
  or the effective `needed` when higher), current-head approval rule, and sole
  policy-admin exception.
- Failed release returns `approval_required` with structured details:
  `required`, `valid`, `missing`, `staleApprovals`, `ineligibleApprovals`, and
  fallback `defaulted`/`reason` when applicable.

## Consequences

- Approval requirements cannot be bypassed by changing policy after opening a
  PR, by stale reviews, or by a different admin checking in and approving their
  own change.
- Normal repositories now enforce the same project approval policy displayed
  later by mergeability APIs, while config-repository security gating remains.
