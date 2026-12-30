# ADR 0057: First-Server Setup with an In-Memory Setup Code

- Status: Accepted
- Date: 2026-12-30

## Context

A fresh PDM server previously required a bootstrap token before any real
instance administrator could be created. Studio needs a browser/desktop setup
flow that proves the operator controls the server using a short code printed
only in the server log.

## Decision

- Persist a singleton setup-completed marker in `server_setup`. Migration
  `0023_server_setup.sql` backfills it when an active instance administrator
  with a non-empty password hash already exists. The marker is also set in the
  same transaction when an instance administrator is created through existing
  user APIs, when an administrator is re-enabled, and at every startup when such
  an administrator exists. It is never cleared.
- At every startup while setup is needed, generate an 8-character
  cryptographic setup code (`XXXX-XXXX`, alphabet `A-Z` without `O I L` plus
  `2-9`, rejection sampling without modulo bias), keep it only in memory, and
  print the fixed banner to standard output. Restarting replaces and invalidates
  the old code. The code is never written to logs, audit events, metrics, or
  error responses.
- Add unauthenticated endpoints `GET /api/v1/setup`, `GET /api/v1/setup/logo`,
  `POST /api/v1/setup/verify`, and `POST /api/v1/setup`. Code comparison uses
  SHA-256 digests and constant-time compare after accepting lowercase, spaces,
  and a missing dash. Five wrong codes trigger a server-wide 60-second lockout
  shared by both code requests; the fifth response is still 403
  `invalid_setup_code`, locked requests return 429 `setup_code_locked` with
  `details.retry_after_seconds`, and a right code resets the count.
- Check order: setup marker (409 `setup_already_done`), lockout
  (429 `setup_code_locked`) before body parsing; JSON/unknown fields (400
  `invalid_request` without counting a wrong code); code (403); fields (400
  `invalid_request` with `details.field`), then username-then-email conflicts
  (409 `user_exists` with `details.field`). `POST /api/v1/setup` alone has a
  2 MiB body limit. Logo validation requires PNG or JPEG up to 1 MiB and
  4096 x 4096 pixels with an error message naming both limits.
- Setup finish serializes through one service mutex, rechecks the marker first,
  validates everything (including conflicts) before writing the `server.yaml`
  commit authored by the new administrator, then creates the administrator,
  its 12-hour session, `setup.completed` + `auth.user_created` +
  `auth.login_succeeded` audit events, and the marker in one SQLite transaction.
  Two simultaneous finishes yield one 201 and one 409 `setup_already_done` with
  nothing saved by the loser.
- Bootstrap tokens become optional: startup skips creating the fixed `admin`
  identity when no token is configured, empty/missing tokens never sign in, and
  existing `admin` rows/persisted bootstrap credentials keep working. The
  username `admin` is reserved case-insensitively wherever usernames are
  validated. The default `compose.yaml` no longer mounts a bootstrap secret but
  keeps it as a commented option.
- Backup verify/restore accept a backup whose `schema_migrations` list is an
  exact prefix of the current embedded list (the next normal start migrates it);
  creating a backup still requires the exact current schema, and any other
  schema difference (including newer versions) is refused.

## Consequences

- Fresh servers are configured from Studio using the startup log code without
  curl or a hand-made token file.
- Existing installations keep their administrators, bootstrap credentials, and
  old backups; upgraded servers with a real administrator never show setup.
- `api/openapi.yaml`, Docker/local/operations docs, and ADR 0056 describe the
  new setup surface and optional bootstrap token.

## Verification

- `internal/pdm/httpapi/setup_test.go`: code generation/banner, full HTTP flow,
  logo/limits and field errors, conflicts, lockout with a controllable clock,
  ordering, body limit, concurrent finish, restart code replacement, marker
  backfill from existing admin creation, and approvals-zero projects.
- `internal/pdm/store/setup_test.go`, `internal/pdm/storage/storage_test.go`:
  atomic setup transaction/audits/marker, reserved username, migration backfill,
  startup marker method.
- `internal/pdm/backup/restore_prefix_test.go`: exact-prefix verify/restore and
  next-start migration; create still requires current schema.
- `python3 scripts/run_production_validation.py`, `scripts/run_real_release_gate.py`,
  `go test ./...`, `go vet ./...`, plus real Docker image setup smoke when
  available.
