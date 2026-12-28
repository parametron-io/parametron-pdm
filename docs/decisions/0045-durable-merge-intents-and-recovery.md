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
- Recovery never overwrites newer state. Config-repository policy compilation
  reads the current default-branch head rather than the intent's original
  merge commit and refuses to downgrade a compiled policy whose config commit
  is at or ahead of that head. Repository metadata commits are skipped when
  metadata changed after the interruption instead of overwriting newer state.
- `RunRecovery` processes pending merge intents under the same sorted
  source/target branch locks as normal release, so normal merge and recovery
  serialize. If a ref update was required and the recorded merge commit is not
  an ancestor of the current target, the record is cancelled and the PR stays
  open. If target advanced after a successful ref update, ancestry still
  confirms completion and the target is never rewound. Already-merged records
  need no ref update and complete once source ancestry is confirmed.
  Ambiguous/problematic records are logged with `slog.Warn`, counted as
  `merges_failed`, skipped without mutation, and left `prepared` so their
  objects stay referenced; they never stop other merge recoveries, orphan
  cleanup, or server startup.
- Pending merge intents block new release attempts for the same PR, PR
  closing, check-ins to the source branch, source-branch deletion, and
  target-branch deletion with `merge_in_progress`.
- `ListReferencedObjectSHAs` treats objects referenced by `prepared` and
  `completed` merge intents as live in addition to `lfs_objects`, protecting
  three-way merged content from orphan cleanup across long grace periods,
  skipped critical records, and recovery.
- Metadata and issue/PR workflow outcome writes mark their respective merge
  intent stages in the same database transaction (`CommitRepoMetadataStage`,
  `UpdateWorkItem`/`RecordAuditEventsWithMergeIntentStage`), so a cut between
  write and stage marker rolls back both and cannot duplicate
  `workflow.rule_applied` audit after recovery.
- The `pr.merged` notification duplicate check matches the specific repository
  and PR number (both notifications and outbox payload `repo_id`), so another
  repository in the same project with the same PR number still receives its
  own merge notification.
- Once the durable merge intent is written, `ReleasePullRequest` continues
  under `context.WithoutCancel(ctx)` so client disconnect/cancellation cannot
  interrupt ref update or finalization.
- Server startup runs one synchronous recovery pass before accepting HTTP
  requests, then continues with the minute recovery loop; initial recovery
  errors are logged without blocking startup, and problematic records are
  skipped inside `RunRecovery`.

## Consequences

- Recovery deterministically finishes or cancels interrupted merges without a
  second merge commit, duplicate audit/notification, reverted main history, or
  overwriting newer config policy/metadata state.
- Migration, upgrade, and backup/restore preserve pending merge intent rows.
