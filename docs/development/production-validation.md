# Production Validation Targets

> Part of [Release validation](production-operations-runbook.md#release-validation)
> in the Production Operations Runbook.

This document defines the opt-in, bounded production validation targets for
load/soak, failure injection, and upgrade/backup compatibility. The default
`go test ./...` suite stays fast and hermetic: every validation test skips
unless its explicit gate environment variable is set.

## CI stages

`.github/workflows/production-validation.yml` runs three independent stages on
manual dispatch, a weekly schedule (`0 3 * * 1`), or a pull request labeled
`production-validation`:

| Stage | Gate env | Test target | Package |
| --- | --- | --- | --- |
| `load` | `PARAMETRON_LOAD_SOAK=1` | `TestLoadSoakValidation` | `./internal/pdm/e2e` |
| `failure` | `PARAMETRON_FAILURE_INJECTION=1` | `TestFailureInjectionValidation` | `./internal/pdm/e2e` |
| `upgrade` | `PARAMETRON_UPGRADE_VALIDATION=1` | `TestUpgradeBackupKeyRotationValidation` | `./internal/pdm/backup` |

Run all stages locally with the wrapper (requires Nix; writes reports; leaves
workspace for evidence):

```bash
nix develop --command python3 scripts/run_production_validation.py \
  --stage all \
  --workspace /tmp/parametron-pdm-production-validation \
  --report /tmp/parametron-pdm-production-validation/production-validation-report.json
```

Run one stage:

```bash
nix develop --command python3 scripts/run_production_validation.py \
  --stage failure \
  --workspace /tmp/pdm-validation-failure
```

Direct opt-in Go commands (no wrapper) are equivalent and preserve bounded
override environment variables:

```bash
nix develop --command env PARAMETRON_LOAD_SOAK=1 \
  go test ./internal/pdm/e2e -run '^TestLoadSoakValidation$' -count=1 -v
nix develop --command env PARAMETRON_FAILURE_INJECTION=1 \
  go test ./internal/pdm/e2e -run '^TestFailureInjectionValidation$' -count=1 -v
nix develop --command env PARAMETRON_UPGRADE_VALIDATION=1 \
  go test ./internal/pdm/backup -run '^TestUpgradeBackupKeyRotationValidation$' -count=1 -v
```

The wrapper requires `nix`, runs each stage in the PDM Nix devShell, verifies
the expected test pass marker is present (and that the test was not skipped),
records exit code/command/bounded env/status, writes
`production-validation-report.json` (`schemaVersion: "1.0"`, `status:
"passed"|"failed"`, PDM revision, stages), and exits non-zero on any failure.
It does not silently skip.

## Bounded load/soak stage

`TestLoadSoakValidation` exercises bounded concurrent behavior with default
CI-sized parameters:

| Env variable | Default | Allowed range | Meaning |
| --- | --- | --- | --- |
| `PARAMETRON_LOAD_WORKERS` | `6` | `2..16` | concurrent checkout/check-in workers per round |
| `PARAMETRON_LOAD_ITERATIONS` | `2` | `1..6` | soak rounds (also scales concurrent issue count) |
| `PARAMETRON_LOAD_JOBS` | `8` | `2..32` | concurrently queued/picked/completed jobs |
| `PARAMETRON_LOAD_SSE_CLIENTS` | `3` | `1..8` | concurrent SSE notification clients (distinct users) |

Coverage:

1. **SQLite lock/queue serialization**: `workers * iterations` concurrent
   `POST /repos/{repo}/work-items` requests must all return 201 with unique
   sequential per-repo numbers `1..N` and exactly one `issue.opened` audit each
   (no SQLite busy/500 failures, no duplicate numbers).
2. **Concurrent checkout/check-in**: per round, `workers` goroutines check out
   disjoint paths on the same base commit, then all check in concurrently from
   that stale base after a barrier. Each check-in must return 200, produce a
   distinct commit via serialized SQLite rebase, release its lock group, and
   the final recursive tree must contain every path with zero active locks and
   exact `repo.checkin` audit count (`1 + workers * iterations`).
3. **Notification outbox/webhook retries**: one webhook endpoint plus a bounded
   fake delivery transport fails the first two attempts. Dispatch at t0
   (attempt 1 pending with redacted `last_error` containing `[REDACTED]`), +10s
   (premature: no attempt), +31s (attempt 2 fails), +92s (attempt 3 succeeds
   terminal `delivered` with `attempt_count=3`); `notification.webhook_failed`
   audit must not contain secret or endpoint host and must mark
   `"terminal":false` on retryable failure.
4. **SSE multi-client stream**: `sseClients` distinct users receive API tokens
   and are assigned to the mechanical team; each opens a concurrent
   `GET /api/v1/notifications/stream` connection, receives the connected
   handshake, then a dispatched issue notification is delivered to every client
   with the matching `recipient_user_id`, `event_type=issue.opened`, and
   unread state.
5. **Runner/job concurrency**: `jobsCount` concurrent jobs are queued; four
   concurrent picker workers run against two runners with `license_slots=2`.
   Assertions: every job picked exactly once, no job completed twice, every job
   reaches terminal failed state, per-runner active jobs never exceed license
   slots, `job.picked` and `job.completed` audits equal `jobsCount`, and no
   queued/running jobs remain. The completion uses the explicit failed status
   with a bounded failure code to avoid needing a CAD runtime in this stage.

For a larger soak run, pass higher bounded values (for example
`PARAMETRON_LOAD_WORKERS=12 PARAMETRON_LOAD_ITERATIONS=4
PARAMETRON_LOAD_JOBS=24 PARAMETRON_LOAD_SSE_CLIENTS=5`).

## Failure-injection stage

`TestFailureInjectionValidation` covers deterministic failure and recovery
scenarios without external dependencies:

1. **Runner crash/stale/offline job recovery**:
   - Register a runner, pick a job, age its heartbeat by 70s under the
     `requeue` policy; `RunRecovery` marks the runner stale, requeues the job
     (`attempt_count=1`, no runner), and invalidates the old job token.
     Heartbeat brings the runner online; `runner.stale`, `job.requeued`, and
     `invalid_job_token` behavior are asserted.
   - Under the `fail` policy, age the heartbeat by 200s; recovery marks the
     runner offline and fails the running job with `failure.code=runner_offline`
     and invalidates its token (`runner.offline`, `job.failed` audits).
   - A second recovery pass is idempotent (no additional offline/failed/requeue
     transitions).
2. **Expired locks, stale prepared intent, and orphan GC**:
   - An acquired lock expired in the past, a prepared check-in intent aged
     older than `IntentStaleAfter` with no matching Git commit, and an
     unreferenced object aged older than `OrphanGrace` are seeded. Recovery
     reports `ExpiredLocks >= 1`, `IntentsFailed == 1`,
     `OrphanObjectsDeleted >= 1`; lock row removed, intent marked `failed`,
     orphan object deleted, and `repo.lock_expired` audit recorded.
3. **Corrupt source object**: overwrite a referenced object's bytes, run
   `backup.Create` -> fails `backup_object_corrupt` with no destination/staging
   left behind, a `backup.failed` audit sidecar, and source bytes untouched.
   Repair the object, seed a stale `<backup>.tmp` staging directory (simulating
   an interrupted backup), and back up again: stale staging is removed and
   promotion succeeds; `backup.Verify` reports `valid=true`.
4. **Write/disk-full-like failure**: a read-only backup destination parent
   (non-root) makes `backup.Create` fail explicitly `backup_write_failed`
   without promoting a partial backup.
5. **Interrupted/corrupted restore and recovery**:
   - Corrupt one object in a backup copy; `backup.Restore` fails
     `backup_object_corrupt`, creates/mutates no target, leaves no
     `.restore-staging` directory, and records `restore.failed` in the target
     audit sidecar.
   - Retrying restore from the intact backup succeeds; restored SQLite DB
     contains the project and exactly one `restore.completed` audit.
6. **Corrupt source database**: a non-SQLite `pdm.db` makes `backup.Create`
   fail explicitly (`backup_database_corrupt` or
   `backup_database_snapshot_failed`), leaves no backup destination, and
   records a `backup.failed` audit sidecar.

## Upgrade/backup-restore validation stage

`TestUpgradeBackupKeyRotationValidation` in `internal/pdm/backup`:

1. **Legacy 0001 -> current schema**: applies only the embedded 0001 migration,
   seeds legacy user/project/repository/audit rows, then runs current
   `Migrate` so every migration `0002..0020` applies in order. Asserts all
   schema migrations recorded, legacy rows preserved, new project/repository
   description/archive/delete/fork-marker columns default correctly,
   repository `name` backfilled from slug, append-only audit enforcement
   intact, `PRAGMA foreign_key_check` clean, and current tables
   (`work_item_attachments`, review request/dismissal tables,
   auth/session/token/credential tables, quota reservations) exist.
2. **Legacy 0018 -> current**: applies migrations through 0018, seeds rows,
   runs current `Migrate` (0019+0020), and verifies lifecycle backfill/defaults
   plus review request/dismissal tables and integrity.
3. **Legacy 0019 -> current**: applies migrations through 0019, seeds rows,
   runs current `Migrate` (0020), and verifies review request/dismissal tables
   and preserved legacy rows/integrity.
4. **Upgrade + backup + key rotation continuity**:
   - Writes legacy 32-byte hex `notification.key` and `presign.key` files.
     Legacy keyring encrypts a v1 ciphertext; current `RotateFile` retains the
     legacy key as previous and becomes current (`KeyCount=2`), decrypts the
     legacy v1 ciphertext, and encrypts a new v2 ciphertext.
   - A backup of the un-migrated legacy DB is refused with
     `backup_integrity_failed` migration mismatch and no destination (current
     backup contract requires exact current schema per ADR 0023).
   - After `Migrate`, inserts webhook endpoints with both legacy and rotated
     ciphertexts, seeds a bare Git repository with a real deterministic commit,
     then runs `backup.Create` / `backup.Verify` / `backup.Restore`.
   - Asserts backup manifest carries both rotated key files and the Git repo,
     restored DB reopens read-only with all migrations/rows/FK/audit integrity,
     restored notification keyring has both keys and decrypts both legacy v1
     and rotated v2 ciphertexts, restored presign keyring preserves the rotated
     key id/count, restored Git `fsck` passes and `main` head matches the
     commit, and `restore.completed` audit count is 1.

## Audit report and boundaries

The wrapper report is a machine-readable artifact with requested stages, PDM
revision, per-stage gate/test/package/command/exit/status/bounded env/duration,
and explicit failure output tail on failure. Failure reports are still written
with `status: "failed"`.

Boundaries and non-claims:

- These are bounded functional validation targets, not capacity benchmarks or
  production scale certification. Scale is controlled explicitly by the
  `PARAMETRON_LOAD_*` bounded inputs.
- Webhook delivery uses an injected fake transport (no external network);
  SSE clients use the local `httptest` server and real API tokens.
- Runner crash is simulated by aging heartbeats/leases and running recovery, not
  by killing an OS process; disk-full is simulated with corrupt objects/database
  and an unwritable backup destination parent rather than filling a filesystem.
- Upgrade validation covers all embedded migrations from legacy 0001 and
  pre-final 0018 snapshots; current backup/restore intentionally rejects schema
  migration mismatches (ADR 0023), so legacy snapshots are migrated before a
  current backup/restore rather than restored cross-version.
- Local verification of all three stages in the PDM Nix environment passed;
  no production recovery/retry/integrity behavior needed changes. The existing
  default `go test ./...` remains hermetic.
