# ADR 0004: Engine CLI Invocation Boundary

- Status: Accepted
- Date: 2026-12-25

## Context

Engine is a one-shot, headless CLI executor. The retired Engine HTTP API is
gone; persistent orchestration, job state, and runner coordination belong to
PDM and Runner. The System Overview identifies the CLI and machine-readable
input/output contracts as the Runner-to-Engine execution boundary.

## Decision

- Runner materializes a job-scoped workspace using PDM API calls and presigned
  object-storage URLs with a short-lived job-scoped token. Runners never read
  or write bare Git repositories directly.
- Runner invokes Engine as a single process per job:
  `parametron --project <workspace>/prm.project.json --out <output-dir>`.
  The job definition selects the project entry point and parameters; Runner
  does not interpret engineering DSL semantics.
- Runner treats the Engine result as:
  - process exit code;
  - `<run output>/prm.report.json` (deterministic execution report);
  - the local record package (`parametron-record-package/`);
  - declared derived artifacts produced under the output root.
- Engine receives no PDM credentials, job state, or scheduling context. Runner
  owns timeouts, cancellation, process-tree cleanup, log capture, and reporting
  outcomes back to PDM.
- Runner uploads declared outputs to PDM object storage (presigned upload) and
  completes the job with the normalized record and artifact references.
- The concrete YAML job schema and runner wire protocol remain owned by their
  own contracts; this ADR fixes only the invocation boundary.

## Consequences

- Engine remains a deterministic, testable, standalone tool with no service
  lifecycle.
- PDM and Runner can evolve job orchestration without changing Engine
  engineering semantics.
- Multi-job concurrency is a PDM/Runner concern; Engine processes are isolated
  per job workspace.
