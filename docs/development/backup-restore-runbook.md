# Hybrid Backup and Restore Runbook

> This document is the canonical owner for backup format, verification checks,
> restore target safety, error codes, and S3 backup/restore. Deployment,
> backup scheduling, offsite copy, upgrade/rollback, and incident playbooks are
> coordinated by the [Production Operations Runbook](production-operations-runbook.md).

PDM hybrid backups cover the complete durable state: SQLite (`pdm.db` with all
Phase 1/2/3 tables), content-addressed object storage, bare Git repositories and
refs, optional server settings (`server-config.git`), and optional local key
files (`notification.key`, `presign.key`).

The operator surface is the `parametron-pdm` CLI (and the equivalent
`internal/pdm/backup` Go package). No HTTP backup endpoints are exposed and
`api/openapi.yaml` is unaffected. When PDM uses the optional
S3/MinIO-compatible object storage adapter, pass the same `--object-store s3`
and `--s3-*` flags (or `PDM_*` env/secret-file references) to `backup create`
and `restore`; see [Object Storage Adapter and Migration](object-storage-migration.md)
for local/S3 migration procedures.

## Prerequisites

- Creating a backup requires the exact current embedded migration list
  (`schema_migrations` equals `storage.ExpectedMigrationVersions`). Verifying
  and restoring a backup accept an exact beginning (prefix) of the current
  migration list; the next normal server start applies the remaining migrations.
  Any other difference (including a backup from a newer version) is refused.
- For a strictly consistent cross-component snapshot with the legacy CLI
  `backup create --out`, quiesce or stop writes. The SQLite snapshot itself is
  taken with `VACUUM INTO` and all DB inventory/verification derives from that
  snapshot; object-store and Git reads still touch the live data directory.
  The online backup path (`CreateOnline`, [Online Backup](online-backup.md),
  [ADR 0071](../decisions/0071-online-consistent-hybrid-backups.md)) does not
  require quiescing: it pins the DB snapshot and all Git refs under a short
  ref barrier, copies finished immutable objects and captured refs, disables
  Git auto-GC, and holds the settings lock only for the settings copy.
- Backups may contain local secret key files (`keys/notification.key`,
  `keys/presign.key`). Treat backup directories as sensitive and protect them
  accordingly. Manifest/audit/errors never contain key bytes, endpoint secrets,
  or config values.
- `backup create` writes only to the destination (and sibling
  `<backup-dir>.audit.jsonl`); it does not mutate the source data directory.
- Supported PDM topology is single-node with one local data directory
  ([ADR 0025](../decisions/0025-production-server-configuration-and-observability.md));
  do not run backup/restore against a shared/multi-writer data directory.
  Default key files (`<data-dir>/presign.key`,
  `<data-dir>/notification.key`) are included in backups; if custom
  `presign_key_file`/`notification_key_file` paths are configured outside the
  data directory, back those files up separately (or keep the defaults) and
  restore them with matching permissions before restart.
- Rotated JSON keyrings for `notification.key`/`presign.key` are copied and
  restored byte-for-byte like legacy hex keys; restore preserves retained
  previous keys so pre-rotation encrypted endpoint values remain decryptable.
  See [ADR 0028](../decisions/0028-delivery-security-and-key-rotation.md) and
  the key rotation section in [Local Development](local-development.md).

## Create a backup

```bash
parametron-pdm backup create \
  --data-dir /var/lib/parametron-pdm \
  --out /var/backups/parametron-pdm/2026-12-26
```

Result (stdout JSON) includes `backup_dir` and the deterministic manifest
(inventory hash, database sha256/schema migrations/table counts, objects,
repositories/refs/files, optional `server_config`, keys). The backup is built and fully verified in a
sibling staging directory before atomic promotion. Destination must be outside
the data directory and missing/empty; a non-empty destination fails
`backup_exists`.

Artifacts produced:

```text
<backup-dir>/
  manifest.json                  canonical JSON + inventory_hash
  database/pdm.db                consistent SQLite snapshot (VACUUM INTO)
  objects/<aa>/<sha256>          content-addressed objects via ObjectStorage
  git/<repo-id>.git/...          bare Git directories/files/refs
  server-config.git/...          optional server settings bare Git repository
  keys/notification.key          optional, mode 0600
  keys/presign.key               optional, mode 0600
<backup-dir>.audit.jsonl         backup.created / backup.failed receipts
```

Repeated backups of unchanged state produce byte-identical `manifest.json`
(same `inventory_hash`) and are independent of wall-clock time.

## Verify a backup

```bash
parametron-pdm backup verify --backup /var/backups/parametron-pdm/2026-12-26
```

Verification checks:

- manifest presence, strict JSON/format/version, structural/path ordering and
  inventory hash;
- database file SHA-256/size, SQLite `integrity_check=ok`, empty
  `foreign_key_check`, migrations as an exact prefix of the current list, exact
  all-table row counts, repository rows vs manifest, orphan record
  input/artifact link checks;
- every DB object reference (`lfs_objects`, `artifacts`, record manifests,
  normalized payloads, raw evidence, packaged artifact files) exists with
  matching size; every object file matches SHA-256/size;
- every bare Git repository has the exact manifest directory/file inventory
  (hash/size), exact `for-each-ref` refs, and passes `git fsck --full
  --no-progress`;
- every key file matches inventory hash/size.

CLI stdout is `{"valid":true,"manifest":{...}}` on success.

## Restore into a fresh target

```bash
parametron-pdm restore \
  --backup /var/backups/parametron-pdm/2026-12-26 \
  --data-dir /var/lib/parametron-pdm-restored
```

`backup restore ...` is an alias. Restore always verifies the complete backup
before creating anything in the target. It builds a fully restored staging
directory `<target>.restore-staging` next to the target (database + keys + Git
inventory/fsck + objects through the target `objstore.Store` + staged DB and
reference re-verification), then promotes it. On success, PDM appends
`restore.completed` to the restored database `audit_events` and a receipt to
`<parent>/.<target>.restore-audit.jsonl`.

Object storage uses the local adapter by default (`<target>/objects`). Remote
adapters can be supplied through the Go API:

```go
backup.Restore(ctx, backup.RestoreOptions{
    BackupDir: "/var/backups/parametron-pdm/2026-12-26",
    DataDir:   "/var/lib/parametron-pdm-restored",
    ObjectStore: func(string) objstore.Store { return myRemoteAdapter },
})
// Backup source adapter:
backup.Create(ctx, backup.CreateOptions{DataDir: "/var/lib/parametron-pdm",
    BackupDir: "/var/backups/parametron-pdm/2026-12-26", Objects: myRemoteAdapter})
```

WorkItem attachment metadata and object bytes are restored with the database
and object store. Backup database object-reference verification includes
`work_item_attachments` digest/size references, so a missing or mismatched
attachment object fails verification. See
[ADR 0030](../decisions/0030-workitem-attachments.md).

## Target safety and `--force`

- Unsafe targets (`/`, symlinks, non-directories, overlapping backup/target
  paths) fail `restore_target_unsafe`.
- A non-empty existing target is refused with `restore_target_not_empty` unless
  `--force` is passed.
- `--force` moves the existing target aside to `<target>.restore-previous`,
  atomically promotes the fully verified staging directory, and removes the
  previous directory on success. Swap failure attempts to restore the previous
  directory.
- Failures before promotion leave the target untouched and clean up staging, so
  the restore can be retried after fixing/replacing the backup.
- Repeating `--force` with the same backup is idempotent in durable state: each
  restore starts from the backup snapshot and adds one `restore.completed`
  audit event; the audit sidecar appends a new completed line.

## Audit evidence and stable errors

- Backup: `<backup-dir>.audit.jsonl` gets `backup.created` with inventory hash,
  DB hash, counts; failures append `backup.failed` with stable error code.
- Restore success: restored DB `audit_events` action `restore.completed` with
  inventory/database hashes, object/repository counts, forced flag, format
  version; sidecar receipt `restore.completed`.
- Restore failure: `<parent>/.<target>.restore-audit.jsonl` appends
  `restore.failed` with stable code, inventory hash (when known), forced flag;
  target remains unchanged.
- CLI errors are structured domain errors with stable codes:
  - manifest/inventory: `backup_manifest_missing`, `backup_manifest_invalid`,
    `backup_inventory_mismatch`
  - database: `backup_database_missing`, `backup_database_corrupt`,
    `backup_database_snapshot_failed`, `backup_integrity_failed`
  - objects: `backup_object_missing`, `backup_object_corrupt`
  - git: `backup_git_missing`, `backup_git_corrupt`,
    `backup_git_ref_mismatch`
  - keys: `backup_key_missing`, `backup_key_corrupt`
  - destination/restore: `backup_exists`, `backup_invalid_source`,
    `backup_invalid_destination`, `backup_write_failed`,
    `restore_invalid_target`, `restore_target_unsafe`,
    `restore_target_not_empty`, `restore_target_swap_failed`,
    `restore_write_failed`, `restore_verification_failed`,
    `restore_audit_failed`, `invalid_request`

## Post-restore startup

Start `parametron-pdm` with the restored `--data-dir` and existing
`--bootstrap-token`/`--runner-token` configuration. Migrations are already at
the expected version; startup validates/opens the restored DB and key files.
Spot-check a repository tree, artifact download, normalized record query,
webhook endpoint management, and fork/sync plan state before switching traffic.

## Default test coverage

Tests run in temporary directories without network: deterministic repeated
backup, full Phase 3 state round-trip, corruption/missing/truncation cases for
manifest/database/objects/git/keys/schema/references, target safety/force/
idempotence/restartability, CLI JSON flows, and injectable in-memory
ObjectStorage adapter restore.


## Backups and disk failure

The server's backup task writes to `PDM_BACKUP_DIR` (`/backups` in the image
and Compose, second volume). **A backup on the same disk does not help when the
disk breaks.** Copy the backup folder/volume regularly to another computer:

```bash
# rsync from a host-mounted backup folder
rsync -a /backups/ backup-user@other-host:/srv/parametron-backups/
# or archive the Compose backup volume
docker run --rm -v parametron-pdm-backups:/backups:ro -v "$PWD:/out" alpine \
  tar -C /backups -cf /out/parametron-backups.tar .
```

Backups include all durable records and encrypted settings, including server-wide admin webhooks (`notification.key` with the database restores them decryptable). Task backups are `parametron-backup-<UTC>` folders; they restore with
`parametron-pdm restore --backup-dir ... --data-dir ...`. See
[Tasks and Self-Managed Backups](tasks.md).
