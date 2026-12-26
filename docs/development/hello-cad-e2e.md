# Hello CAD End-to-End Proof (Phase 1 Exit Evidence)

This document records the verified Phase 1 "Hello, CAD" flow across the PDM
HTTP API, the Runner worker, and the one-shot Engine CLI, and lists the
explicit non-claims and cross-repository follow-ups.

The proof is a permanent Go test:

```bash
nix develop --command go test ./internal/pdm/e2e -run TestHelloCADEndToEnd -v
```

It runs in the default test suite with no network access and no real FreeCAD.
The Engine CLI is invoked against the committed fixture project with a
controlled external CAD runtime script.

## Prerequisite: Engine CLI

The Engine CLI is a test prerequisite, never bundled in this repository. The
test resolves it in this order:

1. `PARAMETRON_ENGINE_BIN` — path to a built `parametron` binary;
2. `PARAMETRON_ENGINE_REPO` — path to a `parametron-engine` checkout, built with
   `go build ./cmd/parametron`;
3. sibling checkout at `../parametron-engine` relative to this repository.

If none is available, the test fails with an explicit prerequisite message.
The CI workflow checks out `parametron-io/parametron-engine` at `engine-src`,
builds the binary, and sets `PARAMETRON_ENGINE_BIN`.

## Fixture

Committed under `testdata/hello-cad/`:

| File | Role |
| --- | --- |
| `prm.project.json` | Project mapping: DSL entry, source model resource, table resource |
| `hello-cad.dsl` | Authoring DSL: profile (`output_dir`, `metadata_enabled`), product `Box`, table-cell parameter |
| `tables/fasteners.json` | JSON table resource (`fasteners`, keyed by `sku`) |
| `input/box.FCStd` | CAD source input (compatible with the optional real FreeCAD path) |
| `controlled-runtime.py` | Controlled external CAD runtime implementing the Engine runtime contract (`success` and `PARAMETRON_CAD_PROOF_MODE=runtime_failure`) |

By default the test sets `PARAMETRON_FREECAD_RUNTIME` to
`testdata/hello-cad/controlled-runtime.py`. For opt-in real FreeCAD coverage,
set `PARAMETRON_HELLO_CAD_REAL_FREECAD=1` and provide a production-style runtime
wrapper through `PARAMETRON_FREECAD_RUNTIME` (for example a built
`parametron-freecad`); this path is not exercised by the default suite or CI.

## Scripted Flow and Assertions

The E2E test drives every step through the PDM HTTP API except the Runner
worker invocation (in-process worker using the real protocol client) and the
Engine CLI subprocess:

1. **Create project and repository** — `POST /api/v1/projects`,
   `POST /api/v1/projects/{project}/repos`; default visibility and identities
   verified.
2. **Seed the committed fixture repository** — upload objects via presigned PUT,
   checkout all fixture paths (locks acquired atomically), check in all fixtures
   with an idempotency key (initial commit), release the lock group.
3. **Checkout with lock and modify DSL** — checkout only `hello-cad.dsl`:
   - verified returned tree includes all files, only the requested DSL path is
     `locked`/`writable` with lock id and lock group, other paths stay read-only;
   - presigned download URL returns the exact committed DSL bytes;
   - a second checkout of the locked path returns `409 lock_conflict` with
     `path` and `lockGroupId` details;
   - the downloaded DSL is edited (`hello_cad_out` → `hello_cad_out_e2e`),
     uploaded through a presigned URL, and checked in as a `modify` change;
   - lock group released; a second edit advances the branch for stale-base
     coverage.
4. **Write-ahead intent finalization** — all seeded/edited intents are
   `committed` with matching `commit_sha`; an overlapping stale-base check-in is
   rejected with `409 stale_base` (`current_head`, `conflicting_paths`) before
   preparing any intent.
5. **Trigger job and run Runner** — `POST /api/v1/repos/{repo}/jobs` enqueues an
   `engine` workflow job for the head commit with required engine version and
   adapter capabilities; Runner registers, heartbeats, picks with a job-scoped
   token, materializes the workspace from presigned URLs, runs
   `parametron --project <workspace>/prm.project.json --out <output-dir>` with
   the controlled runtime, uploads artifacts, and completes.
6. **Persistence and artifact assertions** — job is `passed` with exit code 0,
   runner id, start/finish timestamps; artifacts include `prm.report.json`,
   CSV, export manifest, `prm.result.json`, and the STEP artifact; every stored
   artifact checksum/size equals the object-store bytes; the Engine report
   status is `success` and its STEP checksum/size equal the stored STEP
   artifact; the normalized record manifest is schema `1.0`, keyed
   `engine-run:<planHash>`, and contains execution, artifact, observation, and
   verification families.
7. **Deterministic and idempotent identities** — replaying the edit check-in
   with the same idempotency key and request returns the same commit SHA and
   request hash without new audit events; a second job on the same commit
   reproduces the DSL hash and relocation-stable artifact checksums (CSV,
   export manifest, result JSON) while PDM job/artifact rows remain distinct.
   Engine plan/job/attempt identities are workspace-relocation-sensitive by
   contract and are not compared across different job workspaces.
8. **Audit query** — `GET /api/v1/projects/{project}/audit-events` returns
   events in ascending id order; expected counts are asserted for
   `project.created`, `repo.created`, `repo.lock_acquired`,
   `repo.lock_released`, `repo.checkin`, `job.queued`, `job.picked`, and
   `job.completed`; runner-originated events carry `origin=runner` and
   `runner:<id>` credentials; exact `action` filtering works; unknown project
   returns `404`.
9. **Failure paths** —
   - stale base: deterministic `409 stale_base` with current head and
     conflicting paths (step 4);
   - lock conflict: deterministic `409 lock_conflict` with holder details
     (step 3);
   - runtime failure: `PARAMETRON_CAD_PROOF_MODE=runtime_failure` makes the
     controlled runtime fail; Engine exits nonzero; the job is `failed` with
     `failure.code=engine_exit_nonzero`, nonzero exit code, engine log tail
     containing `controlled_runtime_failure`, no artifacts, and no normalized
     record.
10. **Recovery and orphan GC** — an unreferenced uploaded object aged past the
    grace period is deleted by `RunRecovery`, while committed `lfs_objects`
    content and job artifact objects are retained; an expired lock row is
    released; repository head remains the last checked-in commit.

## Phase 1 Task Mapping

| Task | Delivered surface | Verified by |
| --- | --- | --- |
| #2 | Bootstrap identity, project/repository persistence, bare Git init, audit | store/service/httpapi unit tests; E2E project/repo creation and audit queries |
| #3 | Object storage, presigned URLs, global locks, checkout/checkin intents, ref CAS, recovery/GC | unit tests; E2E lock/writable state, presigned download, lock conflict, edits, stale base, intents, recovery |
| #4 | Runner protocol, job lifecycle, job-scoped tokens, Engine CLI executor, artifacts | unit/smoke tests; E2E real Engine CLI run, artifact checksums/records, runtime failure |
| #5 | End-to-end Hello CAD proof and documentation | `internal/pdm/e2e/hello_cad_test.go` and this document |

## Explicit Non-Claims and Cross-Repository Follow-ups

- **Real FreeCAD** in this Phase 1 proof is opt-in only
  (`PARAMETRON_HELLO_CAD_REAL_FREECAD=1` plus a `PARAMETRON_FREECAD_RUNTIME`
  wrapper). The dedicated Phase 4 cross-repository release gate
  (`scripts/run_real_release_gate.py`, ADR 0033 / [Release Gate](release-gate.md))
  proves real Engine CLI + real FreeCAD 1.1.4 execution with the canonical
  capture fixture through PDM/Runner/record packages/notifications/audit and
  CLI backup/restore; default CI still remains hermetic.
- **Workspace relocation and Engine identities:** Engine plan/job/attempt
  identities change with job workspace paths; the E2E proof only compares
  relocation-stable surfaces.
- **Job declarations (`ci.yml`)**: Phase 1 uses the fixed `engine` workflow
  triggered through `POST /api/v1/repos/{repo}/jobs`; repository-declared YAML
  job definitions and automatic check-in CI triggers are not implemented yet.
- **Artifact delivery**: artifacts are persisted with checksum, size, and
  storage key, but a dedicated authenticated artifact download/presign API is
  not exposed yet.
- **Work items, PR gating, notifications, RBAC/policy compilation, hard forks,
  `dependencies`/`repo` lock scopes, `checkout --append`, and Studio** are
  later phases and remain out of scope.
- **Scheduling**: eligibility is deterministic (scope, engine version, adapter
  capability, license slots) with a fixed worker loop; multi-host heuristics and
  client-facing job cancellation are not part of Phase 1.
