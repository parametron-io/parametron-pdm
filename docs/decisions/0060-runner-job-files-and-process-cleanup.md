# ADR 0060: Job-Written File Safety and Job Process Cleanup

- Status: Accepted
- Date: 2026-12-31

## Context

A job can leave a named pipe (`mkfifo`) at `prm.report.json`, at a record
package file, or at a declared artifact path. Opening a FIFO for reading blocks
until a writer appears, so the runner could wait forever and never accept the
next job even after the job timeout or cancellation.

A job can also start a process with `setsid`, a double fork, or clear its
environment with `env -i`. Killing the job's process group missed those
descendants, and an environment marker could be removed by the job itself. The
leftover process kept running after the job ended and could alter files while
the next job ran as the same user.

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
- **Track job processes by the Linux process tree below a child subreaper.**
  When a job user is configured (`--job-user`), before starting a job the
  runner calls `prctl(PR_SET_CHILD_SUBREAPER, 1)` on itself, so every orphaned
  descendant reparents to the runner process instead of PID 1 — including
  processes started with `setsid`, a double fork, or `env -i`. After the job's
  root process ends (passed, failed, canceled, or timed out) and before reading
  results or returning to the worker loop, the runner:
  - builds the process tree below the runner PID from `/proc/<pid>/status`
    (`PPid`, `Uid`, `State`);
  - selects every descendant whose UID is the configured job user;
  - sends `SIGKILL` to the live ones and repeats the scan until none remain,
    because a process can start new children meanwhile;
  - collects ended direct-child processes with `wait4(pid, ..., WNOHANG)` on
    their exact PID (never `wait4(-1)`), so `os/exec` keeps ownership of its own
    child results and dead processes do not pile up;
  - fails the job with `job_process_cleanup_failed` instead of passing it if
    any such process is still present after the 2-second cleanup limit.
  Processes of the same user that are not below the runner in the process tree
  are never touched. In `--job-user` mode the job command also sets `WaitDelay`
  so an escaped descendant that keeps inherited stdout/stderr pipes open
  cannot delay `Wait` and cleanup.
  - This avoids requiring writable cgroup delegation across hosts/containers.
    Unlike an environment marker, the subreaper parent relationship cannot be
    cleared by `env -i`; matching both the subtree and the job user's UID keeps
    unrelated same-user processes safe. The runner uses Linux `/proc` and
    `prctl`; non-Linux and Windows process cleanup are out of scope.
  - The cleanup applies to Engine and shell executors. The container executor
    is out of scope for this decision. In join mode with a job user, if cleanup
    still cannot finish, the runner reports the job failed with
    `job_process_cleanup_failed`, takes no further job, and exits with an error
    so a container restart policy restarts it and removes the old container's
    processes.
- **Without a job user, process behaviour is unchanged.** When the runner is
  not started as root with `--job-user`, jobs run as the runner user, no
  subreaper or tree cleanup is enabled, and cleanup remains the existing
  process-group kill on timeout or cancellation.

## Consequences

- A FIFO at any job output path fails the job quickly with the existing
  non-regular-file/artifact failure codes; the next job runs normally.
- In `--job-user` mode no descendant of a finished job remains before results
  are read or the next job starts, even after `setsid`, a double fork, or
  `env -i`; unrelated same-user processes outside the runner subtree are
  untouched; a cleanup that cannot finish fails the job instead of passing it.
- Existing `os.OpenRoot` confinement from ADR 0059 is preserved.

## Verification

- `internal/pdm/runner/job_pipe_unix_test.go`: FIFO as Engine report, record
  package manifest, record package file, Engine artifact, and shell artifact;
  each fails quickly and a following shell job passes. Shell FIFO swap rejection
  is covered by `job_fifo_unix_test.go`, which also opens a FIFO through
  `PrepareUploadFileInRoot` with a short deadline.
- `internal/pdm/runner/job_process_unix_root_test.go` (run as root in CI): a
  `setsid` process is gone after a passed, failed, canceled, or timed-out shell
  job and a passed/failed Engine job; `env -i` with and without `setsid` and a
  double fork are cleaned up; an outside-tree same-user decoy remains alive;
  and a leftover job A cannot change the uploaded artifact of job B.
- `internal/pdm/runner/job_process_unix_test.go`: process-tree cleanup kills
  and reaps descendants (including `env -i`) and cleanup failure fails the job.
