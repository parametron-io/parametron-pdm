# ADR 0056: Versioned Server-Wide Settings in `server.yaml`

- Status: Accepted
- Date: 2026-12-30

## Context

PDM has no company identity and no server-wide project defaults. The next task
adds first-server setup, which needs a durable, readable, audited place for
server-wide settings before any HTTP settings API exists.

## Decision

- Store server-wide settings in a dedicated bare Git repository at
  `<data-dir>/server-config.git` on branch `main`. It has no row in
  `repositories` and never appears in project/repository/PR lists or normal
  repository browsing APIs.
- The repository contains `server.yaml` and optionally `logo.png` or `logo.jpg`.
  `server.yaml` has schema version `1` with only these keys:

  ```yaml
  version: 1
  company:
    name: Acme Machinery
    logo: logo.png
    time_zone: Europe/Istanbul
  defaults:
    project:
      approvals: 1
  ```

  `company` is optional; when present `name` and `time_zone` are required and
  `logo` is optional. Unknown keys and wrong values are rejected. `name` is
  1–80 characters after trimming with no line breaks. `time_zone` must load as
  an IANA time zone (empty and `Local` are refused) with `time/tzdata` embedded.
  `defaults.project.approvals` is `0`–`3`. Logo bytes are PNG or JPEG, validated
  by content, and at most 1 MiB; the header is checked before full decoding and
  width/height above 4096 pixels are refused.
- Only PDM writes to this repository. `serverconfig.Manager` serializes saves
  (in-process mutex plus a data-directory file lock), validates the complete
  settings and logo before touching Git, and writes exactly one commit per save.
  The commit author is the saving user (Git sanitizes angle brackets in the
  author header); the committer remains `Parametron PDM`. Saving without a logo
  removes the old logo file and `logo` key. First creation initializes and
  commits in a sibling temporary directory before atomically renaming it into
  place; an empty `server-config.git` directory counts as no repository, while a
  non-empty directory is never deleted or replaced.
- PDM loads the repository at startup into memory. Missing repository, an empty
  repository directory, or a repository without any commit means built-in
  values (no company, approvals `1`) with no error. An unreadable/invalid
  `server.yaml` logs an error and uses
  built-in values. A missing or invalid logo only drops the logo while keeping
  company/defaults and logging an error. The next save commits on `main` or
  creates the first commit.
- New projects copy `defaults.project.approvals` into `approval.needed` in
  their `.parametron` `workflows/repo-lifecycle.yaml`. With approvals `1` the
  default template tree is byte-identical to before. Existing projects and
  policy migrations are never changed.
- Backup format version stays `"1"` with an optional `server_config` manifest
  entry containing the copied `server-config.git` inventory (refs, directories,
  files). Older backups omit the field and restore unchanged; a backup that
  contains an unlisted `server-config.git` fails verification. `backup create`
  takes the same data-directory lock as settings saves so it cannot observe a
  save in progress.
- No HTTP read/change endpoints are added in this task; setup and later Admin
  flows use the service save method.

## Consequences

- Server-wide settings have complete Git history and deterministic validation
  without a database migration.
- Servers without this repository behave exactly as before.
- Backup/restore and verification include server settings while preserving
  compatibility with pre-change backups.

## Verification

- `internal/pdm/serverconfig` tests: schema validation, strict YAML, logo
  validation, save commit/author/history/no-commit-on-error, load fallbacks,
  lock serialization.
- `internal/pdm/service` test: new project approval default, existing project
  unchanged after settings change.
- `internal/pdm/policy` test: default template approvals parameterization.
- `internal/pdm/backup` tests: backup/verify/restore of settings and logo, old
  backup shape restore, unlisted/missing/corrupt server-config verification.
- `gofmt -l .`, `go test ./...`, `go vet ./...`.
