# ADR 0069: Admin Project Inventory, Ownership Transfer, Limits, and Storage Sizes

- Status: Accepted
- Date: 2027-01-01

## Context

Admins need one view of every project (archived included) with owner, limits,
stored size, last change time, blocked repositories, and per-repository details,
plus the ability to transfer ownership, adjust project limits, and release a
user's checked-out locks. The API names, status codes, and error codes are a
contract with Studio.

## Decision

- Migration 0028 adds `projects.last_change_at`, `repositories.size_bytes`,
  `repositories.size_git_bytes` (internal backfill marker), and
  `repositories.last_change_at`. Existing repositories get their deduplicated
  durable file-storage size and last relevant audit timestamp backfilled;
  existing projects get their latest relevant project/repo audit timestamp
  (falling back to `created_at`). Service startup backfills Git reachable object
  size for repositories whose Git measurement is still missing (`size_git_bytes
  IS NULL`) by checking the local bare repository path; repositories without a
  local Git directory are marked zero without invoking Git.
- `GET /api/v1/admin/projects?limit&offset` is admin-only, sorted by name, with
  `total`, archived projects included. Each row exposes `id`, `slug`, `name`,
  `owner {id, username, disabled}`, `visibility`, `archived`, `repositories`
  (non-config count), `max_repositories`, `storage_used_bytes`,
  `storage_limit_bytes`, `last_change_at`, and `blocked_repositories`
  (repositories with active locks owned by a deactivated user). Project
  `storage_used_bytes` is the existing deduplicated durable file-storage usage
  (excluding `.parametron` and deleted repositories); the list is computed with
  SQL aggregates and never performs a Git or object-storage call per row.
- `GET /api/v1/admin/projects/{project}` adds current effective `approvals` and
  `ask_again` plus `repository_list` with repository id/slug/name/`size_bytes`/
  visibility/following/file limit/branch cleanup/archived/`last_change_at` and
  `checked_out` active locks grouped by user (`user`, `since`, `disabled`).
  `size_bytes` is stored on the repository: Git reachable object content size
  (commits, trees, blobs, each object once across refs) plus deduplicated
  durable file-storage bytes for that repository. Shared files count in each
  repository, so the sum of repository sizes can exceed project usage.
  `size_bytes` is updated in the check-in finalize and merge release
  transactions using Git size measured after the ref update, on branch deletion,
  and after fork; repository deletion removes the repository from project
  counts/usage. `last_change_at` updates on check-in, merge, and project/repository
  settings changes.
- `PATCH /api/v1/admin/projects/{project}` accepts optional `name`,
  `visibility`, `owner_id`, `storage_limit_bytes`, and `max_repositories` (both
  limits accept `null` for no limit) and applies every field in one transaction.
  Approvals/ask_again are not accepted. The new owner is verified inside the
  transaction: any active member/manager/admin (including at project limit) is
  allowed; missing user is `404 user_not_found`, disabled is `409 user_disabled`,
  and the built-in server account is `409 server_account`. Because SQLite writes
  serialize in one connection, concurrent deactivation either commits before the
  update (causing `user_disabled`) or after it. Visibility changes retain the
  existing ceiling validation and follower/config-repository synchronization.
  Access resolves ownership by user id at request time, so the new owner has
  full permissions immediately and the former owner keeps only team
  permissions. Audit `project.updated` records the acting admin and diff.
- `POST /api/v1/admin/projects/{project}/repositories/{repo}/release` accepts
  `user_id` and deletes all active locks owned by that user in the repository in
  one transaction, with `repo.lock_released` audit attributed to the acting
  admin (`targetUserId`, lock groups, paths). Nothing checked out returns
  `404 not_checked_out`. Released users' next check-in fails with the existing
  `lock_not_held` error; stored files and local copies are untouched. Lock
  release and check-in intent preparation serialize in transactions so no half
  state remains.
- All admin project endpoints reject non-admin users with `403 forbidden`
  (including project owners) and unauthenticated requests with `401`.
- Performance verification: a test seeds 500 projects × 10 repositories and
  requests the admin project list; the endpoint uses only SQL aggregates and
  stores no Git or storage calls in the request path.

## Consequences

- Admin project lists stay fast independent of repository count and never touch
  Git or object storage per row.
- Sizes remain consistent after check-ins, merges, branch/repository deletion,
  and for migrated pre-update data, with backfill cost bounded to existing
  repositories that have a local Git directory.
- Ownership transfers and deactivation are serialized atomically; lock release
  cannot leave a partial check-in state.

## Verification

- HTTP and service tests cover every field/error across admin, owner, member,
  and unauthenticated requests, visibility ceiling rollback, ownership transfer
  with immediate permission changes, disabled/server-account owners, concurrent
  owner update vs deactivation, lock release and concurrent check-in invariants,
  check-in/merge/branch-delete/repository-delete sizes, Git backfill for
  pre-update rows, and the 500×10 list timing test.
