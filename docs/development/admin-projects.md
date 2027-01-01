# Admin Projects Inventory and Management

Admin-only project management endpoints show every project (including archived)
with owner, limits, sizes, and checked-out locks, and allow ownership transfer,
limit changes, and releasing a user's locks. See
[ADR 0069](../decisions/0069-admin-projects-inventory-and-management.md).

## Requests

All endpoints are admin-only: non-admin users (including project owners) get
`403 forbidden`; unauthenticated requests get `401`.

- `GET /api/v1/admin/projects?limit&offset` — sorted by name with `total`;
  archived projects included. Per project:
  `id`, `slug`, `name`, `owner` (`id`, `username`, `disabled`), `visibility`,
  `archived`, `repositories` (count without `.parametron`), `max_repositories`,
  `storage_used_bytes`, `storage_limit_bytes`, `last_change_at`,
  `blocked_repositories` (repositories with active locks held by a deactivated
  user).
- `GET /api/v1/admin/projects/{project}` — the same fields plus current
  effective `approvals` and `ask_again`, and `repository_list`: `id`, `slug`,
  `name`, `size_bytes`, `visibility`, `visibility_follows_project`,
  `max_file_bytes`, `delete_merged_branch`, `archived`, `last_change_at`,
  `checked_out` (`user`, `since`, `disabled`).
- `PATCH /api/v1/admin/projects/{project}` — each optional: `name`,
  `visibility`, `owner_id`, `storage_limit_bytes`, `max_repositories` (both
  limits accept `null` for no limit). All fields apply in one transaction.
  Approvals/ask_again are not accepted here and remain a config-repository pull
  request. New owner may be any active user (member, manager at limit, or
  admin); deactivated user is `409 user_disabled`, missing user `404
  user_not_found`, built-in server account `409 server_account`. The new owner
  has full project permissions immediately; the former owner keeps only team
  permissions. Visibility changes keep existing ceiling/following semantics.
- `POST /api/v1/admin/projects/{project}/repositories/{repo}/release` with
  `user_id` — releases all active locks of that user in the repository in one
  transaction; `404 not_checked_out` when nothing is checked out. The released
  user's next check-in fails with the existing `lock_not_held` error; files stay
  in storage and on their computer.

## Measurements

- `storage_used_bytes` and `storage_limit_bytes` are project durable
  file-storage usage (deduplicated, excluding `.parametron` and deleted
  repositories) and quota. Lists compute usage with SQL aggregates only; no Git
  or object-storage call happens per row.
- `size_bytes` counts what is stored for that repository: reachable Git object
  content plus deduplicated durable file storage. A file shared by two
  repositories counts in both, so the sum of repository sizes can be larger than
  the project. Sizes are stored and updated on check-in, merge, branch deletion,
  fork, and repository deletion; pre-update data is backfilled by migration and
  startup Git measurement.
- `last_change_at` is the last check-in, merge, or project/repository settings
  change.

## Verification

A 500-project × 10-repository list test proves the admin project list answers in
well under one second using stored/aggregated data. Transaction tests cover
ownership transfer versus concurrent deactivation and lock release versus
concurrent check-in.
