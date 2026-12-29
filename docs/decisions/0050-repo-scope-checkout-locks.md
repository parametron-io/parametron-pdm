# ADR 0050: Repository-Scope Checkout Locks

- Status: Accepted
- Date: 2026-12-29

## Context

Studio needs to lock an entire repository without selecting individual paths.
`file_locks` already allowed `repo` in its scope constraint and the store
accepted the scope token, but checkout rejected it and conflict/check-in
handling only understood per-path rows. #105 adds repository-level checkout
locks while keeping `file` and `dependencies` behavior unchanged.

## Decision

- **Representation:** A repo-scope lock is one `file_locks` row with
  `scope = "repo"` and wildcard path `"*"` (not a valid repository path, so it
  cannot collide with real file locks). It belongs to the normal lock group and
  uses the same expiry, heartbeat, transfer, force-unlock, audit, and recovery
  lifecycle as other locks.
- **Checkout API:** `POST /api/v1/repos/{repo}/checkout` accepts
  `scope: "repo"`. `paths` are optional and ignored for repo scope (file and
  dependencies scope still require validated paths). The response has
  `lock_scope: "repo"`; all tree files are marked locked/writable with the
  repo lock row's id/group, and `lock_expires_at` follows compiled lock policy
  as before. Repo scope is atomic (partial does not apply).
- **Conflict matrix:** Acquiring a repo lock returns `409 lock_conflict` if any
  active lock in the repository (file, dependencies, or repo scope) is held by
  another user, with conflict owner/group/path details. Acquiring file or
  dependency locks while another user holds an active repo lock also returns
  `lock_conflict`. A repo lock therefore covers the whole repository, including
  paths that do not exist yet.
- **Read access:** Repository metadata/list/tree/file/commit/diff reads remain
  authorized by existing read permissions and are not blocked by repo locks.
- **Check-in:** Lock verification accepts either an active path lock owned by
  the actor or an active repo-scope lock owned by the actor, so new and
  existing paths can be checked in under a repo lock. A successful check-in
  releases the actor's repo-scope lock group cleanly (audited as
  `repo.lock_released`); file/dependencies locks keep the existing check-in
  lease-extension behavior. Explicit release deletes the repo lock group as
  usual.
- **Atomic branch creation:** `create_branch` work with repo scope; lock
  acquisition and branch creation remain atomic, and a conflict leaves no
  branch or leak.
- **Heartbeat/transfer/release:** Existing operations work on the repo lock row
  (`extended_paths`/`released_paths` contain the wildcard path); transfer keeps
  the scope and moves ownership.
- **Unchanged behavior:** `dependencies` lock support remains in PDM unchanged;
  no Studio UI or lock-scope removal is part of this change.

## Consequences

- One row models a repository-wide lock without enumerating files, including
  future paths.
- Lock conflict checks now consider cross-scope combinations; path locks and
  repo locks alternate correctly between users.
- Updating check-in to clear repo locks is intentionally repo-scope-specific;
  existing file/dependencies lease behavior is preserved.

## Verification

- Service tests cover repo vs file, repo vs dependencies, repo vs repo
  conflicts in both directions; repo lock under atomic branch creation with
  conflict rollback; `lock_expires_at`, heartbeat, transfer, force/release;
  new-file check-in under repo lock; lock clearing after check-in and release;
  and reader access while held.
- HTTP API test covers `POST /checkout {"scope":"repo"}` without paths,
  repo-wide file coverage, and release cleanup.
- Existing dependency/file lock and workspace suites continue to pass.
