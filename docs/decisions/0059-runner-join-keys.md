# ADR 0059: One-Time Runner Join Keys and Readiness Checks

- Status: Accepted
- Date: 2026-12-31

## Context

`POST /api/v1/runners` requires the caller to know `os`, `engine_version`, and
`license_slots` ahead of time and returns a permanent credential. To let Studio
connect a runner using only the PDM address and a single short-lived key — while
keeping all network connections outbound from the runner — PDM needs one-time
join keys, runner-generated tokens, self-check/protocol gating, and a unified
`phase` view for Studio.

## Decision

- **Join keys (instance admin):**
  - `POST /api/v1/runners/join-keys` accepts `{name, project_id}` (`project_id:
    null` for global scope), creates a runner waiting to join, and returns
    `201` with `{runner, join_key, expires_at}`. Join keys use 20 unbiased random
    characters from `abcdefghjkmnpqrstuvwxyz23456789` formatted as
    `join-xxxxx-xxxxx-xxxxx-xxxxx`, expire after 1 hour, and only their SHA-256
    hash is stored. Active runner name conflicts return `409 runner_exists`.
  - `POST /api/v1/runners/{id}/join-key` (no body) replaces an existing runner's
    join key, immediately revokes all active credentials and clears its old join
    key, `last_heartbeat_at`, and check state (`status`, `code`, `detail`,
    `requested`), marks it offline so any running job is recovered under the
    existing stale-job policy, and does not revoke the runner.
- **Unauthenticated join:**
  - `POST /api/v1/runner/join` accepts `{join_key, token}`. The runner generates
    its own `pdp_runner_` token with at least 32 random bytes; PDM validates the
    format/entropy and stores only its SHA-256 hash.
  - Joining claims the key atomically (exactly one concurrent caller wins).
    Retrying the same key with the same token returns the same `200` response
    until the key expires. Errors: `401 invalid_join_key`, `409 join_key_used`,
    `410 join_key_expired`, `400 invalid_request`.
- **Register, heartbeat, and pick gating:**
  - Per-runner credentials may omit `name` and `scope` in
    `POST /api/v1/runner/register`; sent values that differ are still rejected.
  - Shared-token (`PDM_RUNNER_TOKEN`) registration returns `403 runner_revoked`
    when no active runner has the name and a revoked runner does, and
    `409 runner_exists` when the active runner was created with or joined via a
    join key (`join_expires_at` is set).
  - Optional registration fields: `protocol` (server version `1`), `version`,
    `cad_version`, and `check` (`{status, code, detail}`, `detail` <= 500
    chars). Heartbeats also accept `check`.
  - `POST /api/v1/runner/register` and `GET /api/v1/runners` include
    `storage_origin` (`null` for local storage, otherwise `<scheme>://<host>:<port>`
    derived from signed object URLs, including bucket host names).
  - `POST /api/v1/runners/{id}/check` (instance admin, `202`) sets `check` to
    `pending` and sets `check_requested: true` on subsequent heartbeat responses
    until the runner reports `passed` or `failed`.
  - `POST /api/v1/runner/tasks/pick` returns no job while `check` is `pending`
    or `failed`, or when reported `protocol != 1`. Runners omitting both fields
    keep existing behavior.
- **Studio view and revocation:**
  - `GET /api/v1/runners` excludes revoked runners, while
    `GET /api/v1/runners/{id}` still returns them. Migration `0024` replaces the
    inline `UNIQUE` constraint on `runners.name` with a partial unique index
    (`WHERE state != 'revoked'`) so revoked runner names can be reused while old
    job history stays intact.
  - Runner responses include `phase` (priority: `waiting`, `join_expired`,
    `offline`, `update_needed`, `checking`, `problem`, `working`, `ready`;
    revoked runners always report `offline`), `joined_at`, `join_expires_at`,
    `version`, `cad_version`, `check`, `project`, and `current_job`.
    `GET /api/v1/runners` also returns `runner_image`
    (`ghcr.io/parametron-io/parametron-runner:<version|dev>`) and
    `storage_origin`.
- **Security and audit:**
  - Raw join keys and tokens never appear in logs, audit events, errors, or list
    responses. Audits record `runner.join_key_created`, `runner.joined`, and
    `runner.check_requested`.
- **Boundaries:** Signed URLs, direct runner-to-S3 transfers (ADRs 0002/0026),
  existing enrollment/credential endpoints, and legacy shared-token compatibility
  remain unchanged.
