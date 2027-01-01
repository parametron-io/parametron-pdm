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
- Per job: `id`, `status`, `project`/`repository` (`id`, `slug`, `name`),
  `runner` (`id`, `name`, or null), `workflow_name`, `commit_sha`, `created_at`,
  `started_at`, `finished_at`, `failure` (`code`, `message`, or null; never the
  log tail), `can_cancel` (queued/running), `can_retry` (failed/canceled).
- Jobs of deleted projects/repositories remain visible by retained identity;
  cancel and try-again use the existing job endpoints.

## Activity

`GET /api/v1/admin/activity?limit&before&group&q`

- `limit` 1..200 (default 50), `before` positive event id cursor, `group` one of
  `users`, `projects`, `server`, and `q` a literal case-insensitive substring
  over actor username, project name/slug, repository name/slug, and action.
- Newest first with `next_before` null at end. Per event: `id`, `at`, `action`,
  `group`, `actor` (`id`, `username`, or null for server/runner actions),
  `project` and `repository` (`id`, `slug`, `name`, or null; deleted scopes stay
  visible by retained row/name), and `details`.
- `details` is filtered to a fixed key allowlist per known action; unknown
  actions return `{}`. Sensitive metadata (tokens, secrets, passwords, file
  contents, network addresses, webhook addresses) is never allowed.
- `server.settings_updated`, `server.logo_updated`, and `server.logo_deleted`
  belong to group `server`; auth/account actions to `users`; project/repository
  work to `projects`; the rest to `server`.
- Technical repetition is omitted: all `notification.*` actions, runner
  heartbeat transitions (`runner.online`, `runner.heartbeat`), and lock renewal
  actions.

## Verification

A source-scanning catalog test fails when a new audit action has no group or
detail allowlist. HTTP tests cover fields, permissions, filters, pagination,
search (including literal `%`/`_`), safe details, unknown actions, technical
exclusions, and deleted project/repository scopes. Performance test figures for
50k jobs and 100k audit events (page of 50, unfiltered, status filter, group
filter, search) are recorded in the pull request.
