# Server-Wide Settings (`server.yaml`)

PDM keeps server-wide settings in a dedicated bare Git repository at
`<data-dir>/server-config.git` on branch `main`. It has no row in
`repositories` and is not visible through project, repository, pull request, or
repository browsing endpoints. See
[ADR 0056](../decisions/0056-server-settings-server-yaml.md).

## File shape

```yaml
version: 1
company:
  name: Acme Machinery
  logo: logo.png
  time_zone: Europe/Istanbul
defaults:
  project:
    approvals: 1
    storage_limit_gb: 20
    max_repositories: 50
    visibility: private
    ask_again: true
  user:
    role: member
    max_projects: 5
    min_password_length: 8
    session_hours: 12
    change_temporary_password: true
  repository:
    visibility: project
    main_branch: main
    max_file_mb: 500
    delete_merged_branch: true
```

- `version` must be `1`.
- `company` is optional. When present, `name` and `time_zone` are required and
  `logo` is optional. `name` is 1–80 characters after trimming with no line
  breaks. `time_zone` must be a valid IANA time zone; empty values and `Local`
  are refused. `logo` is `logo.png` or `logo.jpg`, validated by content as PNG or
  JPEG and at most 1 MiB; width and height are checked from the header before
  decoding and more than 4096 pixels in either dimension is refused.
- `defaults.project.approvals` is `0`–`3`.
- `defaults.project.storage_limit_gb` (default `20`) and
  `defaults.project.max_repositories` (default `50`) and
  `defaults.user.max_projects` (default `5`) each accept `1` or more, or
  `none` for no limit. Empty values and `null` are rejected; JSON requests keep
  `null` for no limit. `1` GB is `1024^3` bytes. `defaults.user.role` is
  `member` (default) or `manager`.
- `defaults.project.visibility` is `private` (default) or `internal`;
  `defaults.project.ask_again` is a boolean defaulting to `true`;
  `defaults.user.min_password_length` is `8`–`64` (default `8`); and
  `defaults.user.session_hours` is `12`, `168`, or `720` (default `12`), and
  `defaults.user.change_temporary_password` is `true`/`false` (default `true`,
  used when `must_change_password` is omitted on new admin user creation). All
  new keys are optional; a file without them uses the built-in values above.
- `defaults.repository.visibility` is `project` (default) or `private`;
  `defaults.repository.main_branch` is a valid branch name (default `main`);
  `defaults.repository.max_file_mb` is `1` or more, or `none` for no limit
  (default `500`; `1 MB` is `1024^2` bytes); and
  `defaults.repository.delete_merged_branch` is a boolean defaulting to `true`.
  In `PUT /api/v1/admin/settings` these four keys are required like all other
  settings keys; in `server.yaml` they stay optional.
- Number settings take whole numbers only in both `server.yaml` and JSON;
  fractional values such as `1.5` are rejected.
- Unknown keys and wrong values are rejected.

## Storage and history

- Only PDM writes to the repository. Each save validates the complete settings
  and logo before touching Git and creates exactly one commit. The commit author
  is the user who saved; the committer is always `Parametron PDM`.
- Saves are serialized in-process and with a data-directory lock. `backup
  create` takes the same lock until the whole backup finishes, so it never
  snapshots a save in progress. A save waits at most 5 seconds in total for the
  in-process save serialization and the data-directory lock together (concurrent
  saves share that same 5-second budget), then returns `409 settings_busy`
  without changing the file, memory, or logo.
- Failed saves (validation errors, revision conflicts, busy lock, Git errors)
  leave the file, in-memory snapshot, and logo unchanged.
- Once a commit begins to be written, the commit, in-memory snapshot update,
  and audit event finish even if the client disconnects, using a request-detached
  context with its own bounded time limit.
- The repository is created at the first save. First creation initializes and
  commits in a sibling temporary directory and atomically renames it to
  `server-config.git`; an empty `server-config.git` directory counts as "no
  repository", and a non-empty directory is never deleted or replaced. A server
  without the repository behaves as before.
- Saving without a logo removes the old logo file and omits the `logo` key in
  the complete-save path used by setup; admin settings updates preserve the
  logo and change it only through the logo endpoints.

## Admin HTTP API

Admin-only endpoints read and change the settings without restarting:

- `GET /api/v1/admin/settings` returns `revision` (commit of `server.yaml`,
  `null` before the first save), `settings` (complete normalized values using
  the `server.yaml` names/nesting without the logo; JSON `null` maps YAML
  `none`), `has_logo`, and `text` (the file exactly as it would be saved now).
- `PUT /api/v1/admin/settings` takes `revision` and complete `settings`
  (without logo), preserves the existing logo, and returns the GET shape. Every
  settings key is required in this JSON request (`company` may be `null`, but
  the key must be present); a missing key returns `400 invalid_settings` with
  `field` and reason `is required`. The `server.yaml` file itself keeps all
  optional keys optional. One save creates one commit authored by the admin;
  saving identical values makes no commit. Stale `revision` returns
  `409 settings_changed`; invalid values return `400 invalid_settings` with
  `field` and `reason`.
- `PUT /api/v1/admin/settings/logo` takes `revision` and `logo_base64`;
  `DELETE /api/v1/admin/settings/logo` takes `revision` in the query. Both
  preserve settings, return the GET shape, enforce the same logo checks/errors
  as first-server setup, and use the 2 MiB setup logo body limit.
- Every settings or logo change writes an audit event with the acting admin:
  `server.settings_updated`, `server.logo_updated`, or `server.logo_deleted`
  with metadata `changes` naming each changed key and old/new values. No-op
  saves write no audit event. See
  [ADR 0065](../decisions/0065-server-settings-http.md).

## Startup behavior

PDM caches the last valid settings in memory:

- Missing repository, an empty repository directory, or a repository without a
  commit: built-in values (no company, approvals `1`).
- Unreadable or invalid `server.yaml`: log an error and use built-in values.
  The next save always writes a valid file even when the values equal the
  built-in fallback.
- Missing or invalid logo only: log an error, keep company and defaults, drop
  the logo.

## Project defaults

New projects copy `defaults.project.approvals` into `approval.needed` and
`defaults.project.ask_again` into `approval.ask_again` of
`workflows/repo-lifecycle.yaml` in their `.parametron` configuration
repository, use `defaults.project.visibility` when the project request omits
visibility, copy `defaults.project.storage_limit_gb` (converted to bytes) into
`storage_quota_bytes`, and copy `defaults.project.max_repositories` into the
project's repository limit. Existing projects are never changed by later
default changes and keep their existing quota, visibility, templates, and
repository limit (projects created before the repository setting existed have
no repository limit). With approvals `1` and ask_again `true` the default
template files are byte-identical to the previous defaults.

## User defaults and server roles

New users receive `defaults.user.role` (`member` or `manager`) unless an admin
sets `role` explicitly; `isInstanceAdmin` always agrees with `role == admin`.
Managers may create projects up to their own `project_limit` or otherwise
`defaults.user.max_projects`; members cannot create projects; admins may create
projects without limit. `defaults.user.min_password_length` applies to every
password set after the change (existing passwords keep working; the
`invalid_password` error carries the real `minLength`), and
`defaults.user.session_hours` applies to every new sign-in while running
sessions keep their stored expiry. `defaults.user.change_temporary_password`
supplies `must_change_password` when omitted on new admin user creation (existing
users are never changed by default updates). See
[ADR 0064](../decisions/0064-server-roles-and-limits.md),
[ADR 0065](../decisions/0065-server-settings-http.md), and
[ADR 0068](../decisions/0068-user-management-and-password-change.md).

## Repository defaults

New non-config repositories copy all four `defaults.repository` keys:
`main_branch` becomes `default_branch`; visibility `project` follows the
project now and after later project visibility changes
(`visibility_follows_project: true`), while `private` stays private; `max_file_mb`
becomes `max_file_bytes` (`none` -> null/no limit); and `delete_merged_branch`
controls source branch deletion after merges and during interrupted-merge
recovery. Explicit create-request visibility uses that visibility and stops
following. `.parametron` always uses `main`, has no file limit, keeps merged
branch deletion enabled, and is not affected by these defaults. Existing
repositories are migrated with no file limit, merged branches deleted, and
follow enabled only when their non-private visibility already equals their
project visibility, so nothing becomes more visible. Admin-only
`PATCH /api/v1/projects/{project}/repos/{repo}` can change
`visibility_follows_project`, `max_file_bytes`, and `delete_merged_branch`
(`visibility` together with `visibility_follows_project: true` is
`400 invalid_request`; `visibility` alone stops following). Check-ins with a
file above `max_file_bytes` return `413 file_too_large` with `path`,
`size_bytes`, and `limit_bytes`; upload targets reject a known oversize before
upload starts, and check-in refuses before any commit. Existing files and
merges of them keep working. See
[ADR 0066](../decisions/0066-repository-defaults-and-settings.md).

## Backup and restore

Hybrid backups include `server-config.git` through the optional `server_config`
manifest entry while keeping `format_version: "1"`. Backups made before this
change (without the field) restore unchanged on a server without settings.
Verification rejects a backup that holds `server-config.git` without listing it,
a listed repository that is missing, or per-file/ref/fsck mismatches like any
other bare Git repository.


## Tasks section

`server.yaml` has an optional `tasks` section for the three configurable tasks
built with built-in values that start nothing (`every: never`):

```yaml
tasks:
  backup: { every: never, at: "02:30", keep: 7 }   # keep 1..30
  check_files: { every: never, at: "03:00" }
  clear_notifications: { every: never, at: "04:00" }
```

`every` accepts `never`, `day`, or `sunday`; `at` is `HH:MM` in
`company.time_zone` (UTC without a company). Schedules are changed only through
`PUT /api/v1/admin/tasks/{id}/schedule` (one commit, other settings/logo
preserved, audited); `GET /api/v1/admin/tasks` reports them with run state and
`next_run_at`. The admin settings PUT does not carry `tasks` and preserves the
existing schedules. See [Tasks and Self-Managed Backups](tasks.md).
