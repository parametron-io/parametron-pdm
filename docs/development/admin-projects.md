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
  `checked_out` (`user_id`, `user`, `since`, `disabled`).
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
  repositories) and quota. Lists sum files only for the projects on the requested
  page using SQL; no Git or object-storage call happens per row.
- `size_bytes` combines stored Git disk usage (`git rev-list --disk-usage
  --objects --all`) with the repository's deduplicated durable file-storage
  bytes summed with SQL for this project's repositories only. Attachments, job
  result artifacts, records, and other file storage are reflected immediately.
  A shared file counts in each repository, so the sum can exceed project usage.
  Check-in, merge, fork creation, fork sync apply, and branch deletion only mark
  the repository in their transaction; a single background worker measures
  marked repositories one after another (also after startup/update), stores the
  Git size, and clears the mark only if no new change arrived during
  measurement. Failures log a warning and leave the mark for retry later without
  failing or slowing mutations; retry waits start at one minute, double after
  each failure up to one hour, reset after success, and a new change or restart
  may try at once. Only actual attempts log warnings; the last known Git size
  stays until the next successful measurement.
- `last_change_at` is the last check-in, merge, project/repository settings
  change, or new repository/fork.

## Verification

A 500-project × 10-repository × 100-file list test with a page of 50 proves the
admin project list answers well under one second using SQL aggregation for only
the page's projects. Transaction tests cover ownership transfer versus
concurrent deactivation, lock release versus concurrent check-in, measurement
failures not blocking check-in/merge/branch deletion and retrying later, mark
counter behavior during measurement, immediate attachment/job-result size
changes, and startup measurement retries.
