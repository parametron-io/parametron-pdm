# ADR 0010: Repository Branch Model and Branch-Aware Workspace Flows

- Status: Accepted
- Date: 2026-12-25

## Context

Phase 1 and 2 implemented checkout/check-in and jobs exclusively against the
repository default branch (`main`). Phase 2 task #14 requires real branch
operations, branch-aware workspace flows, per-branch check-in identity and
recovery, and jobs that can target any branch while keeping locks
repository-global and preserving ref-CAS guarantees.

## Decision

- **Branch refs live only in bare Git:** `GET/POST /api/v1/repos/{repo}/branches`
  and `GET/DELETE /api/v1/repos/{repo}/branches/{name}` operate on
  `refs/heads/*`. No branch table is introduced. Branch lists are sorted by
  name; the logical default branch is always listed/gettable even when unborn
  (`head_commit_sha` omitted), and no other unborn branch exists.
- **Branch name validation:** `model.ValidateBranchName` enforces deterministic
  git-safe rules (allowed `[A-Za-z0-9._/-]`, no leading `-`, leading/trailing
  `/`, trailing `.`; no `..`, `//`, `@{`, control/glob characters, `.lock`
  suffix segments, leading-dot path segments; not `HEAD` or `@`; max 255).
  Invalid names return `400 invalid_branch_name`. Slash-separated names are
  supported through the `{name...}` route wildcard.
- **Branch creation/deletion:** `POST /branches` (`{name, start_point?}`)
  resolves `start_point` as an existing branch name or full commit SHA, or the
  default branch head when omitted; unborn default branch or unresolvable start
  returns `400 invalid_branch_start`. Creation uses `git update-ref` CAS
  requiring the branch not to exist (`409 branch_exists` on race/existing).
  `DELETE /branches/{name}` rejects the default branch
  (`409 default_branch_protected`), missing branches (`404 branch_not_found`),
  and branches with a prepared check-in intent (`409 branch_in_use`), then
  deletes the ref with expected-old CAS under the per-`(repo, branch)` mutex.
  Branch create/delete record `repo.branch_created` / `repo.branch_deleted`
  audit events with branch, start commit/branch, and previous head metadata.
- **Permissions:** branch read requires repo read access (`repo:read` plus
  visibility/hidden filtering); branch create/delete require `repo:write`
  (`.parametron` additionally requires `policy:admin`). Instance-admin bypass
  and workflow narrowing apply through the shared repo access evaluator.
- **Branch-aware checkout/check-in:** `checkout` and `checkin` accept optional
  `branch`, defaulting to `repositories.default_branch`. Checkout reads the
  selected branch head/tree and returns `branch` + per-file `base_commit_sha`;
  explicit non-default branches must exist (`404 branch_not_found`). Check-in
  validates the branch, re-reads head inside the per-`(repo, branch)` lock,
  applies stale-base disjoint-rebase/overlap rules against that branch head,
  serializes commits per `(repo, branch)`, and updates the branch ref via CAS.
  `request_hash` and `checkin_intents` include the branch (migration `0006`
  adds `checkin_intents.branch` default `main` with a `(branch, status)`
  index); idempotent replay returns the stored branch, and cross-branch key
  reuse fails with `request_hash_mismatch`. Recovery resolves and finalizes
  prepared intents on `intent.branch`, using that branch for intent lookup,
  lock serialization, finalize audit, and config-policy recompilation (config
  policy compiles only for default-branch commits; non-default config commits
  wait for PR release in task #17).
- **Locks remain repository-global:** `file_locks` still has no branch column;
  a path locked on one branch conflicts with checkout on another branch using
  the same lock conflict details. Lock-acquisition audit metadata includes the
  checkout branch.
- **Branch-aware jobs:** `POST /api/v1/repos/{repo}/jobs` accepts optional
  `branch`; when present it must exist and its head is used if `commit_sha` is
  omitted, with `branch` recorded in `job.queued` audit metadata. Explicit
  `commit_sha` continues to resolve any existing commit in the repository, and
  Runner execution remains commit-addressed, so jobs can materialize branch
  commits without schema changes to `jobs`.
- **Audit metadata:** check-ins, lock acquisitions, branch operations, and job
  queues include branch metadata; recovery finalize preserves intent branch.

## Consequences

- Existing default-branch callers remain unchanged: omitting `branch` resolves
  to `main`/the configured default branch and preserves all Phase 1 behavior.
- Branch commits have independent heads and identities while stale-base
  recovery and global locks keep existing data-safety guarantees.
- Future PR/review/merge work (#17) can build directly on branch refs,
  branch-aware commits, and prepared-intent branch safety.

## Boundaries and follow-ups

- Branch deletion is intentionally minimal: default protection and prepared
  intent safety only; arbitrary branch protection rules, merge checks, PR
  branch cleanup, and hard-fork provenance are later tasks/Phase 3.
- Config-repo policy changes on non-default branches do not affect the active
  compiled policy until explicitly compiled/merged by the PR flow (#17).
- No branch rename, tag, or commit graph API is added in this task.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [ADR 0003: Check-in Commit Serialization](0003-checkin-commit-serialization.md)
- [ADR 0008: Config Repository and Policy Compiler](0008-config-repository-and-policy-compiler.md)
