# ADR 0046: Atomic New-Branch Creation During Checkout

- Status: Accepted
- Date: 2026-12-28

## Context

`mechanical`-role actors have `repo:checkout` but not `repo:write`. They need
to create a feature branch as part of a checkout without weakening standalone
`POST /branches` (which still requires `repo:write`). Branch ref creation and
file-lock acquisition must behave as one operation: a lock failure must not
leave a newly created branch behind, and branch creation failure must not leak
locks.

## Decision

- `POST /api/v1/repos/{repo}/checkout` accepts optional `create_branch: true`
  with `branch` naming the new branch and optional `start_point` (branch name
  or commit SHA; defaults to the default-branch head). `CheckoutInput` exposes
  matching `create_branch` and `start_point` JSON fields.
- Creating a branch through checkout authorizes only `repo:checkout` (no
  `repo:write` requirement); existing-branch checkout and standalone
  `POST /branches` permission contracts are unchanged. Read-only actors,
  archived repositories/projects, and read-only lifecycle states are rejected
  before any branch or lock mutation.
- Validation order: validate scope/paths, branch name, pending-merge name
  safety under the per-branch lock, existing branch/ref-namespace conflict
  check (exact or prefix m1 vs m1/sub; returns `branch_exists` with
  `conflictingBranch` details), and start point before acquiring locks. Locks
  are then acquired atomically first (existing lock conflict behavior); only
  after successful lock acquisition is the branch ref created under the same
  per-branch lock. Branch creation failures release the acquired lock group
  immediately; post-branch failures (result assembly or audit write) roll back
  the branch ref (`createdBranch` rollback path) and release locks.
- With `partial=true`, branch creation requires at least one requested path to
  be locked: if every requested path conflicts, the checkout returns
  `lock_conflict` with conflicting `paths`/`conflicts` details and creates no
  branch. Partial subsets continue to proceed as before. Dependency-scope
  requests whose paths are all removed by exclude rules return
  `invalid_request` with `excludedPaths` and create no branch.
- Both standalone `CreateBranch` and checkout `create_branch` reject Git ref
  namespace conflicts (`m1` exists and `m1/sub` requested, or the reverse) with
  `branch_exists` and the conflicting branch name in details, without creating
  a branch or acquiring locks.
- Because locks are acquired before the branch ref exists, an interruption
  between lock acquisition and branch creation leaves no orphan branch; any
  acquired locks are lease-covered and reclaimed by recovery expiry. A retry
  after lock expiry creates the branch normally. After branch ref creation,
  both locks and branch exist (the checkout operation is fully applied).
- `CreateBranch` and checkout `create_branch` both check pending merge intents
  for that branch name (source or target) under the branch lock and return
  `merge_in_progress`; a deleted/merged source branch name cannot be recreated
  while its merge intent is pending recovery.
- Concurrent requests for the same new branch serialize on the per-branch
  lock; exactly one creates the branch and the loser returns `branch_exists`
  without acquiring locks.

## Consequences

- Mechanical users can create-and-checkout branches without `repo:write`.
- Lock conflicts and failures never leave orphan branches or leaked locks.
