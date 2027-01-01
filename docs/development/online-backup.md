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
   per repository. The barrier releases immediately; uploads, DB writes and
   check-ins continue.
2. The pinned SQLite snapshot is copied through the driver's online backup API
   from that same connection. Writes after the barrier are not in the copy.
3. Git repositories are copied with all finished loose objects and complete
   pack/idx pairs, skipping `tmp_*` and incomplete packs; captured refs are
   written exactly as captured. Git GC/maintenance is disabled for every PDM
   Git command (`gc.auto=0`, `maintenance.auto=false`), so old dangling commits
   and captured objects never disappear during a fetch.
4. Required files are the snapshot object closure: durable DB references plus
   file identities in captured commit trees (resolved by captured object id).
   Prepared intent objects are optional; a missing unfinished upload does not
   fail the backup, but missing required data fails `backup_object_missing`.
   Objects are read via local or S3 `objstore.Store`, so files uploaded after
   the snapshot are excluded. Orphan cleanup in recovery skips deletion while a
   backup pin is active.
5. `server-config.git` is copied last under the settings lock only for that
   copy. Free space is checked before staging using snapshot object sizes (also
   for S3), Git/DB/settings sizes and a safety margin; low space returns
   `not_enough_space` without touching old backups.

## Folder and lifecycle

- Staging: `.parametron-backup-staging-<UTC>-<nonce>` with marker
  `.parametron-backup.marker` (0600). Final folder:
  `parametron-backup-<UTC>`, mode `0700`.
- Online backups do not write the sibling `<backup>.audit.jsonl` receipt.
- A failed online backup removes only its staging directory; a partial folder
  is never promoted.
