# Admin Server Status and Server-Wide Email

Administrators read server status at `GET /api/v1/admin/server` and can run
safe storage/email tests. Values shown here are configured in `compose.yaml`,
config files, or flags; nothing is changed through these endpoints. See
[ADR 0067](../decisions/0067-server-status-and-server-email.md).

## Server-wide email configuration

```yaml
smtp_host: "smtp.acme.example"
smtp_port: 587
smtp_from: "parametron@acme.example"
smtp_username: "parametron"
smtp_password_file: "/run/secrets/pdm_smtp_password"
# Existing TLS/timeout settings:
smtp_allow_insecure: false
smtp_ca_file: ""
smtp_timeout: "20s"
```

Equivalent environment variables are `PDM_SMTP_HOST`, `PDM_SMTP_PORT`,
`PDM_SMTP_FROM`, `PDM_SMTP_USERNAME`, and `PDM_SMTP_PASSWORD_FILE`; flags are
`--smtp-host`, `--smtp-port`, `--smtp-from`, `--smtp-username`, and
`--smtp-password-file`. Existing `smtp_allow_insecure`, `smtp_ca_file`, and
`smtp_timeout` still apply.

- Without `smtp_host`, email is not set up (`status: "not_set_up"`) and
  everything works as before.
- With `smtp_host`, port (1–65535) and a valid sender address are required;
  username and password file are optional but must be provided together.
  Invalid or incomplete settings stop startup with a clear secret-free message.
  An unreachable mail server never blocks startup.
- TLS rules follow the existing mail transport: port 465 uses `tls`, other
  ports require STARTTLS (`starttls`), and `smtp_allow_insecure: true` permits
  plaintext (`none`). Project notification email endpoints are unchanged.

## Status endpoint

`GET /api/v1/admin/server` is admin-only and never waits for object storage or
SMTP; it returns the last cached check state.

- Build identity: `version`, `commit`, `built_at` (injected at image build),
  and `started_at`.
- `disk` and `memory`: usage of the data folder and container limit (or host);
  unreadable values are `null`.
- `database`: `status`, `type` (`sqlite`), and `size_bytes`.
- `storage`: cached status (`working`, `not_working`, `not_checked`), backend
  `type` (`local` or `s3`), `address`/`bucket` (`null` locally),
  `access_key_set`, DB-derived `used_bytes`, `checked_at`, and safe `error`.
- `email`: cached status (`working`, `not_working`, `not_checked`,
  `not_set_up`), `host`, `port`, `encryption` (`starttls`, `tls`, `none`),
  `from`, `username_set`, `password_set`, `last_sent_at`, `checked_at`, and
  safe `error`.

Storage is checked by a small self-test every minute; the mail server is
checked by connecting and signing in (without sending) at startup and hourly.

## Admin tests

Both endpoints are admin-only, answer within 30 seconds, update cached status,
and write an audit event for the acting admin. A concurrent test of the same
kind returns `409 test_running`.

```bash
curl -H "Authorization: Bearer $ADMIN" http://127.0.0.1:8080/api/v1/admin/server
curl -X POST -H "Authorization: Bearer $ADMIN" \
  http://127.0.0.1:8080/api/v1/admin/server/storage/test
curl -X POST -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"to":"admin@acme.example"}' \
  http://127.0.0.1:8080/api/v1/admin/server/email/test
```

Results are `{"ok":true,"duration_ms":...}` or
`{"ok":false,"error":{"code":"...","message":"..."}}`. Email test without server
email returns `409 email_not_set_up`.

The storage test writes a reserved test object under a dedicated non-hash name
next to the hash prefix folders, reads and compares it, and deletes it. It can
never be a stored user file (a user file with the same content keeps working),
never appears in listings, backups, or quotas, and leftovers are cleaned by the
storage check itself at startup. A recipient-refused test email
(`smtp_recipient_rejected`) returns `ok: false` while keeping email status
`working` with `error: null`; `last_sent_at` is restored at startup from the
last successful `server.email_tested` audit event. Error codes/messages from
S3 and mail servers are deterministic and secret-free; passwords, keys,
secrets, and raw provider/server error text never appear in answers, logs, or
audit events.
