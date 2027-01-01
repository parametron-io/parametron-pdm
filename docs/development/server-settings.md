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
  user:
    role: member
    max_projects: 5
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
  `member` (default) or `manager`. All four new keys are optional; a file
  without them uses the built-in values above.
- Unknown keys and wrong values are rejected.

## Storage and history

- Only PDM writes to the repository. Each save validates the complete settings
  and logo before touching Git and creates exactly one commit. The commit author
  is the user who saved; the committer is always `Parametron PDM`.
- Saves are serialized in-process and with a data-directory lock. `backup
  create` takes the same lock so it never snapshots a save in progress.
- The repository is created at the first save. First creation initializes and
  commits in a sibling temporary directory and atomically renames it to
  `server-config.git`; an empty `server-config.git` directory counts as "no
  repository", and a non-empty directory is never deleted or replaced. A server
  without the repository behaves as before.
- Saving without a logo removes the old logo file and omits the `logo` key.

## Startup behavior

PDM caches the last valid settings in memory:

- Missing repository, an empty repository directory, or a repository without a
  commit: built-in values (no company, approvals `1`).
- Unreadable or invalid `server.yaml`: log an error and use built-in values.
- Missing or invalid logo only: log an error, keep company and defaults, drop
  the logo.

## Project defaults

New projects copy `defaults.project.approvals` into `approval.needed` of
`workflows/repo-lifecycle.yaml` in their `.parametron` configuration
repository, copy `defaults.project.storage_limit_gb` (converted to bytes) into
`storage_quota_bytes`, and copy `defaults.project.max_repositories` into the
project's repository limit. Existing projects are never changed by later
default changes and keep their existing quota and repository limit (projects
created before this setting existed have no repository limit). With approvals
`1` the default template files are byte-identical to the previous defaults.

## User defaults and server roles

New users receive `defaults.user.role` (`member` or `manager`) unless an admin
sets `role` explicitly; `isInstanceAdmin` always agrees with `role == admin`.
Managers may create projects up to their own `project_limit` or otherwise
`defaults.user.max_projects`; members cannot create projects; admins may create
projects without limit. See
[ADR 0064](../decisions/0064-server-roles-and-limits.md).

## Backup and restore

Hybrid backups include `server-config.git` through the optional `server_config`
manifest entry while keeping `format_version: "1"`. Backups made before this
change (without the field) restore unchanged on a server without settings.
Verification rejects a backup that holds `server-config.git` without listing it,
a listed repository that is missing, or per-file/ref/fsck mismatches like any
other bare Git repository.
