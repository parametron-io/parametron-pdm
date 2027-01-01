# ADR 0067: Admin Server Status, Storage Self-Test, and Server-Wide Email

- Status: Accepted
- Date: 2027-01-01

## Context

Administrators need a read-only view of server health (build identity,
database, disk/memory, file storage, and email) with safe admin-triggered tests
for object storage and email. Server email must be configurable only through
`compose.yaml`, config files, and flags; project notification endpoints remain
unchanged. Responses, logs, and audit events must never include passwords, keys,
secrets, or raw S3/mail-server error text.

## Decision

- Add optional server-wide SMTP configuration (`PDM_SMTP_HOST`,
  `PDM_SMTP_PORT`, `PDM_SMTP_FROM`, `PDM_SMTP_USERNAME`,
  `PDM_SMTP_PASSWORD_FILE`, with matching YAML keys and `--smtp-*` flags).
  Without `smtp_host` email is not set up and startup works as before. When a
  host is set, port and from are required and valid; username and password file
  are optional but must be supplied together; missing/unreadable password files
  and invalid values stop startup with clear messages that never include secret
  content. Existing `smtp_allow_insecure`, `smtp_ca_file`, and `smtp_timeout`
  control TLS rules/timeouts. `use_tls` is enabled unless
  `smtp_allow_insecure` is explicitly true; encryption is `tls` on port 465,
  `starttls` on other TLS ports, otherwise `none`. Startup never waits for a
  mail server.
- Add admin-only `GET /api/v1/admin/server` returning build identity
  (`version`, `commit`, `built_at` injected by ldflags, `started_at`), nullable
  disk/memory usage, sqlite database status/size, storage state (local/s3
  description, `access_key_set`, DB-derived `used_bytes`, cached status/check
  time/safe error), and email state (host/port/encryption/from, set booleans,
  `last_sent_at`, cached status/check time/safe error). Status strings are
  `working`, `not_working`, `not_checked`, plus `not_set_up` for email. The GET
  never waits for object storage or SMTP; it only reads cached results.
- Background checks update cached state: storage self-test every minute and
  SMTP connect+sign-in (no send) at startup and hourly. Tests triggered through
  the admin endpoints run within 30 seconds and set `409 test_running` if the
  same test kind is already in flight.
- `POST /api/v1/admin/server/storage/test` writes, reads back, compares, and
  deletes a small reserved test object stored under a dedicated non-hash name
  next to the hash prefix folders. It can never be a stored user file and is
  naturally excluded from listings, backups, and quotas without special List
  rules; leftovers are removed by the storage check itself (which runs at
  startup in the background), not by `RunRecovery`. The three reserved
  storage-test methods are part of `objstore.Store`; there is no hash-key
  fallback and no separate cleanup method.
  `POST /api/v1/admin/server/email/test` with `to` sends one short email and
  returns `409 email_not_set_up` when email is not configured. A recipient
  refusal (`smtp_recipient_rejected`) returns `{ok:false,error}` but keeps the
  email status `working` with `error: null` because connection/auth succeeded.
  Responses return `{ok: true, duration_ms}` or `{ok: false, error}`.
- Successful server email test audit metadata records `sent_at`; at startup
  `last_sent_at` is restored from the last successful `server.email_tested`
  audit event (falling back to its `created_at`).
- S3 and SMTP failures are mapped to deterministic secret-free codes/messages;
  raw provider/server error text is never returned, logged, or stored in audit
  metadata. Admin tests record `server.storage_tested` / `server.email_tested`
  audit events with the acting admin, `ok`, `duration_ms`, and error code only.
- Build identity is injected into the server image at build time
  (`Version`, `Commit`, `BuiltAt`); CI computes the short commit and build time
  and its image smoke test verifies `/api/v1/admin/server`.
- Compose documents commented SMTP variables and secret mount; project-level
  email endpoints and their TLS/config behavior are unchanged.

## Consequences

- Admins can inspect/try storage and email without exposing secrets or blocking
  the status endpoint on slow dependencies.
- Invalid server email configuration fails fast at startup; unreachable mail
  servers only affect reported status.
- CI-built images report their real version, commit, and build time.

## Verification

- Config tests cover defaults, config file/env/flag precedence, password files,
  incomplete/invalid SMTP settings, and secret-free errors.
- Service/HTTP tests cover every storage/email status, refused SMTP password,
  unresponsive mail server, server without TLS, insecure `none` encryption,
  storage full/read-only/wrong-key classification, `test_running` and
  `email_not_set_up` conflicts, 30-second bounded tests, cached no-wait GET,
  secret scanning of responses/logs/audit events, a checked-in user file with
  the test object's exact content surviving storage checks and backup,
  non-hash reserved test-object exclusion and startup/check cleanup,
  recipient-refused email keeping `working`, `last_sent_at` restoration, and
  build-info injection.
- CI image smoke verifies `/api/v1/admin/server` version, commit, and built_at.
