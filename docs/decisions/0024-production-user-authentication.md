# ADR 0024: Production User Authentication, Sessions, API Tokens, and User Administration

- Status: Accepted
- Date: 2026-12-26

## Context

Task #46 replaces bootstrap-only operational authentication with a production
identity model for PDM users: local username/email + password login, short-lived
hashed session tokens, revocable user API tokens, bounded user administration
and project-user discovery, and a rotatable/disable-able break-glass bootstrap
credential with a migration path to normal accounts.

## Decision

- **Schema (migration `0016`):**
  - `users.disabled_at` nullable timestamp (disabled accounts cannot log in and
    their existing sessions/API tokens are rejected/revoked).
  - `user_sessions`: id, user_id, unique hashed token, expiry, revocation,
    last-used, user-agent/ip metadata, created_at.
  - `user_api_tokens`: id, user_id, name, non-secret display prefix, unique
    hashed token, optional expiry, revocation, last-used, created_at.
  - `bootstrap_credentials`: singleton (`id=1`) hashed break-glass token,
    disabled timestamp, timestamps, updated_by user.
- **Password and token handling:** local passwords are hashed with
  PBKDF2-HMAC-SHA256 (`210000` iterations, random 16-byte salt, 32-byte key)
  encoded as `pbkdf2-sha256$iterations$salt$hash`; verification uses
  constant-time comparison. Unknown-user/disabled/invalid-password logins
  perform dummy derivation to reduce timing differences and return generic
  `401 invalid_credentials`. Raw bearer tokens are generated from 32 random
  bytes with prefixes (`pdp_sess_`, `pdp_api_`, `pdp_boot_`) and never stored
  at rest: only SHA-256 hex hashes are persisted; API token listings expose
  only metadata and a short display prefix. Password/token material is never
  returned by list/get APIs, logged, or written to audit metadata.
- **Login/session lifecycle:** `POST /api/v1/auth/login` accepts exact username
  or email plus password, issues a `12h` bearer session token returned once
  with expiry/user, and audits `auth.login_succeeded` (no token/hash).
  Failures audit `auth.login_failed` (username/reason only, no password).
  `POST /api/v1/auth/logout` revokes the current session or API token;
  `GET /api/v1/auth/me` returns the authenticated user. Session/API token lookup
  verifies expiry, revocation, and active user state before resolving the actor.
- **API tokens:** `POST /api/v1/auth/tokens` issues a self-service token (name
  required; optional `expires_at` RFC3339 future timestamp; default 90 days,
  maximum 366 days) returning the raw token once plus metadata; `GET
  /api/v1/auth/tokens` lists own token metadata in ascending id order;
  `DELETE /api/v1/auth/tokens/{id}` revokes an owned token (idempotent
  metadata response). API tokens inherit the user's RBAC permissions and are
  disabled/revoked together with the account. Audit actions:
  `auth.api_token_created`, `auth.api_token_revoked` (metadata ids/name/prefix
  only).
- **User administration/discovery:** instance-admin-only
  `POST /api/v1/users` (username/email/password required, optional
  `is_instance_admin`, PBKDF2 hash, audit `auth.user_created`),
  `GET /api/v1/users` (bounded id-ascending limit/offset), `GET
  /api/v1/users/{id}` (instance admin or self), `POST
  /api/v1/users/{id}/disable` and `/enable`. Disabling revokes all active
  sessions/API tokens in the same transaction, rejects disabling one's own
  account and disabling the last active instance admin (`409 self_lockout`),
  and audits `auth.user_disabled`/`auth.user_enabled`. Re-enabling does not
  resurrect previously revoked tokens. `GET
  /api/v1/projects/{project}/users` returns unique project owner + concrete
  team members to visible project members/admins for Studio team lookup.
  Validation codes: `invalid_username`, `invalid_email`, `invalid_password`,
  `user_exists` (409), `user_not_found` (404), `api_token_not_found` (404).
- **Break-glass bootstrap credential:** server startup seeds
  `bootstrap_credentials` from the configured `--bootstrap-token` only when no
  row exists (`auth.bootstrap_initialized`); existing rotated/disabled state is
  never overwritten by restarts/config. The handler uses persisted hash state
  when present and only falls back to legacy static config comparison when no
  row exists (preserving existing deployments/tests). `POST
  /api/v1/auth/bootstrap/rotate` (active instance admin) returns a new
  `pdp_boot_` token once, replaces the hash, clears disabled state, and audits
  `auth.bootstrap_rotated`; old tokens/config fallback stop authenticating once
  state exists. `POST /api/v1/auth/bootstrap/disable` disables bootstrap
  authentication (`auth.bootstrap_disabled`); normal user sessions/API tokens
  continue working, and an instance admin can rotate again to re-enable.
  Bootstrap admin cannot log in with a password until a normal user account is
  created through the admin API, providing the migration path.
- **Middleware wiring:** `TokenAuthenticator` in `httpapi.Config` remains an
  optional test/pluggable-provider hook; built-in resolution order is persisted
  bootstrap credential state (or legacy static fallback when unconfigured),
  built-in session/API token lookup through the service, then optional custom
  authenticator. Credential failures return `401 unauthorized` with
  `WWW-Authenticate: Bearer`.
- **Tests/docs:** password/token unit tests; service tests for user CRUD/RBAC,
  login/session/logout, API token issue/list/revoke/expiry/logout, disable/
  enable/self-lockout/token revocation, bootstrap initialize/rotate/disable,
  project-user lookup, and full secret-redaction audit scan; HTTP tests for all
  routes, invalid inputs, RBAC/401/403/404/409, and bootstrap rotation/disable
  transitions. OpenAPI and docs are synchronized.

## Consequences

- Non-bootstrap users can authenticate with short-lived sessions or revocable
  API tokens; bootstrap admin becomes an explicit break-glass mechanism that can
  be rotated/disabled after normal admin accounts exist.
- Password and token material is hashed/redacted across API, audit, and logs;
  disabled users lose access immediately and cannot be silently re-enabled with
  old tokens.

## Boundaries

This decision does not implement external OIDC/SAML federation, MFA, self-service
password reset/change flows, session listing/admin session revocation beyond
logout/disable, or Studio desktop login UI. The authenticator boundary remains
pluggable for those future providers.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
- [ADR 0006: Bootstrap Identity and Bearer-Token Authentication](0006-bootstrap-identity-and-bearer-auth.md)
- [ADR 0009: Declarative RBAC](0009-declarative-rbac-and-effective-permissions.md)
