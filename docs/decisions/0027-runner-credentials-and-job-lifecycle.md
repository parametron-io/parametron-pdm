# ADR 0027: Runner Credentials, Runner State Transitions, and Job Cancel/Retry/Stale Recovery

- Status: Accepted
- Date: 2026-12-26

## Context

Task #49 hardens the PDM runner protocol for production: per-runner
enrollment/registration credentials that are hashed at rest and
rotatable/revocable, explicit migration from the shared legacy runner token,
deterministic stale/offline runner state transitions, authorized job
cancellation and retry/requeue, job-token invalidation/lease handling, and
policy-driven recovery of jobs left running by stale/offline/revoked runners.

## Decision

- **Schema (migration `0017`):**
  - `runners` gains `state` (`online`, `stale`, `offline`, `revoked`; the
    legacy `status` column stays synchronized as `online`/`offline` for
    compatibility), `revoked_at`, and `state_changed_at`. Existing rows are
    backfilled from `status`/heartbeat/created timestamps.
  - `runner_credentials`: id, runner_id, unique `token_hash`, non-secret
    display `token_prefix`, label, created_at, optional expires_at,
    revoked_at, last_used_at. Raw per-runner tokens use the `pdp_runner_`
    prefix (32 random bytes hex) and are returned only once in the
    registration/enrollment/rotation response; only SHA-256 hashes are stored.
  - `jobs` gains `attempt_count` (incremented on manual retry and stale
    requeue).
- **Configuration:** `runner_legacy_token_enabled` / `--runner-legacy-token-enabled`
  / `PDM_RUNNER_LEGACY_TOKEN_ENABLED` (default `true` for explicit
  legacy/hybrid migration; when `false`, the shared runner token is rejected
  and `runner-token` may be omitted), `runner_stale_after` (default 90s),
  `runner_offline_after` (default 5m, must be >= stale), `job_lease_duration`
  (default 30m; job-scoped token/lease lifetime), and `stale_job_policy`
  (`requeue` default or `fail`). Validation is deterministic and rejects
  invalid durations/policies.
- **Per-runner credential lifecycle and migration:**
  - Shared legacy runner token (`--runner-token`) remains accepted for
    register/heartbeat/pick only while `runner_legacy_token_enabled=true`, and
    is bound per runner via the legacy `runners.token_hash` for compatibility.
  - Legacy `POST /api/v1/runner/register` with the shared token upserts the
    runner, rotates any existing active per-runner credential, issues a new
    per-runner credential (`runner.credential_issued` audit, metadata
    id/prefix/label only), and returns the raw token once as `runner_token`.
    The runner worker adopts it for subsequent heartbeat/pick calls; existing
    legacy clients that ignore `runner_token` continue working while legacy
    mode is enabled.
  - Registering with a per-runner credential authenticates the runner, requires
    exact name and scope match (`runner_identity_mismatch` /
    `runner_scope_mismatch`), updates metadata, preserves credentials, and
    transitions to online with audit.
  - Instance-admin APIs: `POST /api/v1/runners` enrolls an offline runner and
    returns a one-time credential (`runner_exists` on duplicate, used for
    strict mode/bootstrap enrollment); `GET /api/v1/runners` (bounded
    id-ascending list) and `GET /api/v1/runners/{id}` expose reconciled runner
    state; `POST /api/v1/runners/{id}/credentials/rotate` revokes active
    credentials and returns a new raw token once
    (`runner.credential_rotated`); `GET /api/v1/runners/{id}/credentials`
    lists metadata without hashes/tokens; `DELETE /api/v1/runners/{id}/credentials`
    revokes all active credentials; `POST /api/v1/runners/{id}/revoke` marks
    the runner revoked, clears its legacy token hash, revokes credentials
    (`runner.revoked`), and recovers its running jobs under the configured
    stale-job policy. Revoked runners cannot re-register, heartbeat, pick, or
    receive new credentials (`runner_revoked`). Non-admins receive 403.
  - Raw credential tokens, hashes, and secret material never appear in audit,
    logs, lists, or errors.
- **Stale/offline state transitions:** Heartbeat age drives deterministic
  reconciliation (`ReconcileRunnerStates`, invoked by recovery passes and
  admin runner reads): fewer than `runner_stale_after` -> `online`, between
  stale and offline -> `stale`, at/after `runner_offline_after` -> `offline`
  (`runner.stale`/`runner.offline` audit with previous/new state; idempotent
  when unchanged). Admin-enrolled runners with no heartbeat stay `offline`
  until credential registration/heartbeat. Heartbeat/registration brings
  stale/offline runners back online with `runner.online` audit. Pick requires
  an online runner (`runner_not_online` 409 otherwise).
- **Job token/lease and cancellation/retry:**
  - Job-scoped tokens use `job_lease_duration` (configurable, default 30m);
    expired/revoked tokens return `invalid_job_token` (401).
  - `POST /api/v1/jobs/{id}/cancel` requires `repo:write`; allowed only for
    `queued`/`running` jobs; sets `canceled` with explicit canceled failure,
    `finished_at`, invalidates job tokens, removes artifacts and artifact quota
    reservations, and audits `job.canceled` (actor, previous status/runner,
    reason). Terminal jobs cannot be canceled again (`invalid_job_state` 409).
  - `POST /api/v1/jobs/{id}/retry` (alias `/requeue`) requires `repo:write`;
    allowed only for `failed`/`canceled` jobs; transitions to `queued`, clears
    runner/lease/failure/result state, increments `attempt_count`, invalidates
    tokens, removes artifacts/artifact quota reservations, and audits
    `job.requeued`. Queued/running/passed jobs return `invalid_job_state` 409.
- **Stale job recovery:** Recovery passes (`RunRecovery`) reconcile runner
  states then recover `running` jobs assigned to `stale`/`offline`/`revoked`/
  missing runners or whose job lease/token expired:
  - `stale_job_policy=requeue` (default): returns the job to `queued`, clears
    runner/lease/result state, increments `attempt_count`, invalidates job
    tokens, releases artifact quota reservations, and audits `job.requeued`
    with reason (`runner_stale`, `runner_offline`, `runner_revoked`,
    `runner_missing`, `lease_expired`) and recovered metadata.
  - `stale_job_policy=fail`: marks the job `failed` with deterministic failure
    code equal to the reason, finished timestamp, invalidates tokens, releases
    reservations, and audits `job.failed`.
  Old runner completion requests after recovery fail with `invalid_job_token`.
  Recovery results expose `runners_marked_stale`, `runners_marked_offline`,
  `jobs_requeued`, `jobs_failed` and main logs them on recovery passes.
- **Tests/docs:** store tests for credential/state transitions/audits, job
  cancel/retry/token invalidation/quota cleanup/stale and lease recovery;
  service tests for legacy->credential migration, strict mode, rotation,
  revocation, enrollment, RBAC, stale/offline/lease policies, cancel/retry
  state rules and audit redaction; HTTP tests for all new endpoints,
  strict-mode shared-token rejection, per-runner auth, and token redaction;
  runner worker test confirming adoption of the issued per-runner credential;
  config precedence/validation tests. OpenAPI, README, docs-map, architecture,
  local-development migration guide, and testing strategy synchronized.

## Consequences

Production deployments can migrate runners from the shared token to unique
revocable credentials and then disable legacy mode; crashed/stale runners no
longer hold jobs indefinitely; operators can cancel/retry jobs deterministically
with complete audit evidence and immediate job-token invalidation.

See [ADR 0059](0059-runner-join-keys.md) for the one-time join-key onboarding
flow, self-check/protocol gating, and Studio runner phase view added on top of
this lifecycle.

## Boundaries

This decision does not add runner fleet provisioning, push-based job
cancellation into a running executor process (cancel/requeue invalidates tokens
and state; the polling runner observes failure on next completion attempt),
automatic infinite-retry budgets, credential expiry rotation jobs, or external
identity providers for runners. Existing Engine CLI invocation semantics and
normal pick/complete/artifact flows remain unchanged.

## Related architecture

- [ADR 0007: Runner Protocol and Job Lifecycle](0007-runner-protocol-and-job-lifecycle.md)
- [ADR 0024: Production User Authentication](0024-production-user-authentication.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
