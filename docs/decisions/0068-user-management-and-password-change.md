# ADR 0068: User Management, Temporary Passwords, and Self-Service Password Change

- Status: Accepted
- Date: 2027-01-01

## Context

Admins need to inspect what an account owns and uses, correct identity fields,
set a temporary password, end sessions/tokens, and deactivate an account with
optional lock release. Users need a password-change endpoint that also works
while `must_change_password` is set. Names, status codes, and error codes are a
contract with Studio.

## Decision

- Migration 0027 adds `users.last_sign_in_at` (backfilled from the latest stored
  session `created_at` per user, else `null`) and
  `users.must_change_password` (default `0`, existing users unchanged). Login
  updates `last_sign_in_at`.
- New `server.yaml`/admin-settings key `defaults.user.change_temporary_password`
  (built-in default `true`, optional in YAML, required in PUT
  `/api/v1/admin/settings`). It supplies `must_change_password` when omitted on
  `POST /api/v1/admin/users`.
- Admin-only user routes:
  - `GET /api/v1/admin/users?limit&offset`: username-sorted summaries with
    `total` and per-user owner/project/session/access_tokens/account fields.
    `access_tokens` counts unrevoked, unexpired tokens that work now (the same
    valid-token set reported by sign-out) inside the same SQL statement with no
    per-row query.
  - `GET /api/v1/admin/users/{id}`: same fields plus projects (owner/archived
    and team slug/name memberships) and checked-out repositories (one per
    repository with earliest lock time).
  - `POST /api/v1/admin/users`: create with optional temporary password,
    `must_change_password`, and `send_email`; answer carries `email` status
    `sent`/`failed`/`not_requested`.
  - `PATCH /api/v1/admin/users/{id}`: also accepts `username` and `email` with
    existing validation/unique checks and `409 user_exists`; updates by user id
    so historical audit/git records keep old names.
  - `POST /api/v1/admin/users/{id}/password`: sets temporary password, revokes
    every session and API token, forces change at next sign-in, and rejects
    self (`self_lockout`), disabled target (`user_disabled`), and built-in
    server account (`server_account`).
  - `POST /api/v1/admin/users/{id}/sign-out`: revokes all sessions and API
    tokens, returns counts of sessions/tokens that were still valid, rejects
    self/server account; audit records the same valid counts.
- `POST /api/v1/users/{id}/disable` accepts optional JSON `release_locks: true`;
  disable, session/token revocation, lock deletion, and audit happen in one
  transaction. Empty body preserves previous behavior. Lock deletion and
  check-in intent verification serialize in SQLite transactions so concurrent
  disable+check-in ends either with a complete check-in or with the lock gone,
  never a half state.
- `send_email: true` requires `server_address` (`http`/`https`, host and
  optional port; without a port the email uses the address without a port) and
  configured server email. Without server email the request returns
  `409 email_not_set_up` before changing anything. Email carries server address,
  username, and temporary password; failed delivery is reported as
  `email: "failed"` without undoing the change. Passwords never appear in
  answers, logs, or audit metadata.
- `POST /api/v1/auth/password` is available to every authenticated user,
  including must-change users: verifies `current_password` (`403 wrong_password`
  with the same per-IP rate limit middleware as sign-in), enforces difference
  (`400 password_unchanged`) and minimum length (`400 invalid_password`), and
  writes only if the checked password hash is still current in the write
  transaction (otherwise `403 wrong_password`, so a concurrent admin reset
  wins). It clears `must_change_password`, ends all other sessions keeping the
  current session, leaves API access tokens unchanged, and writes secret-free
  `auth.password_changed` audit. `CreateSession` rechecks inside its transaction
  that the password hash is unchanged and the account is enabled, else login
  returns `401 invalid_credentials`; `POST /api/v1/users` keeps its old request
  fields (no `must_change_password`, `send_email`, or `server_address`).
- While `must_change_password` is set, HTTP authentication middleware allows
  only `GET /api/v1/auth/me`, `POST /api/v1/auth/password`,
  `POST /api/v1/auth/logout`, and public routes; all other authenticated routes
  return `403 password_change_required`. Login (`UserSession`) and `/auth/me`
  include `must_change_password` and `min_password_length`.
- Every change to the built-in passwordless server account returns
  `409 server_account` (including disable/enable, rename, password reset,
  sign-out, and self password change).
- PR #160 cleanup: the three reserved admin storage-test methods live directly
  on `objstore.Store`; the hash-key fallback and
  `CleanupServerStorageTestObject` are removed.

## Consequences

- Users are never deleted; history retains old names while current identity
  resolves everywhere by user id.
- Temporary-password email failures do not roll back account/password changes,
  and secrets stay confined to request input and the email body.
- Must-change users cannot reach other API surface until they choose a new
  password.

## Verification

- Tests cover each request/error as admin, manager, member, and unauthenticated,
  the all-route must-change gate, migration 0027 backfill, rename continuity of
  sessions/teams/locks/ownership/history, concurrent disable `release_locks`
  with check-in, temporary-password email success/failure without undo,
  server-account guards, and secret scanning of responses/logs/audit events.
