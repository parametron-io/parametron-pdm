# ADR 0070: Admin Jobs Inventory and Server Activity Feed

- Status: Accepted
- Date: 2027-01-01

## Context

Studio's admin area needs one server-wide jobs list across all projects and a
read-only activity feed of who changed what, with stable grouping, search,
filters, and safe details. Audit events are append-only and contain technical
metadata that must not be exposed wholesale. New audit actions must not silently
miss an activity group or detail allowlist.

## Decision

- Migration 0029 adds `jobs (status, id)` and `audit_events (action, id)` indexes
  for newest-first filtered pages.
- Admin-only `GET /api/v1/admin/jobs` accepts `limit` (1..200, default 50),
  `before` (job id cursor), and `status` (`queued`, `running`, `passed`,
  `failed`, `canceled`). Rows are ordered newest first (`id DESC`) and joined to
  retained project/repository rows (so deleted scopes remain visible) and the
  assigned runner. Response contains `jobs`, `next_before` (null at end), and
  global counts for all five statuses. Each job exposes `project` and
  `repository` as `{id, slug, name}`, `runner` as `{id, name}` or null,
  `workflow_name`, `commit_sha`, `created_at`, `started_at`, `finished_at`,
  `failure` as `{code, message}` or null (never raw `log_tail`), `can_cancel`
  (queued/running), and `can_retry` (failed/canceled). Both flags are false when
  the retained project or repository is archived or deleted; every true flag is
  accepted by the existing cancel/retry request. Project and repository refs
  include `deleted` (true/false). Existing job cancel/retry endpoints remain the
  mutation paths.
- `internal/pdm/audit/catalog.go` defines the fixed activity contract: every
  audit action maps to one group (`users`, `projects`, `server`) and has a fixed
  top-level detail key allowlist. `FilterActivityDetails` keeps only allowed
  keys and returns `{}` for actions outside the contract. `server.settings_updated`,
  `server.logo_updated`, and `server.logo_deleted` are explicitly in `server`;
  account/auth actions in `users`; project/repository, job, issue/PR, workflow,
  record-package, webhook endpoint and notification actions in `projects`;
  runner/server/setup/backup/restore actions in `server`.
- A source-scanning test fails whenever a new audit action string (or
  `eventPrefix` dynamic action) lacks a group or detail list, and verifies the
  detail filtering drops non-allowlisted/sensitive metadata and unknown actions
  have empty details.
- Admin-only `GET /api/v1/admin/activity` accepts `limit` (1..200, default 50),
  `before` (event id cursor), `group` (`users`, `projects`, `server`), and `q`
  (case-insensitive literal substring over actor username, project name/slug,
  repository name/slug, and action; `%`/`_` are not wildcards). Case folding is
  Unicode-aware via the `pdm_activity_matches` deterministic SQLite function
  registered on connection open (so `Çark Ünitesi` matches `Çark`, `çark`,
  `ÇARK`, and `ünitesi`, and Turkish dotted/dotless I variants fold together so
  `ışık`, `IŞIK`, and `Işık` all match `Işık`). The normalized form maps `I`,
  `ı`, `İ`, and `i` to `i` on both sides. Rows are newest first with
  `next_before` null at the end. Each event has `id`, `at`, `action`, `group`,
  `actor` (`{id, username}` or null for server/runner-originated events),
  `project` and `repository` (`{id, slug, name, deleted}` or null; deleted rows
  stay resolvable by name/id), and `details`.
- Technical repetition is excluded from activity: `notification.*` actions,
  runner heartbeat `runner.heartbeat`, and lock renewal-style actions
  (`repo.lock_renewed`, `repo.lock_heartbeat`, `repo.lock_extended`).
  `runner.online` is shown (a runner returning online is not a heartbeat).
  Unknown stored actions remain visible with fallback scope-based group and
  empty details.
- Group filters are ordered by `id` from newest with `+a.action` to prevent the
  action index from forcing a full scan/sort; page 50 scans only until 50 rows
  match. `auth.user_updated` details include `oldRole` and `role`.
- List queries stay fast via SQL joins/indexes and cursor pagination; measured
  performance is recorded in the pull request (50k jobs and 200k audit events,
  page of 50, unfiltered/status filter/group filter/search and no-result
  search under one second).

## Consequences

- Studio gets stable all-project job and activity contracts with safe details
  and cursor pagination; deleted project/repository history remains readable.
- Adding an audit action requires adding its group and fixed detail allowlist or
  tests fail. Technical events do not flood the activity feed.

## Verification

- HTTP tests cover admin-only permissions, all job fields/statuses/pagination/
  filters/deleted scopes, cancel/retry via existing requests, activity groups,
  details allowlist and unknown actions, technical exclusions, search across
  actor/project/repository/action with literal wildcard handling, filters,
  pagination, and deleted project/repository events.
- Audit catalog tests scan production sources for ungrouped actions and verify
  unknown actions return empty details and sensitive metadata keys are dropped.
- Performance test logs timings for 50k jobs and 100k audit events with status
  filter, group filter, and search.


## Follow-up: queued_at and detail search

`GET /api/v1/admin/jobs` includes `queued_at` for every job. Migration 0032
adds `jobs.queued_at` and backfills it from `created_at` for jobs from before
the update. The job insert, retry, and stale-runner requeue paths set
`queued_at` to the current time while `created_at` never changes.

Admin activity search (`q`) uses the same case/letter rule over action, actor
username, project name/slug and repository name/slug, plus the audit metadata
values `username`, `oldUsername`, `changedUsername`, and — only for `runner.*`
actions — the runner `name`. New runner credential issue/revoke/rotate audit
events store the runner `name` in metadata so the runner search finds them; old
events stay unchanged. No other metadata detail is searched (for example
email or reason); metadata keys themselves are not matched. The SQLite matcher
fast-paths ASCII with allocation-free folding and uses a separate details
matcher that skips JSON parsing unless one of the allowed keys is present; the
200,000-event no-result search stays under one second (measured in the PR).
