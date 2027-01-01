# ADR 0065: Server Settings Admin HTTP API and Additional Defaults

- Status: Accepted
- Date: 2027-01-01

## Context

`server.yaml` in `<data-dir>/server-config.git` holds server-wide company
identity and defaults, but administrators could change it only through the
service layer; Studio needs admin HTTP endpoints. Administrators also need
defaults for new project visibility, approval ask-again, minimum password
length, and login session lifetime. Numeric settings must stay whole numbers
and a save during a backup must fail deterministically instead of hanging.

## Decision

- Extend the version 1 `server.yaml` schema with optional keys and built-in
  values:
  `defaults.project.visibility` (`private` or `internal`, default `private`),
  `defaults.project.ask_again` (boolean, default `true`),
  `defaults.user.min_password_length` (`8`–`64`, default `8`), and
  `defaults.user.session_hours` (`12`, `168`, or `720`, default `12`). A
  file without these keys loads with the built-in values; saving writes the
  complete normalized file. Number settings accept whole numbers only in both
  YAML and JSON (fractional values such as `1.5` are rejected).
- Effects are immediate without restart and only apply prospectively:
  `visibility` is used when project creation omits visibility; `ask_again` is
  copied with `approvals` into new project `.parametron` repository-lifecycle
  templates; `min_password_length` validates every password set from then on
  with the real `minLength` in `invalid_password` details while existing
  passwords keep working; `session_hours` controls new login session expiry
  while running sessions keep their stored expiry. Existing projects/users
  never change on defaults updates.
- Add admin-only HTTP endpoints:
  - `GET /api/v1/admin/settings` returns `revision` (commit of `server.yaml`,
    `null` before the first save), `settings` (complete normalized values using
    `server.yaml` names/nesting minus the logo, with JSON `null` for YAML
    `none`), `has_logo`, and `text` (the file as it would be saved now).
  - `PUT /api/v1/admin/settings` takes `revision` and complete `settings`
    without logo; every key in the settings object is required (`company` may
    be `null` but must be present, and a missing key returns
    `400 invalid_settings` with `field` and reason `is required`), while the
    `server.yaml` file keys stay optional. It validates the complete settings,
    preserves the current logo, and returns the updated GET shape. One save
    creates one commit authored by the actor; saving identical values creates
    no commit. A stale revision returns `409 settings_changed`; invalid values
    return `400 invalid_settings` with `field` and `reason`; fractional/typed
    JSON numbers return `invalid_settings`.
  - `PUT /api/v1/admin/settings/logo` takes `revision` and `logo_base64`;
    `DELETE /api/v1/admin/settings/logo` takes `revision` in the query. Both
    return the updated GET shape and use the same logo validation, field
    (`company.logo_base64`), message, and 2 MiB body limit as first-server
    setup. Logo changes preserve settings.
  - Settings/logo writes serialize in-process and on the data-directory lock.
    One 5-second budget covers both the in-process wait and the file-lock wait
    together; after it expires the save returns `409 settings_busy` (concurrent
    saves share the same budget instead of waiting sequentially). `backup
    create` holds the same lock through the entire backup. Failed/conflicted/
    busy saves leave file, in-memory settings, and logo unchanged.
  - Once a commit begins to be written, the commit, in-memory snapshot update,
    and audit event finish even if the client disconnects, using
    `context.WithoutCancel` with its own bounded time limit.
- Every settings/logo change records a system audit event attributed to the
  acting admin (`server.settings_updated`, `server.logo_updated`, or
  `server.logo_deleted`) whose metadata `changes` map names each changed key
  with old and new values. No-op saves record no audit event; passwords, keys,
  and secrets never appear in answers, logs, or audit metadata.
- Backup/restore already snapshots the whole `server-config.git` repository
  and therefore restores every `server.yaml` key and logo unchanged.

## Consequences

- Studio can read and update server-wide settings, defaults, and logo safely
  with optimistic concurrency revision checking and deterministic errors.
- Existing `server.yaml` files remain valid; new defaults are filled in memory
  and written on the next save.
- Existing projects and sessions are unaffected by defaults changes.

## Verification

- `internal/pdm/serverconfig`: strict whole-number YAML parsing, new key
  defaults/validation/round-trip, revision tracking, no-op saves, stale
  revisions, logo updates/deletes, diff/audit change maps, failed-save state
  preservation, and shared 5-second wait budget covering save serialization plus
  the file lock under concurrent saves.
- `internal/pdm/service`: visibility default for new projects, ask-again copied
  into new project config without changing existing projects, minimum password
  length including real `minLength` and existing password login, session hours
  for new logins while running sessions keep expiry, and commit/snapshot/audit
  completion after request-context cancellation.
- `internal/pdm/httpapi`: admin-only authorization, GET/PUT settings contract,
  revision conflicts, concurrent saves, missing-key `is required` checks for
  every settings key (`company` nullable but required), every wrong value
  producing `invalid_settings` with field/reason, logo upload/delete checks and
  body limit, audit attribution/diff, and concurrent `settings_busy` during a
  held backup lock.
- `internal/pdm/backup`: backup holds the settings lock through completion and a
  save during the backup returns `settings_busy`; backup/restore preserves all
  new keys and logo.
