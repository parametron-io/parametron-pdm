# ADR 0003: Check-in Commit Serialization and Branch Ref Race Handling

- Status: Accepted
- Date: 2026-12-25

## Context

Two engineers locking disjoint files in the same repository and branch can
submit `POST /checkin` at the same moment from the same `base_commit_sha`. The
DB Project pilot showed that `git clone --shared` work areas can produce a
branch ref race when both create commits and update `refs/heads/<branch>`. Git
and the database are separate systems with no distributed transaction, so
check-in also needs the write-ahead intent pattern.

## Decision

- Serialize commits per `(repo_id, branch)` with an in-process mutex owned by
  the PDM server. For multi-process deployment this becomes a database lock
  row (`repo_branches`) or an advisory lock.
- Update branch refs with compare-and-swap:
  `git update-ref refs/heads/<branch> <new_sha> <expected_old_sha>`.
  A stale expected value fails deterministically instead of overwriting.
- Derive the commit under the mutex from the current branch HEAD. If the base
  is stale but the request's locked file set is disjoint from changes landed
  since `base_commit_sha`, re-derive the tree/commit on the current HEAD once;
  otherwise return `409 Conflict (STALE_BASE)`.
- Prefer Git plumbing for atomic commit construction over a mutating worktree
  (`git hash-object -w`, `git mktree`, `git commit-tree`, `git update-ref`).
  If a temporary workspace is used, never run raw user Git commands in it and
  never expose it as a working copy.
- Follow the write-ahead intent order: Prepare (`checkin_intents` row with
  `idempotency_key`, `request_hash`, `base_commit_sha`, `changes_json`,
  status `prepared`) -> Git commit (point of no return, intent trailer) ->
  Finalize (`lfs_objects`, `file_locks`, `audit_events`, intent `committed`
  with `commit_sha`). Mismatched `request_hash` returns `409 Conflict`.
- A periodic recovery job inspects stale `prepared` intents: if the commit
  exists it repeats Finalize idempotently, otherwise marks the intent `failed`.

## Consequences

- Concurrent check-ins on disjoint lock sets succeed without retrying the
  client.
- Lock conflicts and stale bases fail explicitly and deterministically.
- Recovery can reconcile crashes between the Git commit and database
  finalization.
