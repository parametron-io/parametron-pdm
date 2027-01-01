# ADR 0071: Online Consistent Hybrid Backups

- Status: Accepted
- Date: 2027-01-01

## Context

The strict hybrid backup (`backup.Create`) requires the source data directory to
be quiesced for cross-component consistency and holds the server settings lock
for the entire backup. The server needs backups that run while files are
uploaded, checked in, merged, attached, removed, and repositories/branches are
created or deleted, while still producing a backup that restores to a valid
server.

## Decision

- **Git never garbage-collects by itself.** Every PDM Git invocation sets
  `gc.auto=0` and `maintenance.auto=false` both as `-c` arguments and inherited
  `GIT_CONFIG_*` environment, including `init`, `clone`, `fetch`, `update-ref`,
  `merge-file` and the `cat-file` streaming helper. A fetch can no longer prune
  old dangling commits; a regression test creates 7,500 loose objects, deletes a
  branch, fetches, and verifies the old commit still exists.
- **Point-in-time barrier, only around branch/tag `update-ref`.** The shared
  `refbarrier` lock is held only by operations that change branch or tag refs:
  `UpdateRefCAS`, `DeleteRefCAS`, `CreateTag` and `DeleteTagCAS` (all of which
  run `git update-ref`). It is deliberately **not** acquired by
  `InitBare`, `CloneBare`, `FetchBranch`, repository/project soft deletion or
  any operation that waits for a database connection first. Rule: nobody may
  wait for the database while holding the barrier; a queued exclusive lock
  waits for current ref updates only and never blocks a database waiter into a
  cycle. Under the exclusive barrier the backup opens an independent SQLite
  connection, starts a read transaction and performs one read to pin the
  snapshot, reads repository rows from that snapshot, and captures every
  repository's refs directly from loose ref files and `packed-refs`
  (`gitstore.CaptureRefsDirect`, ignoring `*.lock`/`tmp_*`). No Git process is
  spawned per repository. Barrier timing starts **before** `Lock()` (people
  wait from there on): 500 repositories with concurrent check-ins measured
  20.3 ms in the regression test. The barrier then releases; writes, uploads
  and check-ins continue during the rest of the backup.
- **Pinned database copy.** The snapshot is copied from the same pinned SQLite
  connection using the driver's online backup API (`NewBackup`/`Step`/`Finish`),
  never `VACUUM INTO`. Changes committed after the barrier are excluded. The
  resulting database file is self-contained and verified with the existing
  backup inventory checks.
- **Git copy.** Each repository from the DB snapshot copies only the needed
  top-level metadata (`HEAD`, `config`, `description`, `info`), all finished
  loose object files and complete pack/idx pairs, and writes the captured refs
  exactly as loose refs. Git lock files (`*.lock`) and `tmp_*` files are skipped
  everywhere; a file that disappears during the copy is skipped instead of
  failing the backup (and `copyFile` preserves target `Close` errors). Extra
  finished objects are harmless; missing capture objects are impossible because
  GC is disabled and objects are immutable. Captured ref objects (not live ref
  names) determine the commit trees used to collect required files.
- **Snapshot object closure and batched tree reading.** Required object SHAs
  are the durable database references (`lfs_objects`, `artifacts`, record
  manifests/payloads/raw evidence/packaged files, work-item attachments) plus
  every file identity in the captured commit trees (resolved by captured object
  id). `gitstore.ListTreeFilesAtObjects` reads all captured commits in one
  `git cat-file --batch` process per repository and reads each commit, tree and
  blob only once, however many branches share them (4 branches x 1,000 files:
  57.6 ms in the regression test). Objects named only by prepared check-in or
  merge intents are optional: if present they are copied, if missing (unfinished
  upload) the backup succeeds. Missing required objects fail with
  `backup_object_missing`. Content-addressed objects are copied through
  `objstore.Store` (local or S3) with digest/size verification, so no new files
  uploaded after the snapshot are included.
- **GC protection and path normalization.** `internal/pdm/backuppin` is
  acquired before the barrier and held for the whole online backup.
  `Service.RunRecovery` skips its orphan object delete step while a pin is
  active; all other recovery work continues. Both `refbarrier` and `backuppin`
  keys are converted to absolute clean paths, so relative data folders such as
  the default `./data` coordinate with absolute paths.
- **Settings copy.** `server-config.git` is copied last while holding the
  existing server-settings lock only for that copy; the lock is released before
  verification/promotion and is not held during DB/Git/object copying.
- **Staging, permissions, marker, no sidecar.** Online backups build in
  `.parametron-backup-staging-<UTC>-<nonce>` with mode 0700 and an ownership
  marker `.parametron-backup.marker` (0600), verify the staged folder, then
  atomically rename to `parametron-backup-<UTC>`. Verify/restore ignore the
  marker. The final folder is 0700. Online backups do not write the sibling
  `<backup>.audit.jsonl` receipt (task/API audit events are added in the next
  change). Free space is checked before staging using DB size, Git tree size,
  snapshot object sizes (including S3 metadata), settings and keys plus margin;
  the volume check uses the nearest existing directory above the backup folder
  (failing if it cannot be inspected), and a full disk anywhere in the backup
  (including the SQLite snapshot) always maps to `not_enough_space`; insufficient
  space creates no staging and deletes no old backups.
- **CLI compatibility.** `backup create --out` keeps its existing single
  empty-directory strict behavior and sidecar receipt; `backup.Verify` and
  `backup.Restore` and manifest format v1 are unchanged, so old backups remain
  valid and online backups restore through the same path.

## Consequences

- Online backups can run continuously without pausing normal work; a check-in
  or merge caught in the middle appears as crash-recoverable state, and the
  restored server's recovery completes/fails it cleanly.
- Restored online backups start and serve every branch and database-known file
  with no open prepared check-ins/merges (verified with local and S3 object
  storage, including concurrent check-ins, merges, attachments, branch churn,
  repository copy/delete and unreferenced uploads).
- Git object retention is now guaranteed independent of backup: fetches no
  longer prune unreachable commits.

## Verification

- `online_test.go`, `online_cases_test.go`, `online_concurrent_test.go`,
  `online_review_test.go`, `online_internal_test.go`, `online_barrier_test.go`,
  the `refbarrier`/`backuppin` relative-path tests, the batch tree reader test,
  the barrier-scope tests, and the Git GC regression test.
- 500-repository barrier measured from before `Lock()` while check-ins run:
  20.3 ms (< 1 s). 4 branches x 1,000 files: 57.6 ms with one
  `git cat-file --batch` per repository.

## Related

- [ADR 0023: Hybrid Backup and Restore](0023-hybrid-backup-restore.md)
- [Online Backup](https://github.com/parametron-io/parametron-pdm/blob/main/docs/development/online-backup.md)
