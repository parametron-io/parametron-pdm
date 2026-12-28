# ADR 0039: Default-Branch Direct Check-In Guard

- Status: Accepted
- Date: 2026-12-28

## Context

The approval policy defines approvals on pull requests, but direct check-in to
the default branch bypassed the PR flow. Normal repositories need to reject
direct default-branch check-ins whenever the effective approval policy
requires at least one approval, while preserving empty-repository bootstrapping,
`needed: 0`, non-default branch flows, config-repository behavior, and
idempotent replay.

## Decision

- In `Service.Checkin`, after acquiring the per-`(repo, branch)` lock and
  re-reading the branch head, normal repositories reject direct default-branch
  check-in with stable code `default_branch_checkin_blocked` (HTTP 409) when
  the repository has an existing default-branch commit and the effective
  approval policy (resolved from the `#72` read-only resolver, including the
  `needed: 1` compatibility fallback for legacy/no-approval-section policies)
  requires `needed >= 1`.
- Unreadable/corrupt effective policy returns an error and never resolves to
  zero approvals. Details include deterministic `repoId`, `branch`,
  `defaultBranch`, `needed`, `defaulted`, and fallback `reason` when present.
- Empty-repository first check-in (unborn default branch) is allowed regardless
  of `needed`; concurrent first check-ins serialize on the branch lock so
  exactly one succeeds and the loser observes the committed branch and is
  rejected when `needed >= 1`. Non-default branch check-ins and `needed: 0`
  remain allowed. Config repositories keep `config_repo_pr_required`.
- The guard runs after the existing completed-intent replay check, so a
  previously completed check-in replayed with the same idempotency key and
  request hash returns the original result. Rejection happens before quota
  reservation, intent creation, commit construction, ref updates, and audit
  emission, preserving refs/locks/intents.

## Consequences

- Direct default-branch writes cannot bypass PR approval requirements.
- Remaining default-branch write paths are authorized PR release merges,
  initial/bootstrap creation, and fork cloning; branch create/delete continue to
  protect the default branch.
