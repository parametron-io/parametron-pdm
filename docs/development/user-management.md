# User Management and Password Change

Admins manage accounts through `/api/v1/admin/users` without deleting users.
See [ADR 0068](../decisions/0068-user-management-and-password-change.md) and
[ADR 0074](../decisions/0074-sign-in-attempt-wait.md) (sign-in waits).

## Admin user endpoints

All are admin-only (`403 forbidden` for managers/members; `401` without
sign-in). Every change writes an audit event with the acting admin; passwords
never appear in answers, logs, or audit metadata. Changes to the built-in
passwordless server account return `409 server_account`.

- `GET /api/v1/admin/users?limit&offset` — username-sorted list with `total`.
  Per user: `id`, `username`, `email`, `role`, `project_limit`,
  `project_limit_source`, `projects_owned`, `projects_count` (owned or in a
  team), `created_at`, `last_sign_in_at`, `disabled`, `must_change_password`,
  `sessions` (valid), `access_tokens` (unrevoked and unexpired tokens that work
  now, the same tokens counted by sign-out), `server_account`.
- `GET /api/v1/admin/users/{id}` — the same fields plus:
  - `projects`: `id`, `slug`, `name`, `owner`, `archived`, `teams`
    (`slug`, `name`).
  - `checked_out`: `project`, `repository`, `since`, one entry per repository.
- `POST /api/v1/admin/users` — `username`, `email`, `password`, `role`,
  `must_change_password`, `send_email` (and `server_address` when sending).
  `must_change_password` defaults to `defaults.user.change_temporary_password`
  (`true` built in). The answer includes `email`: `sent`, `failed`, or
  `not_requested`.
- `PATCH /api/v1/admin/users/{id}` — takes `username` and `email` in addition to
  existing `role`/`project_limit` fields, with validation and `409 user_exists`.
  Identity stays by user id; old audit/commit history keeps the old name.
- `POST /api/v1/admin/users/{id}/password` — `password`, optional `send_email`
  (and `server_address`); ends every session and access token of that user and
  forces a new password at next sign-in. Self reset `409 self_lockout`,
  disabled target `409 user_disabled`.
- `POST /api/v1/admin/users/{id}/sign-out` — ends every session and access token
  and returns `sessions` and `tokens` counts of what was still valid (same in
  the audit event); self `409 self_lockout`.

`send_email: true` requires `server_address` with only `http`/`https` scheme,
host, and optional port (without a port the email has the address without a
port). The email contains the address, username, and temporary password.
Without server email configured the request returns `409 email_not_set_up` and
changes nothing. A failed email reports `email: "failed"` and does not undo the
user/password change.

## Disabling with lock release

`POST /api/v1/users/{id}/disable` accepts optional JSON `{"release_locks": true}`.
Disabling, revoking sessions/tokens, and releasing all locks owned by the user
happen in one transaction. An empty body keeps the previous behavior (locks are
not released). Concurrent disable+release and check-in either complete the
check-in or see the lock gone; no half state remains.

## Choosing a password

`POST /api/v1/auth/password` is available to every signed-in user with
`current_password` and `new_password`:

- Wrong current password: `403 wrong_password`; wrong current passwords share
  the account's sign-in wait counter, so the fifth starts a short wait and
  returns `429 too_many_sign_ins` (`details.retry_after_seconds`,
  `Retry-After`) and an active wait blocks the password check (even with the
  correct current password). A correct current password resets the counter.
- New equals current: `400 password_unchanged`.
- Weak password: `400 invalid_password` with `minLength` details.
- Success clears `must_change_password` and ends all other sessions while
  keeping the current session; API access tokens are not affected. The write
  only succeeds if the checked password hash is still current, so an admin
  reset always wins (`403 wrong_password` otherwise). Sign-in also rechecks the
  password hash and enabled state in the session-creation transaction.

`POST /api/v1/users` keeps its old request fields; `must_change_password`,
`send_email`, and `server_address` belong only to `POST /api/v1/admin/users`.

While `must_change_password` is set, only `GET /api/v1/auth/me`,
`POST /api/v1/auth/password`, `POST /api/v1/auth/logout`, and public requests
work; everything else returns `403 password_change_required`. Login and
`/auth/me` report `must_change_password` and `min_password_length`.

## Migration and settings

Migration 0027 adds `last_sign_in_at` (backfilled from the latest stored session
per user where any exist, else `null`) and `must_change_password` (default
`false` for all existing users). `defaults.user.change_temporary_password`
(default `true`) is part of `server.yaml` and `/api/v1/admin/settings` like
other defaults.
