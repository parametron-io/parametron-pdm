# Admin Jobs and Activity Lists

Admin-only read-only endpoints provide the server-wide jobs list across all
projects and the immutable activity feed. See
[ADR 0070](../decisions/0070-admin-jobs-and-activity.md).

## Jobs

`GET /api/v1/admin/jobs?limit&before&status`

- `limit` 1..200 (default 50), `before` positive job id cursor, `status` one of
  `queued`, `running`, `passed`, `failed`, `canceled`.
- Newest first; response: `jobs`, `next_before` (null at end), and global
  `counts` for all five statuses.
- Per job: `id`, `status`, `project`/`repository` (`id`, `slug`, `name`,
  `deleted`), `runner` (`id`, `name`, or null), `workflow_name`, `commit_sha`,
  `created_at`, `queued_at` (when the job last entered the queue: created,
  retried, or requeued after a lost runner; jobs from before this change use
  `created_at`), `started_at`, `finished_at`, `failure` (`code`, `message`, or
  null; never the log tail), `can_cancel` (queued/running), `can_retry`
  (failed/canceled). `can_cancel`/`can_retry` are also false when the project or
  repository is archived or deleted; every true flag is accepted by the
  existing cancel/retry requests.
- Jobs of deleted projects/repositories remain visible with `deleted: true`;
  cancel and try-again use the existing job endpoints.

## Activity

`GET /api/v1/admin/activity?limit&before&group&q`

- `limit` 1..200 (default 50), `before` positive event id cursor, `group` one of
  `users`, `projects`, `server`, and `q` a literal case-insensitive substring
  over actor username, project name/slug, repository name/slug, and action.
  Case folding is Unicode-aware (`Çark Ünitesi` matches `Çark`, `çark`, `ÇARK`,
  `ünitesi`; Turkish I variants `I`, `ı`, `İ`, `i` fold to the same letter so
  `ışık`, `IŞIK`, and `Işık` find `Işık`); `%`/`_` remain ordinary characters.
- Newest first with `next_before` null at end. Per event: `id`, `at`, `action`,
  `group`, `actor` (`id`, `username`, or null for server/runner actions),
  `project` and `repository` (`id`, `slug`, `name`, `deleted`, or null; deleted
  scopes stay visible with `deleted: true`), and `details`.
- `details` is filtered to a fixed key allowlist per known action; unknown
  actions return `{}`. Sensitive metadata (tokens, secrets, passwords, file
  contents, network addresses, webhook addresses) is never allowed.
  `auth.user_updated` includes `oldRole` and `role`.
- `server.settings_updated`, `server.logo_updated`, and `server.logo_deleted`
  belong to group `server`; auth/account actions to `users`; project/repository
  work to `projects`; the rest to `server`.
- Technical repetition is omitted: all `notification.*` actions,
  `runner.heartbeat`, and lock renewal actions. `runner.online` is shown so a
  runner coming back is visible; runner offline is shown too.

## Verification

A source-scanning catalog test fails when a new audit action has no group or
detail allowlist. HTTP tests cover fields, permissions, filters, pagination,
search (including Unicode case folding and literal `%`/`_` over action, actor
username, project/repository name+slug, detail `username`, `oldUsername`,
`changedUsername`, and `runner.*` detail `name` only — no other detail key is
searched; new `runner.credential_issued`/`credential_revoked`/`credential_rotated`
events include the runner `name` so they are searchable, old events stay as
they are), safe details,
unknown actions, technical exclusions, `runner.online`, archived/deleted job
flags, and deleted project/repository scopes. Performance test figures for 50k
jobs and 200k audit events (page of 50, unfiltered, status filter, group filter,
search including no-result search under one second) are recorded in the pull
request.
