# ADR 0064: Server Roles and Project, Repository, and Storage Limits

- Status: Accepted
- Date: 2027-01-01

## Context

Every authenticated user could create projects, choose any project storage
quota, and create unlimited repositories. A project owner could also raise
their own project's storage quota. Administrators need server-wide control
over who may create projects and how many and how large projects may become,
without changing permissions inside a project.

## Decision

- Add migration `0025_server_roles_and_limits.sql`:
  `users.role` (`admin`, `manager`, `member`),
  `users.project_limit` plus `users.project_limit_own`, and
  `projects.max_repositories`. Existing instance administrators become `admin`;
  all other existing users become `manager` because they could create projects
  before this change. Existing projects keep their storage quota and have
  `max_repositories = NULL` (no repository limit).
- Roles govern project creation only. `admin` may create projects without limit
  and retains all existing instance-admin capabilities; `manager` may create
  projects up to a limit and gains nothing inside projects; `member` cannot
  create projects. Project ownership and team permissions remain unchanged.
  `isInstanceAdmin` always agrees with `role == admin`, and role changes take
  effect immediately because bearer authentication reads the current user row.
- Extend `server.yaml` with optional defaults:
  `defaults.project.storage_limit_gb` (built-in 20),
  `defaults.project.max_repositories` (built-in 50),
  `defaults.user.role` (built-in `member`, only `member` or `manager`), and
  `defaults.user.max_projects` (built-in 5). Each numeric limit accepts `1` or
  more or `none` for no limit; empty values and `null` are rejected in
  `server.yaml` (JSON API requests keep `null` for no limit). `1` GB is
  `1024^3` bytes. Existing files without these keys behave with the built-in
  values. New projects copy the storage limit and repository limit at creation;
  new users receive `defaults.user.role`. Existing projects and users are never
  rewritten by a later defaults change.
- Enforce limits atomically inside creation transactions: manager project
  creation counts non-deleted projects owned by the user (including archived
  and admin-assigned projects) and checks the user's own `project_limit` or the
  server `max_projects`; repository creation/fork counts non-config,
  non-deleted repositories in the project (including archived repositories and
  forks) against the project's `max_repositories`. Lowering a limit removes
  nothing and only rejects new creations.
- API contract:
  `PATCH /api/v1/admin/users/{id}` (admin only) updates `role`,
  `project_limit`, or `project_limit_default: true` and returns
  `{id, role, project_limit, project_limit_source, projects_owned}` with
  `409 self_lockout` for own role/last active real admin,
  `409 user_disabled` for disabled targets, and `409 server_account` for the
  built-in passwordless bootstrap account. `GET /api/v1/auth/me` adds
  `can_create_projects`, `projects_owned`, and `project_limit`.
  `POST /api/v1/projects` rejects members with `403 project_create_forbidden`,
  managers at limit with `409 project_limit_reached` details
  `{limit, owned}`, non-admin `storage_quota_bytes` with `403 forbidden`, and
  non-admin `owner_id` with `403 forbidden`; admins may set `owner_id` to any
  active user and bypass that owner's creation limit. `storage_quota_bytes`
  defaults to `defaults.project.storage_limit_gb` when omitted.
  `PATCH /api/v1/projects/{project}/storage-quota` is admin only while `GET`
  remains readable to project readers. Repository create/fork at the project
  limit returns `409 repository_limit_reached` with `{limit}`.
- The built-in bootstrap account (`admin` with no password) does not count as
  an active real administrator for last-admin protection in role changes or
  `POST /api/v1/users/{id}/disable`.
- Every change records an audit event attributed to the acting person
  (`auth.user_updated` for admin user role/limit changes, existing audit
  actions for project/repository changes); secrets never enter responses,
  logs, or audit metadata. HTTP endpoints for reading or changing `server.yaml`
  remain out of scope, as do per-user storage limits and team permission
  changes.

## Consequences

- Administrators can delegate project creation to managers with explicit
  per-user limits while keeping project-local authorization solely team-based.
- Existing deployments can adopt roles without losing existing users' ability
  to create projects or changing existing project quotas/limits.
- Stale Studio clients that sign in, list projects, and create projects with
  only slug/name continue to work for migrated managers.

## Verification

- `internal/pdm/storage` migration test: role backfill, existing quotas kept,
  existing projects have no repository limit.
- `internal/pdm/serverconfig` tests: built-in defaults, omitted keys, `none`
  limits, rejected empty/`null`/zero values, save-then-load with `none`, and
  strict validation/serialization.
- `internal/pdm/service` tests: defaults applied only to new projects/users and
  repository-limit counting for config/archived/deleted/forked repositories.
- `internal/pdm/httpapi` tests: role matrix, status/error contracts, auth/me,
  admin PATCH validation/last-admin/built-in account, audit attribution,
  project and repository creation concurrency at limits, demoted manager
  retaining project permissions, quota permissions, and legacy Studio flow.
