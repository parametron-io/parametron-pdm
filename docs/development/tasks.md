# Tasks and Self-Managed Backups

The server runs exactly five fixed tasks; nobody can add one. See
[ADR 0072](../decisions/0072-server-tasks-and-self-managed-backups.md).

| id | What it does | Schedule |
| --- | --- | --- |
| `backup` | online backup create + verify into `PDM_BACKUP_DIR` | mutable (`never` by default) |
| `recovery` | finishes interrupted work and frees expired locks | fixed, every minute |
| `notifications` | sends waiting notifications | fixed, every 5 seconds |
| `check_files` | reads each stored object and compares checksum | mutable (`never` by default) |
| `clear_notifications` | deletes read notifications older than 90 days | mutable (`never` by default) |

After upgrade nothing runs by itself: built-in schedules are `never`.
Recovery/notifications keep only an in-memory last run; the three mutable tasks
store their last 30 runs (an unfinished run becomes `failed`/`interrupted` on
shutdown or next startup).

## Backup folder

Set `PDM_BACKUP_DIR` (or config `backup_dir` / `--backup-dir`) to a folder
outside the data folder. An inside/overlapping path prevents server startup;
a missing or unwritable folder logs a warning and leaves the backup task
`unavailable: no_backup_folder` until it works again. The image contains
`/backups` (owned by 10001) and `compose.yaml` mounts a second volume there.

Each successful run writes a `0700` folder `parametron-backup-<UTC>` with the
owned marker and restores through the standard manifest-v1 verify/restore path.
Only own folders with the strict name and valid marker are ever deleted (never
through a symlink) and only after the new backup was verified. Older owned
backups beyond `keep` (1..30) and owned stale staging are removed then.
`not_enough_space` (estimated after the snapshot) fails the run and deletes no
older backup.

> A backup on the same disk does not help when the disk breaks. Copy the backup
> volume/folder regularly to another computer, for example `rsync -a
> /backups/ user@other-host:/srv/parametron-backups/` or a copy of the Docker
> volume (`docker run --rm -v parametron-pdm-backups:/backups:ro -v
> "$PWD:/out" alpine tar -C /backups -cf /out/backups.tar .`).

## Schedules

`server.yaml` has optional keys (built-in values shown):

```yaml
tasks:
  backup:
    every: never   # never, day or sunday
    at: "02:30"
    keep: 7        # 1 to 30
  check_files:
    every: never
    at: "03:00"
  clear_notifications:
    every: never
    at: "04:00"
```

`at` uses `company.time_zone` (UTC without a company). A skipped time at a
clock change runs once at the first valid instant; a repeated time runs once.
A run missed while the server was off starts once 10 minutes after the next
start.

`backup` and `check_files` never overlap; the second waits. A stop cancels a
running task, removes its staging folder and records `failed` with error
`interrupted`.

## Admin requests (admin only)

- `GET /api/v1/admin/tasks` — all five tasks with `id`, `schedule` (`every`,
  `at`, `keep` or `null` for fixed), `running`, `last_run` (`started_at`,
  `finished_at`, `result` `ok|failed`, `error`, `summary`), `next_run_at`,
  `unavailable` (`null|no_backup_folder`). Summary fields: `size_bytes` and
  `kept` for backup, `files` and `damaged` for check_files, `deleted` for
  clear_notifications.
- `POST /api/v1/admin/tasks/{id}/run` — `202`; errors `409 task_running`,
  `409 no_backup_folder`; all five tasks can be run by hand.
- `PUT /api/v1/admin/tasks/{id}/schedule` — `every`, `at`, `keep` saved as one
  `server.yaml` commit; `409 task_fixed` for recovery/notifications. `keep` is
  required for backup and rejected for the other two.

## Audit

Group `server`: `backup.created` (`inventoryHash`, `formatVersion`),
`backup.failed` (`code`), `check_files.damaged` (`files`, `damaged`). Actor is
the person after a manual "run" and null (server) for scheduled runs. Schedule
changes record `server.settings_updated` with the acting admin.
