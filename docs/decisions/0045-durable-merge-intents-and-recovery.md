# ADR 0045: Durable Merge Intents and Pull Request Merge Recovery

- Status: Accepted
- Date: 2026-12-28

## Context

`ReleasePullRequest` updates the target branch ref, deletes the source branch,
and finalizes the PR/policy/metadata/workflow/notification state in separate
steps. A process crash or storage failure between these steps could leave an
open PR whose target already contains the merge, or a released PR missing
configuration policy compilation, `done` repository metadata, PR workflow
fields, or the `pr.merged` notification.

## Decision

- Add `merge_intents` (migration 0021) as a write-ahead merge record parallel
  to `checkin_intents`. Before updating the target ref, release persists the
  planned merge commit/SHA, merge type, ref-update requirement, conflict
  resolution, three-way merged objects, sole-admin exception, original actor,
  origin/IP, original merge timestamp, issue/PR workflow outcome, and repo
  workflow metadata/evidence. The unique partial index allows at most one
  `prepared` intent per work item.
- Fast-forward, three-way merge, and already-merged releases all write the
  record before the ref step. A failed/stale CAS cancels the record if the ref
  was not updated.
- Normal release and recovery share `finalizeMergeIntent`, which idempotently
  performs source-branch cleanup, PR release finalization, config policy
  compilation, repo metadata commit, issue/PR workflow field/event application,
  and the `pr.merged` notification, marking each stage and then the intent
  `completed`. PR release/audit uses the stored original actor, time, and
  sole-admin flag (with `recovered: true` when recovery finalizes it); recovery
  never re-evaluates approval rules.
- `RunRecovery` processes pending merge intents under the same sorted
  source/target branch locks as normal release, so normal merge and recovery
  serialize. If a ref update was required and the recorded merge commit is not
  an ancestor of the current target, the record is cancelled and the PR stays
  open. If target advanced after a successful ref update, ancestry still
  confirms completion and the target is never rewound. Already-merged records
  need no ref update and complete once source ancestry is confirmed.
  Ambiguous states (missing target, moved source branch without applied merge,
  unexpected PR state) fail with `merge_recovery_ambiguous` without mutating
  refs/DB.
- Pending merge intents block new release attempts for the same PR, check-ins
  to the source branch, and source-branch deletion with `merge_in_progress`.
- `ListReferencedObjectSHAs` treats objects referenced by `prepared` and
  `completed` merge intents as live in addition to `lfs_objects`, protecting
  three-way merged content from orphan cleanup across long grace periods and
  recovery.

## Consequences

- Recovery deterministically finishes or cancels interrupted merges without a
  second merge commit, duplicate audit/notification, or reverted main history.
- Migration, upgrade, and backup/restore preserve pending merge intent rows.
