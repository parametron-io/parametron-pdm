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
- **Runner onboarding, self-check, and isolation (#133):**
  - Environment variables: `PARAMETRON_SERVER`, `PARAMETRON_JOIN_KEY`,
    `PARAMETRON_ALLOW_COMMANDS` (`true` adds `shell`; default `engine` only),
    and `PARAMETRON_RUNNER_DATA` (default `./runner-data`). CLI flags win over
    environment variables, and legacy `--token` mode keeps its existing defaults
    and behavior.
  - On a new join key (different SHA-256 hash from the saved state), the runner
    generates a `pdp_runner_` token, writes `pending-join.json` atomically with
    mode `0600`, calls `POST /api/v1/runner/join`, and only on success replaces
    `state.json` (mode `0600`) with `{server, token, runner_id, join_key_hash}`.
    Lost join responses reuse `pending-join.json` idempotently. A changed
    `PARAMETRON_SERVER` without a new key is saved only after registration
    succeeds.
  - Runner runs self-checks after joining, at every start, and whenever a
    heartbeat response returns `check_requested: true`: optional `HEAD` reachability
    against `storage_origin` without following redirects (any HTTP response
    counts as reached), followed by `parametron-freecad smoke` (`status: ok`
    within 60s; `freecadVersion` sent as `cad_version`). On failed checks, the
    runner takes no jobs, heartbeats every 5s, and retries the check every 1m.
  - One-line status/error messages are logged without keys or tokens, repeated
    only when changed or every 10 minutes. Connection/certificate errors (at
    startup or while running) back off exponentially up to 1m, suppress repeat
    heartbeat warnings, and log `Connected to ... Ready for work.` again when
    the server returns; refused keys/tokens keep the runner running and retry
    every 1m.
  - Both `EngineExecutor` and `ShellExecutor` run with a minimal allowed
    environment (`PATH`, `HOME`, `TMPDIR`, `LANG`; Engine also forwards
    `PARAMETRON_FREECAD_RUNTIME` and `PARAMETRON_FREECAD_BIN` when set; shell
    also accepts declared non-reserved variables). When started as root with
    `--job-user`, the runner executes jobs as that non-root user with job
    directories owned by it so jobs cannot read the `0700`/`0600` data directory
    or `/proc/<runner-pid>/environ`. Everything a job has written (report,
    record package, artifacts, and upload re-opens) is read through
    `os.OpenRoot` on the job folder and must be a regular file, rejecting
    symlinks escaping the job folder.
- **Boundaries:** Signed URLs, direct runner-to-S3 transfers (ADRs 0002/0026),
  existing enrollment/credential endpoints, and legacy shared-token compatibility
  remain unchanged. The runner opens no listening port.
