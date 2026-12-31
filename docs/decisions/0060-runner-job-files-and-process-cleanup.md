# ADR 0060: Job-Written File Safety and Job Process Cleanup

- Status: Accepted
- Date: 2026-12-31

## Context

A job can leave a named pipe (`mkfifo`) at `prm.report.json`, at a record
package file, or at a declared artifact path. Opening a FIFO for reading blocks
until a writer appears, so the runner could wait forever and never accept the
next job even after the job timeout or cancellation.

A job can also start a process with `setsid`, putting it in another process
group. Killing the job's process group therefore missed descendants that kept
running after the job ended and could alter files while the next job ran as the
same user.

## Decision

- **Never wait for non-regular job files.** Every job-written path opened
  through `os.OpenRoot` (Engine report and record package files, declared
  Engine/shell artifacts, and upload re-opens) is opened with `O_RDONLY |
  O_NONBLOCK` on Unix. After `fstat`, the runner requires a regular file and
  rejects FIFOs, devices, directories, and escaping symlinks with the existing
  failure codes. `O_NONBLOCK` is a no-op for regular files; it prevents the
  open from blocking if a shell artifact is swapped from a regular file to a
  FIFO after the pre-check. The callers keep using `os.OpenRoot` for path
  confinement.
- **Track job processes with a per-job environment marker when a job user is
  configured.** `--job-user` jobs receive a random, short-lived
  `PARAMETRON_JOB_MARKER` environment entry (16 random bytes, hex; inherited by
  child processes including `setsid` descendants). `PARAMETRON_*` declaration is
  reserved, so job-declared environment cannot override it. After the job's
  root process ends — passed, failed, canceled, or timed out — and before the
  runner reads the job's results or returns to the worker loop, it scans `/proc`
  for processes whose UID matches the job user and whose environment contains
  that exact marker entry, sends `SIGKILL`, and repeats until none remain (or a
  2-second bound is reached). The marker is not a runner secret and is never
  logged.
  - This avoids requiring writable cgroup delegation across hosts and
    containers. Matching both the job user's UID and the unique marker guarantees
    that another process owned by the same user (for example another program
    running as `nobody`) is never signalled.
  - The cleanup applies to Engine and shell executors. The container executor
    is out of scope for this decision. In `--job-user` mode the runner also sets
    `WaitDelay` on the job command so a `setsid` descendant that keeps inherited
    stdout/stderr pipes open cannot delay `Wait` and therefore cannot delay
    marker cleanup.
- **Without a job user, process behaviour is unchanged.** When the runner is
  not started as root with `--job-user`, jobs run as the runner user, no marker
  is injected, and cleanup remains the existing process-group kill on timeout
  or cancellation. The same-user guarantee only applies to `--job-user` mode.

## Consequences

- A FIFO at any job output path fails the job quickly with the existing
  non-regular-file/artifact failure codes; the next job runs normally.
- In `--job-user` mode no `setsid` descendant of a finished job remains before
  results are read or the next job starts, while unrelated same-user processes
  are untouched. Process tracking uses Linux `/proc`; a job that deliberately
  removes its inherited environment marker is outside this detection.
- Existing `os.OpenRoot` confinement from ADR 0059 is preserved.

## Verification

- `internal/pdm/runner/job_pipe_unix_test.go`: FIFO as Engine report, record
  package manifest, record package file, Engine artifact, and shell artifact;
  each fails quickly and a following shell job passes. Shell FIFO swap rejection
  is covered by `job_fifo_unix_test.go`, which also opens a FIFO through
  `PrepareUploadFileInRoot` with a short deadline.
- `internal/pdm/runner/job_process_unix_root_test.go` (run as root in CI): a
  `setsid` process is gone after a passed, failed, canceled, or timed-out shell
  job and a passed/failed Engine job; a same-user decoy process without the
  marker remains alive.
- `internal/pdm/runner/job_marker_test.go`: without a job user no job marker is
  injected.
