# ADR 0007: Runner Protocol and Job Lifecycle

- Status: Accepted
- Date: 2026-12-25

## Context

Engine is a one-shot CLI executor; PDM owns durable orchestration and job
state; Runner is a persistent worker service that polls PDM outbound (NAT-friendly
for Windows CAD machines) and starts Engine per job. Phase 1 includes one fixed
Engine workflow, one built-in `engine` executor, license-slot and
version/capability eligibility, job-scoped tokens, and artifact persistence.

## Decision

- **Runner authentication:** PDM requires an explicit `--runner-token`
  (separate from the bootstrap token). Register/heartbeat/pick calls use that
  bearer token; PDM stores its SHA-256 hash in `runners.token_hash`. Registration
  upserts by runner name and reports `os`, `engine_version`, `adapters`,
  `license_slots`, and `scope` (`global` or `project:<id>`).
- **Eligibility:** `POST /api/v1/runner/tasks/pick` is serialized through an
  in-process semaphore (capacity 4) and assigns the oldest eligible queued job
  with a CAS `queued -> running` update. Eligibility requires: runner scope
  matches the repository project (or global), `engine_version` matches
  `required_engine_version` when set, `adapters` cover `required_adapters`, and
  running jobs assigned to the runner are below `license_slots`.
- **Job-scoped tokens:** pick generates an opaque 32-byte token, stores only its
  SHA-256 hash in `job_tokens` with a 30-minute expiry, and returns the plaintext
  token once. Artifact upload-target and completion endpoints require this token
  for the matching job id. Completion consumes/deletes the token.
- **Job lifecycle:** `queued -> running -> passed | failed | canceled`. Only a
  running job can be completed; invalid transitions return `409 invalid_job_state`;
  missing, expired, wrong-job, or consumed tokens return `401 invalid_job_token`.
- **Workspace materialization:** pick returns the commit tree with per-file
  `path`, `sha256`, `size_bytes`, and a presigned download URL. Runner downloads
  and verifies size/SHA-256 into its own workspace; Runner never receives
  bootstrap credentials or direct bare-Git access.
- **Engine CLI executor:** Runner runs `parametron --project
  <workspace>/prm.project.json --out <output-dir>` from the workspace directory,
  locates the unique `prm.report.json` outside `parametron-record-package/`,
  validates `status == "success"`, requires and parses
  `parametron-record-package/prm.record-package.json`, collects the report plus
  declared artifacts from the run root (verifying checksum/size), uploads each
  artifact through a job-token presigned PUT target, and sends the normalized
  record manifest plus artifact descriptors on completion.
- **Runner-owned execution control:** Runner applies the job timeout and process
  group kill on timeout/cancellation. Exit 0 with complete outputs reports
  `passed`; nonzero exit reports `failed` with `engine_exit_nonzero`; timeout
  reports `failed` with `job_timeout`; runner shutdown/cancellation reports
  `canceled` with `job_canceled` (completion uses a fresh short context). Missing
  or invalid Engine outputs report `failed` with `invalid_engine_output`;
  artifact collection/upload failures use `artifact_*` and
  `artifact_upload_failed` codes. Failure details and a bounded log tail
  (4 KiB) are persisted in `jobs.failure_json`.
- **Completion payload:** PDM validates artifact metadata (unique names,
  non-empty content type, valid SHA-256, non-negative size), verifies each object
  exists in object storage with matching size, stores `artifacts` rows and
  `jobs.normalized_record_json`, and records `job.completed` audit events.
  `passed` requires `exit_code == 0` and no failure object.
- **Audit events:** `job.queued` (origin `api`), `job.picked` and `job.completed`
  (origin `runner`, actor credential `runner:<id>`), all scoped to the repository.
- **Job trigger and inspection:** authenticated clients enqueue jobs with
  `POST /api/v1/repos/{repo}/jobs` (optional `commit_sha`, defaults to current
  default-branch head; optional `trigger_event`; `engine` workflow only;
  optional `required_engine_version`/`required_adapters`) and inspect them with
  `GET /api/v1/jobs/{id}`.

## Consequences

- Runners cannot bypass scheduling policy or access repository internals.
- Job failures are explicit, durable, and classified rather than inferred.
- Artifacts and normalized records are associated with `(job, repo, commit)`.

## Boundaries

This decision does not:

- add generic `shell`/`container` executors (Phase 2/3);
- add a client-facing job cancellation API, PR/WorkItem CI gating, or
  notifications;
- define multi-host scheduling heuristics beyond deterministic eligibility and
  license-slot checks;
- define Engine's internal authoring or record semantics.

## Related architecture

- [ADR 0004: Engine CLI Invocation Boundary](0004-engine-cli-invocation.md)
- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
