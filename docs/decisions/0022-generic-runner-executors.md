# ADR 0022: Generic Shell and Container Runner Executors with Repository Job Definitions

- Status: Accepted
- Date: 2026-12-26

## Context

Task #36 extends the PDM Runner beyond the built-in Engine CLI executor with
repository-declared `shell` and `container` job definitions, deterministic
capability/version/scope eligibility, confined workspace execution, bounded
output, artifact upload through the existing job-scoped protocol, and injectable
container runtimes without requiring Docker/network in default tests.

## Decision

- **CI job template schema (`templates/ci.yaml`):** `JobTemplateEntry` adds
  optional `executor` (defaults to `workflow` for compatibility), `working_directory`,
  `command`, `script`, `image`, `environment`, `artifacts`,
  `required_capabilities`, and `timeout_seconds`. `workflow`/`executor` accept
  `engine`, `shell`, `container`; if both are declared they must match.
  Validation rules:
  - `engine`: only legacy requirements (no command/script/image/environment/
    working-dir/artifacts); existing Engine CLI behavior is unchanged.
  - `shell`: `command` XOR `script` required; non-empty image rejected.
  - `container`: non-empty single-token `image` required; `command` XOR
    `script` required.
  - Shell/container `working_directory` must be a relative confined directory
    (reject absolute, backslash, NUL, `..`); environment keys must be shell
    variable names and cannot override reserved boundary variables (`PATH`,
    `HOME`, `TMPDIR`, `LANG`, `PDM_*`, `PARAMETRON_*`); artifact patterns must
    be relative confined paths/globs without escape/duplicates; capabilities
    must match `^[a-z0-9]+(?:-[a-z0-9]+)*$` without duplicates;
    `timeout_seconds` is 0..3600. Default template remains `default` engine.
- **Job schema/scheduling (migration `0015`):** `runners.capabilities_json`
  (default `["engine"]`), `jobs.executor` (default `engine`),
  `jobs.job_definition_json` (default `{"executor":"engine"}`), and
  `jobs.required_capabilities_json` (default `["engine"]`), with an executor/
  status index. `CreateJobInput` adds `job_definition` and
  `required_capabilities`. Resolution:
  - named `job_definition` selects compiled `templates/ci.yaml` entry;
  - legacy/omitted workflow (`""`/`engine`) creates an ad-hoc engine job as
    before (input requirements preserved);
  - other `workflow_name` selects a definition with that name, or the unique
    definition whose executor matches; ambiguous/missing definitions return
    `invalid_job_definition`/`unsupported_workflow` deterministically;
  - jobs persist `executor`, effective required capabilities (executor
    capability always included, unioned with template/input capabilities
    sorted), required engine version (input override or template), required
    adapters, and the complete job definition; `workflow_name` is the effective
    executor name for compatibility. Without an explicit definition,
    `workflow_name=shell` remains `unsupported_workflow` until a matching
    repository definition exists.
- **Eligibility (`PickJob`):** runner registration adds explicit
  `capabilities` (omitted defaults to `["engine"]`, validated/sorted); a job is
  picked only when the runner has all effective required capabilities (including
  the executor), requested engine version (when non-empty), requested adapters,
  matching project scope, and available license slots. `PickedJob` carries
  `executor` and the full `job_definition` alongside the existing job-scoped
  workspace/token; protocol semantics remain unchanged.
- **Shell executor:** Runner worker dispatches by `executor`. Shell jobs
  materialize the commit workspace through existing presigned job-scoped file
  downloads, create job-local `tmp`/`home` directories, resolve the confined
  working directory inside the workspace, and execute either `command` argv
  directly or `script` through the configured shell interpreter
  (`--shell-interpreter`, default `/bin/sh`). Environment is explicit and
  deterministic: allowlisted base `PATH` (host PATH value only, never the full
  host environment), confined `HOME`/`TMPDIR`, `LANG=C.UTF-8`, plus declared
  non-reserved environment variables; PDM bootstrap/runner credentials and
  bare-Git paths are never inherited. Processes run in their own process group
  with timeout (`min(JobTimeout, definition.timeout_seconds)` when set) and
  cancellation kill; logs use a bounded 64 KiB last-window capture with 4 KiB
  failure tail. Classification: `shell_start_failed`, `shell_exit_nonzero`,
  `job_timeout`, `job_canceled`, `workspace_*`, `invalid_working_directory`/
  `working_directory_missing`, `invalid_job_definition`, artifact errors, and
  `artifact_upload_failed`. Declared artifact patterns (relative globs sorted
  by name, max 100 files/64 MiB each) are read, SHA-256 checksummed, uploaded
  via existing job-scoped artifact targets/objects (inheriting storage quota
  hooks) and reported in completion without a normalized record.
- **Container executor:** `ContainerExecutor` uses injectable
  `ContainerRuntime.Run(ctx, ContainerExecutionRequest, stdout, stderr)`
  selecting from an executable runtime request (`image`, `command`,
  `WorkingDirectory`, filtered `Environment`, host `WorkspaceDir`). Container
  jobs use the same confined workspace materialization/artifact collection and
  process-timeout/cancel classification (`container_exit_nonzero`,
  `container_runtime_failed`, `container_start_failed`, `job_timeout`,
  `job_canceled`, etc.). The default `CommandContainerRuntime`
  (`--container-runtime`, default `docker`) runs:
  `run --rm --network=none -v <workspace>:/workspace:rw -w /workspace/<wd> -e K=V... <image> <command...>`
  with sorted environment, no host env mounts/credentials, and process-group
  kill on ctx cancellation. Container capability is opt-in via runner
  `--capabilities` (default `engine,shell`); tests inject fake runtimes and
  real runtime tests are opt-in/explicit (no Docker/network in default suite).
- **Worker/config:** Runner CLI adds `--capabilities` (default `engine,shell`),
  `--shell-interpreter` (default `/bin/sh`), and `--container-runtime` (default
  `docker`), validates capability format/uniqueness, sends capabilities in
  registration, and dispatches jobs by executor; existing Engine workflow
  tests and behavior remain unchanged.
- **Audit:** `job.queued`, `job.picked`, and `job.completed` audit metadata
  include `executor`; queued includes `jobDefinition`/`requiredCapabilities`;
  existing artifact upload/completion quota rejection audit remains the hook
  for shell/container artifacts.

## Consequences

- Repositories can declare deterministic shell/container CI jobs in compiled
  policy; runners opt in through explicit capabilities and execute them through
  the existing job-scoped protocol with confined environments/workspaces,
  bounded logs, process-group timeout/cancel, checksummed artifacts, and quota
  enforcement.
- Default tests stay hermetic (fake container runtime, local shell, httptest
  PDM); Engine CLI path is unchanged.

## Boundaries

This decision does not implement hosted runner fleets, cloud build services, a
plugin marketplace, Studio/job UI, arbitrary container network policy beyond
`--network=none` in the default command runtime, or changes Engine CLI
invocation semantics; the `engine` executor remains first-class.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
- [ADR 0007: Runner Protocol and Job Lifecycle](0007-runner-protocol-and-job-lifecycle.md)
- [ADR 0018: Storage Quota Enforcement](0018-storage-quota-enforcement.md)
