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
Recovery/notifications keep only in-memory last run/last success; the three
mutable tasks store their newest 30 runs plus always the newest `ok` run (an
unfinished run becomes `failed`/`interrupted` on shutdown or next startup).
Cleanup never deletes the newest `ok` run of a task, so after any number of
failures the last good run is still shown.

## Backup folder

Set `PDM_BACKUP_DIR` (or config `backup_dir` / `--backup-dir`) to a folder
outside the data folder. An inside/overlapping path prevents server startup;
a missing or unwritable folder logs a warning and leaves the backup task
`unavailable: no_backup_folder` until it works again. The image contains
`/backups` (owned by 10001) and `compose.yaml` mounts a second volume there.

Each successful run writes a `0700` folder `parametron-backup-<UTC>` with the
owned marker and restores through the standard manifest-v1 verify/restore path
(verified once while staging; the task does not verify it a second time). Own
half/staging folders (strict name, real directory not symlink, valid marker)
are removed before the availability/space check so a crashed half backup cannot
block later backups forever. Finished backups are deleted only after a verified
new backup; the just-created backup is never deleted and counts as one of
`keep` (1..30), even when older folder names have later timestamps. If its size
cannot be read the run fails (`storage_failed`). `not_enough_space` (estimated
after the snapshot) fails the run and deletes no older backup.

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

`at` is strictly digits `HH:MM` (one parser for validation and scheduling;
`+1:00` is refused) in `company.time_zone` (UTC without a company). A skipped
time at a clock change (including midnight gaps) runs once at the first valid
instant after the gap; a repeated time runs once. A missed occurrence is not
marked handled until its catch-up run starts, so a restart before then keeps it
missed; a normal run that happens first cancels the waiting catch-up. Schedule
updates read current tasks inside the settings lock and change only the target
task; settings saves preserve tasks found inside the lock.

`backup` and `check_files` never overlap; the second waits. A run's
`started_at` is when the work actually starts (after waiting for the shared
slot or the backup folder check), not when the request was accepted. The backup
folder probe runs before taking the shared slot and is bounded by 5 seconds.
Only one check runs at a time: a second caller waits for the running check
until that check has run for 5 seconds; only after that is it "hanging", when
callers answer `no_backup_folder` at once until it comes back. A caller
cancelled by its own request never writes "not available" into the kept
answer. A fresh probe before a run updates the cached GET answer, so GET shows
`no_backup_folder` right after a 409. GET task
availability is cached for 30 seconds; a run checks fresh. A stop cancels a
running task, removes its staging folder and records `failed` with error
`interrupted`.

## Admin requests (admin only)

- `GET /api/v1/admin/tasks` — all five tasks (availability cached 30s) with `id`, `schedule` (`every`,
  `at`, `keep` or `null` for fixed), `running`, `last_run` (`started_at`,
  `finished_at`, `result` `ok|failed`, `error`, `summary`), `last_success`
  (newest `ok` run in the same shape, or `null`), `next_run_at`,
  `unavailable` (`null|no_backup_folder`). Summary fields: `size_bytes` and
  `kept` for backup, `files` and `damaged` for check_files, `deleted` for
  clear_notifications. `last_success` reflects the recorded run only; it does
  not check whether the backup folder was later deleted by hand.
- `POST /api/v1/admin/tasks/{id}/run` — `202`; errors `409 task_running`,
  `409 no_backup_folder`; all five tasks can be run by hand.
- `PUT /api/v1/admin/tasks/{id}/schedule` — `every`, `at`, `keep` saved as one
  `server.yaml` commit; `409 task_fixed` for recovery/notifications and
  `409 settings_busy` when the settings lock is busy. `keep` is required for
  backup and rejected for the other two.

## check_files details

`check_files` lists the union of database object references and stored
objects. For a missing object it asks the database again; only a file still
needed is damaged. Transient read/open errors are tried once more; after the
second failure local storage counts the file as damaged, while S3/remote
storage fails the run with `storage_failed`.

## Audit

Group `server`: `backup.created` (`inventoryHash`, `formatVersion`),
`backup.failed` (`code`), `check_files.damaged` (`files`, `damaged`). Actor is
the person after a manual "run" and null (server) for scheduled runs. Schedule
changes record `server.settings_updated` with the acting admin.
