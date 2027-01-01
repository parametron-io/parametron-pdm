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

- Migration 0028 adds `projects.last_change_at`, `repositories.git_size_bytes`
  (stored Git disk usage), `repositories.size_measure_mark` (pending
  measurement counter), and `repositories.last_change_at`. Existing
  repositories start marked for one background measurement; existing
  repositories/projects get last relevant audit timestamp backfill (falling back
  to `created_at`). File-storage bytes are not stored.
- Check-in finalize, merge release, fork creation, fork sync apply, and branch
  deletion mark the repository (`size_measure_mark` increment) in their existing
  transactions (branch deletion also writes `repo.branch_deleted` audit in the
  same transaction). A single background worker measures marked repositories one
  after another with `git rev-list --disk-usage --objects --all`, including
  repositories marked before startup. A measurement writes `git_size_bytes` and
  clears the mark only when the observed mark counter is unchanged; a change
  during measurement keeps its mark for a later pass. Failures log a warning and
  leave the repository marked for retry later, never failing or slowing
  check-in, merge, fork, fork sync, or branch deletion. Retry waits start at one
  minute, double after each failure up to one hour, reset after success, and a
  new repository change or process restart may try at once; warnings are logged
  only for actual measurement attempts. The last known Git size stays visible
  until the next successful measurement.
- `GET /api/v1/admin/projects?limit&offset` is admin-only, sorted by name, with
  `total`, archived projects included. Each row exposes `id`, `slug`, `name`,
  `owner {id, username, disabled}`, `visibility`, `archived`, `repositories`
  (non-config count), `max_repositories`, `storage_used_bytes`,
  `storage_limit_bytes`, `last_change_at`, and `blocked_repositories`
  (repositories with active locks owned by a deactivated user). Project
  `storage_used_bytes` is the existing deduplicated durable file-storage usage
  (excluding `.parametron` and deleted repositories) and is summed with SQL only
  for the projects on the requested page; the list never performs a Git or
  object-storage call per row.
- `GET /api/v1/admin/projects/{project}` adds current effective `approvals` and
  `ask_again` plus `repository_list` with repository id/slug/name/`size_bytes`/
  visibility/following/file limit/branch cleanup/archived/`last_change_at` and
  `checked_out` active locks grouped by user (`user_id`, `user`, `since`,
  `disabled`). `size_bytes` combines stored `git_size_bytes` with the
  repository's deduplicated durable file-storage bytes summed with SQL for this
  project's repositories only (attachments, job result artifacts, records, and
  other file storage are reflected immediately). A shared file counts in each
  repository, so the sum of repository sizes can exceed project usage.
  `last_change_at` updates on check-in, merge, project/repository settings, and
  creating a repository or fork.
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

- Sizes and project last_change_at remain consistent after check-ins, merges,
  branch/repository deletion, and for migrated pre-update data, with Git
  measurement isolated in a background worker and file storage counted live.
- Admin project lists stay fast with files in repositories because page usage
  aggregates only page project ids; 500 projects × 10 repositories × 100 files
  with a page of 50 answers well under one second.
- Ownership transfers and deactivation are serialized atomically; lock release
  cannot leave a partial check-in state.

## Verification

- HTTP and service tests cover every field/error across admin, owner, member,
  and unauthenticated requests, visibility ceiling rollback, ownership transfer
  with immediate permission changes, disabled/server-account owners, concurrent
  owner update vs deactivation, lock release and concurrent check-in invariants,
  check-in/merge/branch-deletion succeeding and auditing while measurement fails,
  retry after a failed first measurement on next start, mark counter preserved
  across changes during measurement, immediate attachment/job-result size
  changes, last_change_at on new repository/fork, storage backfill, and the
  500×10×100 page-50 list timing test.
