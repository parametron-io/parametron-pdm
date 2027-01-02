# ADR 0072: Fixed Server Tasks, Schedules, and Self-Managed Backups

- Status: Accepted
- Date: 2027-01-02

## Context

`parametron-pdm` must make its own backups, check stored files, and clean old
read notifications. Administrators observe and trigger five fixed tasks, change
three schedules in `server.yaml`, and rely on a contract with Studio. Backups
must run while people continue working, keep only task-owned folders, and stop
cleanly with the server.

## Decision

### Five fixed tasks

The only tasks are `backup`, `recovery` (every minute), `notifications` (every
5 seconds), `check_files`, and `clear_notifications`. No API/setting adds a
task. `recovery` and `notifications` keep their last run in memory only; the
three configurable tasks store the last 30 completed runs in `task_runs`
(`0030_scheduled_task_runs.sql`). Any unfinished stored run at startup or
graceful stop becomes `failed` with error `interrupted`.

### Schedule and time zone

`server.yaml` gains optional `tasks` keys with built-in values that start
nothing after an update: `backup` (`every: never`, `at: "02:30"`, `keep: 7`),
`check_files` (`every: never`, `at: "03:00"`), `clear_notifications` (`every:
never`, `at: "04:00"`). `every` is `never`, `day`, or `sunday`; `at` is `HH:MM`
in `company.time_zone` (UTC without a company); `keep` is 1..30. Schedules are
saved with `PUT /api/v1/admin/tasks/{id}/schedule` in one commit, preserving
other settings/logo, and audited as `server.settings_updated` with the acting
admin. Fixed tasks return `409 task_fixed`.

Wall-clock occurrence calculation uses one digits-only `HH:MM` parser for
`server.yaml` validation and scheduling (`+1:00` is rejected), runs once for a
DST-skipped time at the first valid instant after the gap (including midnight
gaps such as Cairo/Santiago) and once for a repeated time (the earliest
occurrence on that local date). `task_schedule_state` persists the last handled
occurrence per mutable task. A missed occurrence is not marked handled at
startup: the catch-up is recorded in memory for ten minutes after startup,
survives a second restart, and is marked handled only when the run actually
starts. A normal scheduled run that occurs before the waiting catch-up starts
cancels the waiting catch-up. Schedule changes read current tasks inside the
settings lock and change only that task; the full settings save preserves the
tasks it finds inside the lock.

### Backup configuration and execution

`PDM_BACKUP_DIR` (config file `backup_dir`, flag `--backup-dir`) is the parent
folder. If it is inside the data folder or contains it, server startup fails
with an explanation. Missing/unset/not-writable does not stop the server: a
warning is logged and the backup task reports `unavailable: no_backup_folder`;
manual runs return `409 no_backup_folder` and scheduling retries availability.
GET task availability uses the 30-second cache; manual/scheduled runs perform a
fresh timed probe (5s) before starting.
The Docker image creates `/backups` owned by UID/GID 10001 and Compose mounts a
second volume there.

A backup task run creates `parametron-backup-<UTC>` (`20060102T150405Z`) with
`backup.CreateOnline`, verifies the promoted folder with `backup.Verify`, and
only then removes old backups/stale staging. Only real directories (never a
symlink) with an exact owned name (`parametron-backup-<UTC>` or
`.parametron-backup-staging-<UTC>-<12hex>`) and the exact marker
`.parametron-backup.marker` are ever deleted; foreign folders, symlinks and
name-matching folders without a valid marker are left untouched. After a
verified backup the newest `keep` owned backups remain and older owned backups
plus owned stale staging are removed. Free space is checked after the snapshot
inside `CreateOnline`; `not_enough_space` fails the run without deleting any
older backup. Online backup staging is removed on failure/cancellation.

### Concurrency, checks, and cleanup

`backup` and `check_files` share one storage worker slot so they never overlap;
the second waits. Running/queued state is reflected by `running: true`; a
second run of the same task returns `409 task_running`. Stops cancel task
contexts; copy loops check context so shutdown ends a task within seconds,
`CreateOnline` removes its staging folder, and the stored run records
`failed`/`interrupted`. `check_files` reads every unique stored object (union
of DB object references and object-storage listing), treats missing objects and
SHA-256 mismatches as damaged, returns `summary.files`/`summary.damaged`, and
records `check_files.damaged` (details `files`, `damaged`) when damaged > 0.
`clear_notifications` deletes read notifications whose `read_at` is older than
90 days and reports `summary.deleted`.

### HTTP and audit contract

- `GET /api/v1/admin/tasks` returns the five fixed tasks with `id`, `schedule`
  (`every`, `at`, `keep` or `null` for fixed), `running`, `last_run`
  (`started_at`, `finished_at`, `result` `ok|failed`, `error`, `summary`),
  `next_run_at`, and `unavailable` (`null|no_backup_folder`).
- `POST /api/v1/admin/tasks/{id}/run` returns `202`; fixed tasks may be run by
  hand; errors `409 task_running`, `409 no_backup_folder`, `404 not_found`.
- `PUT /api/v1/admin/tasks/{id}/schedule` accepts `every`, `at`, `keep`, returns
  the updated task; errors `409 task_fixed`, `400 invalid_request`.
- Audit events in group `server`: `backup.created` (`inventoryHash`,
  `formatVersion`), `backup.failed` (`code`), `check_files.damaged` (`files`,
  `damaged`). Actor is the person for manual runs and null (server) for
  scheduled runs. Schedule changes use `server.settings_updated` with the
  acting admin. Responses, logs and audit never contain passwords/keys/secrets.

## Consequences

- After upgrade nothing runs until an admin configures a schedule.
- A backup on the same disk does not protect against disk failure; operators
  copy the backup volume/folder to another computer (documented in the backup
  runbook).
- Existing `backup create --out` CLI behavior and manifest format v1 are
  unchanged; task backups restore through the same verification/restore path.

## Verification

Service tests cover DST skipped/repeated occurrences, missed run catch-up once
after 10 minutes, keep/retention with foreign folder/symlink/no-marker/owned
staging, not_enough_space preserving old backups, damaged and missing files,
clear-notifications age/read filters, last-30 history and startup interrupted
marking, queued backup/check_files serialization, and graceful stop of a
running backup with staging cleanup and `interrupted`. HTTP tests cover auth,
list shape, schedule commit/audit, error codes, fixed-task memory-only runs,
and manual backup success. Review follow-up tests cover: stale half backup
removal before the create/space check, keep protecting the new backup even
against later-named folders, unreadable size failing the run, check_files
missing re-check and local/remote retry semantics, concurrent schedule updates
with in-lock settings task preservation, digits-only `HH:MM` parsing, missed
run state surviving restart until start, normal run cancelling a waiting
catch-up, Cairo/Santiago midnight DST gaps, and the 30s availability cache with
a timed hanging probe.

## Related

- [ADR 0071: Online Consistent Hybrid Backups](0071-online-consistent-hybrid-backups.md)
- [Tasks and Self-Managed Backups](https://github.com/parametron-io/parametron-pdm/blob/main/docs/development/tasks.md)


## Follow-up: backup availability probe and started_at

Backup-folder availability uses a single in-flight probe per folder. A second
caller waits for the running check, at most until that check has run for 5
seconds; only after that is it considered hanging, and callers answer
`no_backup_folder` at once until the check comes back. Still only one check
runs at a time, and a caller cancelled by its own request returns unavailable
to itself without writing "not available" into the kept answer. When the check
completes its result updates the 30-second cache. A fresh check before a run also updates the cached
answer, so a GET immediately after `409 no_backup_folder` reflects the same
unavailable state. Mutable task `started_at` is recorded inside the run start
after waiting for the shared storage slot (or folder availability), never at
help-request acceptance time, so a `check_files` run queued behind a long
`backup` shows when it actually started. `PUT /api/v1/admin/tasks/{id}/schedule`
documents its existing `409 settings_busy` response in OpenAPI.


## Follow-up: last_success for each task

`GET /api/v1/admin/tasks` includes `last_success` for every task: the newest
run with result `ok` in the same shape as `last_run`, or `null` when none
exists. Mutable task history cleanup keeps the newest 30 runs and always keeps
the newest `ok` run per task even when more than 30 failures follow, so the
last good backup remains visible and stored. Fixed tasks track last success
alongside last run in memory. It reports the recorded run only and does not
check whether a backup folder was later removed by hand.
