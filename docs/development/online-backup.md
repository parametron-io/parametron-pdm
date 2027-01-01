# Online Backup

`internal/pdm/backup.CreateOnline` produces a consistent hybrid backup while
the server keeps accepting writes. It uses the same manifest format v1 and
`Verify`/`Restore` flow as the strict CLI backup, and adds an ownership marker
and `0700` backup folder permissions. See
[ADR 0071](../decisions/0071-online-consistent-hybrid-backups.md).

## Consistency model

1. An exclusive `refbarrier` lock briefly covers pinning an independent SQLite
   read snapshot (first read inside a read transaction) and capturing all
   repository refs directly from `refs/` and `packed-refs` without spawning Git
   per repository. The shared side of the barrier is held only around branch/tag
   `update-ref`; creating/cloning/fetching repositories and project/repository
   deletion never hold it, and nobody waits for the database while holding it.
   Barrier timing starts before `Lock()`. The barrier releases immediately;
   uploads, DB writes and check-ins continue. `refbarrier` and `backuppin` use
   absolute paths so relative folders such as `./data` work.
2. The pinned SQLite snapshot is copied through the driver's online backup API
   from that same connection. Writes after the barrier are not in the copy.
3. Git repositories copy only the needed top-level entries (`HEAD`, `config`,
   `description`, `info`), all finished loose objects and complete pack/idx
   pairs, skipping `tmp_*`, `*.lock` and incomplete packs; a file that vanishes
   during the copy is skipped, and target `Close` errors are returned. Captured
   refs are written exactly as captured. Git GC/maintenance is disabled for
   every PDM Git command (`gc.auto=0`, `maintenance.auto=false`), so old
   dangling commits and captured objects never disappear during a fetch.
4. Required files are the snapshot object closure: durable DB references plus
   file identities in captured commit trees (resolved by captured object id).
   Captured trees are read with one `git cat-file --batch` per repository, each
   commit/tree/blob once across all branches (4 branches x 1,000 files ~58 ms).
   Prepared intent objects are optional; a missing unfinished upload does not
   fail the backup, but missing required data fails `backup_object_missing`.
   Objects are read via local or S3 `objstore.Store`, so files uploaded after
   the snapshot are excluded. Orphan cleanup in recovery skips deletion while a
   backup pin is active.
5. `server-config.git` is copied last under the settings lock only for that
   copy. Free space is checked before staging using snapshot object sizes (also
   for S3), Git/DB/settings sizes and a safety margin, on the nearest existing
   folder above the backup destination (error if unreadable); low space or a
   full disk anywhere returns `not_enough_space` without touching old backups.

## Folder and lifecycle

- Staging: `.parametron-backup-staging-<UTC>-<nonce>` with marker
  `.parametron-backup.marker` (0600). Final folder:
  `parametron-backup-<UTC>`, mode `0700`.
- Online backups do not write the sibling `<backup>.audit.jsonl` receipt.
- A failed online backup removes only its staging directory; a partial folder
  is never promoted.


## Task-created backups and retention

`backup` task writes `parametron-backup-<UTC>` under `PDM_BACKUP_DIR` using
`CreateOnline`, then runs `Verify`. Only after verification are older owned
folders (strict name + valid marker, never a symlink) and owned stale staging
removed, keeping `keep` (1..30). A failed run (`not_enough_space`, interrupted
stop, etc.) removes only its own staging and never deletes old backups. See
[Tasks and Self-Managed Backups](tasks.md) and
[ADR 0072](../decisions/0072-server-tasks-and-self-managed-backups.md).
