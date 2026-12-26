# ADR 0023: Hybrid Backup and Restore for SQLite, Object Storage, and Bare Git

- Status: Accepted
- Date: 2026-12-26

## Context

Task #37 provides operator-facing deterministic backup/restore automation over
the complete final Phase 3 durable state: SQLite database (all Phase 1/2/3
tables including record packages/raw links, quota settings, fork provenance and
sync plans, notification endpoints/outbox/deliveries, job/executor metadata),
content-addressed object storage, bare Git repositories/refs, and optional local
key files.

## Decision

- **Operator surface:** `internal/pdm/backup` package plus CLI subcommands on
  `parametron-pdm`:
  - `parametron-pdm backup create --data-dir DIR --out BACKUP_DIR`
  - `parametron-pdm backup verify --backup BACKUP_DIR`
  - `parametron-pdm backup restore --backup BACKUP_DIR --data-dir DIR [--force]`
  - `parametron-pdm restore --backup BACKUP_DIR --data-dir DIR [--force]`
    (alias)
  Go API exposes `Create`, `Verify`, `Restore` with injectable
  `ObjectStore`/`ObjectStoreFactory` (`objstore.Store` abstraction) for local or
  remote object-storage adapters without provider-specific orchestration. No
  HTTP API endpoints are added; OpenAPI is unchanged. CLI prints deterministic
  JSON results.
- **Backup directory format:** `manifest.json` canonical indented JSON with
  `format=parametron-pdm-hybrid-backup`, `format_version=1`, and
  `inventory_hash` (SHA-256 of manifest JSON without the hash). Payload:
  `database/pdm.db` consistent SQLite snapshot via `VACUUM INTO` (single
  connection, busy timeout; deterministic bytes for unchanged state), object
  files copied through `objstore.Store.List/Open` at
  `objects/<aa>/<sha256>`, bare Git repositories copied per repository at
  `git/<id>.git` with exact directory/file/ref inventory, and optional
  `keys/{notification.key,presign.key}` copied mode 0600 when present.
  Inventory is deterministic and sorted: database schema migrations, all
  user-table row counts, objects (SHA-256/size/path), repositories
  (id/project/slug/default branch/refs/directories/file hashes/sizes), keys
  (name/path/hash/size). Best effort audit receipts are appended to a sibling
  `<backup-dir>.audit.jsonl` (`backup.created`/`backup.failed`) so backup does
  not mutate the source database and repeated backups of unchanged state
  produce byte-identical manifests.
- **Backup preconditions/safety:** data directory must exist; destination must
  be outside the data directory, must not exist as a non-directory, and must be
  missing or empty (`backup_exists` otherwise); backup is built and verified in
  a sibling staging directory then promoted by rename; failures remove staging
  and never leave a partial promoted backup. Source SQLite is snapshotted first
  and all subsequent DB inventory/verification derives from the snapshot, so
  DB-visible schema/tables/references are internally consistent.
- **Verification:** `verify` requires manifest presence/valid JSON/format/
  inventory hash/structural path+ordering validation, exact database file
  hash/size, SQLite `PRAGMA integrity_check=ok`, empty
  `PRAGMA foreign_key_check`, exact embedded migration version list
  (`storage.ExpectedMigrationVersions`), exact all-table row-count inventory,
  repository-row equality against manifest, normalized-record input/artifact
  link orphan checks, object-reference existence/size checks for
  `lfs_objects`, `artifacts`, record package manifests, normalized record
  payloads, raw evidence and packaged artifact files, every object file's
  SHA-256/size, exact Git repository directory/file inventory hashes/sizes,
  exact `git for-each-ref` ref inventory, `git fsck --full --no-progress`,
  and key file hashes/sizes. Stable error codes: `backup_manifest_missing`,
  `backup_manifest_invalid`, `backup_inventory_mismatch`,
  `backup_database_missing`, `backup_database_corrupt`,
  `backup_database_snapshot_failed`, `backup_object_missing`,
  `backup_object_corrupt`, `backup_git_missing`, `backup_git_corrupt`,
  `backup_git_ref_mismatch`, `backup_key_missing`, `backup_key_corrupt`,
  `backup_integrity_failed`, `backup_exists`, `backup_invalid_source`,
  `backup_invalid_destination`, `backup_write_failed`.
- **Restore semantics:** restore verifies the complete backup first, then builds
  a fully restored staging data directory next to the target (fixed
  `<target>.restore-staging`, cleaned/restarted on invocation): copies DB
  with hash/size verification, restores optional keys mode 0600, restores bare
  Git file/directory inventories and re-runs inventory/ref/fsck verification,
  restores objects through the configured target `objstore.Store` and verifies
  every object digest/size via `Open/Stat`, then re-verifies the staged DB
  (`integrity_check`, migrations, table inventory, repository rows, foreign
  keys, object references) and keys. Only after all staging verification
  succeeds is staging renamed into target. Unsafe targets (`/`, symlink,
  non-directory, overlapping backup/target paths) fail `restore_target_unsafe`;
  a non-empty existing target is refused (`restore_target_not_empty`) unless
  `--force` is explicit. With force, the existing target is moved aside to
  `<target>.restore-previous`, staging is promoted atomically, and the previous
  directory is removed after success; swap failure attempts to restore the
  previous directory. Failed verification/restore leaves the target untouched
  and removes staging, making retries restartable; repeating a forced restore
  of the same backup is idempotent in durable state (each restore snapshot is
  the backup DB plus one `restore.completed` audit event).
- **Secret/key contract:** backup includes `notification.key` and `presign.key`
  when present under `keys/`; restored files are 0600. This is required to
  decrypt restored webhook/email endpoint config/secrets and preserves local
  presign key continuity, so backups must be stored/transferred as sensitive
  material. Manifest/audit/error metadata never includes key bytes, endpoint
  secrets, or config values. An external key-management service is out of
  scope.
- **Audit evidence:** backup success/failure writes `backup.created`/
  `backup.failed` JSONL receipts beside the backup directory. Restore success
  appends `restore.completed` to the restored database `audit_events` (append-
  only) with inventory/database hashes and counts, and appends a JSONL receipt
  at `<parent>/.<target>.restore-audit.jsonl`; restore failures append
  `restore.failed` with stable code/inventory hash/forced flag to that sidecar
  and leave the target untouched. This guarantees audit evidence even when a
  fresh target has no database yet. CLI returns structured stable errors.

## Consequences

- Operators can produce deterministic, integrity-verified hybrid backups of
  the complete PDM durable state, verify them independently, and restore into a
  fresh data directory with explicit safety/force semantics, restartable
  failures, and audit evidence.
- Object storage stays behind the existing abstraction, so remote adapters can
  be plugged into backup/restore without provider-specific orchestration.

## Boundaries

This decision does not implement cloud-provider managed backups, HA/failover/
continuous replication, WAL point-in-time streaming, cross-region disaster
recovery, Studio UI, hosted backup scheduling, or a key-management service
beyond the explicit local key-file contract. Backup does not mutate the source
database; consistent cross-component snapshots require operators to quiesce or
stop writes during backup for strict snapshot semantics.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
- [Hybrid Backup/Restore Runbook](../development/backup-restore-runbook.md)
- [ADR 0001: SQLite Storage](0001-sqlite-storage.md)
- [ADR 0002: Bare Git and Object Storage](0002-bare-git-and-object-storage.md)
