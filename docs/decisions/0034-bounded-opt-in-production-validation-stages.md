# ADR 0034: Bounded Opt-In Production Validation Stages

- Status: Accepted
- Date: 2026-12-27

## Context

Task #56 requires bounded/opt-in load and soak coverage, failure-injection
coverage, and upgrade/backup-restore validation across all migrations, while
keeping the default unit suite fast and hermetic and documenting opt-in
targets and CI stages.

## Decision

1. **Load/soak stage** (`PARAMETRON_LOAD_SOAK=1`,
   `TestLoadSoakValidation` in `internal/pdm/e2e`):
   - Bounded parameters with defaults and validation ranges:
     `PARAMETRON_LOAD_WORKERS` (6; 2..16), `PARAMETRON_LOAD_ITERATIONS` (2;
     1..6), `PARAMETRON_LOAD_JOBS` (8; 2..32),
     `PARAMETRON_LOAD_SSE_CLIENTS` (3; 1..8).
   - Covers concurrent issue creation for SQLite numbering/queue serialization;
     concurrent checkout and stale-base disjoint check-in with lock release and
     recursive tree/audit verification; notification outbox/webhook bounded
     retry attempts (+10s premature, +31s second failure, +92s terminal
     delivered) with redacted errors/audit; SSE multi-client fanout to distinct
     API-token users with connected handshakes; runner/job concurrency with
     two runners, `license_slots=2`, concurrent pickers, no duplicate
     pick/completion, bounded active jobs, terminal job/audit counts.
2. **Failure-injection stage** (`PARAMETRON_FAILURE_INJECTION=1`,
   `TestFailureInjectionValidation` in `internal/pdm/e2e`):
   - Runner crash/stale/offline recovery via aged heartbeats under requeue and
     fail policies with token invalidation, audit evidence, idempotent second
     recovery pass.
   - Expired lock release, stale prepared check-in intent failure, and aged
     orphan object GC with audit verification.
   - Corrupt source object backup failure (`backup_object_corrupt`) without
     destination/staging/source mutation, stale backup staging cleanup on
     retry, repaired backup verify, read-only-destination write failure
     (`backup_write_failed`), corrupted-backup restore failure
     (`backup_object_corrupt`) with untouched target/no staging/restore.failed
     audit and successful intact retry, and corrupt source DB backup failure
     (`backup_database_corrupt`/`backup_database_snapshot_failed`) with
     backup.failed audit.
3. **Upgrade/backup/key rotation stage** (`PARAMETRON_UPGRADE_VALIDATION=1`,
   `TestUpgradeBackupKeyRotationValidation` in `internal/pdm/backup`):
   - Legacy 0001 snapshot seeded with core rows then current `Migrate` applies
     every migration through current schema; verifies migration count, row
     preservation, lifecycle defaults/name backfill, append-only audit, FK
     check, and current tables.
   - Legacy pre-final (0018) snapshot migrates through the final migration and
     validates lifecycle backfill/defaults.
   - Legacy hex notification/presign key files, legacy v1 ciphertext,
     `RotateFile` retention/current key continuity, v2 ciphertext, refusal of
     un-migrated legacy backup (`backup_integrity_failed` migration mismatch,
     ADR 0023 boundary), migrated-data backup with both ciphertexts and a real
     deterministic Git commit, verify/restore, restored read-only DB integrity,
     restored keyring decryption of both legacy v1 and rotated v2 ciphertexts,
     restored presign keyring, restored Git fsck/head, and restore.completed
     audit count 1.
4. **Stage runner and CI**:
   - `scripts/run_production_validation.py` requires Nix, sets each gate env,
     runs the stage test in the PDM devShell, verifies the pass marker and that
     the test was not skipped, records command/exit/bounded env/duration/status,
     writes `status: passed|failed` JSON report, and exits non-zero on failure.
   - `.github/workflows/production-validation.yml` runs stages `load`, `failure`,
     and `upgrade` as a fail-fast-false matrix on manual dispatch, weekly
     schedule, or `production-validation` labeled PRs, uploading per-stage
     reports; default `test-suite.yml` stays hermetic and unchanged.

## Verification and boundaries

All three stages ran locally in the PDM Nix environment and passed; no
production behavior changes were required. `docs/development/production-validation.md`
documents commands, env knobs/defaults, coverage, report schema, CI stages, and
non-claims. This is bounded functional validation, not capacity certification or
production-scale soak; external network/webhook delivery is faked; runner crash
and disk-full are simulated deterministically rather than via OS process kill or
filesystem exhaustion; cross-version backup restore is intentionally refused
until migration (ADR 0023).

## Related architecture

- [ADR 0023: Hybrid Backup and Restore](0023-hybrid-backup-restore.md)
- [ADR 0027: Runner Credentials and Job Lifecycle](0027-runner-credentials-and-job-lifecycle.md)
- [ADR 0028: Delivery Security and Key Rotation](0028-delivery-security-and-key-rotation.md)
- [ADR 0033: Real Engine + FreeCAD Cross-Repository PDM Release Gate](0033-real-engine-freecad-release-gate.md)
- [Production Validation Targets](../development/production-validation.md)
