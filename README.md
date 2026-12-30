# Parametron PDM

Parametron PDM is the product orchestrator and single product-facing API entry
point for Parametron. It owns projects and repositories, server-side bare Git
and content-addressed object storage, global checkout/locking policy, durable
engineering data, append-only audit events, job scheduling, and runner
coordination.

The supported product execution path is:

```text
Studio -> PDM -> Runner -> Engine -> CAD adapter
```

PDM does not perform Engine validation, planning, engineering verification, or
CAD-native operations.

## Status

Initial implementation bootstrap. Implemented so far: `/healthz`, fixed
bootstrap identity with bearer-token authentication, project and repository
persistence with visibility ceiling enforcement, bare Git repository
initialization, content-addressed object storage with presigned URLs, global
file locks, checkout/check-in with write-ahead intents and branch ref CAS,
recovery/orphan-GC hooks, runner registration/pick/complete protocol with
job-scoped tokens, the Engine CLI executor, job/artifact persistence, audit
event queries, the end-to-end Hello CAD proof, project `.parametron`
configuration repositories with deterministic policy validation/compilation,
declarative RBAC with concrete team memberships and workflow-state narrowing,
branch-aware checkout/check-in and jobs over a branch model, dependency-aware
locks with cached reference graphs and compiled lock-policy leases/heartbeat/
transfer/force-unlock, a WorkItem core for repository-scoped Issues with typed
fields/relations/comments/linked paths, pull request lifecycle with reviews,
hybrid release merge and config-repo gating, deterministic workflow
engine/automation for repo lifecycle and Issue/PR events, a native in-app
notification engine with outbox debounce/coalescing and SSE stream, durable
Engine record-package ingestion and deterministic normalized record/package
query APIs, deterministic project storage quota enforcement with concurrency-safe
reservations, independent hard-fork provenance with two-stage intentional sync,
deterministic two-level Project Manager Board/Table/Roadmap read views,
optional external webhook/email notification adapters with encrypted endpoint
configuration, repository-declared shell/container runner executors with
confined workspaces, deterministic hybrid SQLite/object/Git backup and restore
CLI, production local user login/sessions/API tokens with user administration
and rotatable break-glass bootstrap credentials, file/environment/flag server
configuration with single-node topology validation, bounded HTTP timeouts/CORS/
rate-limit/body middleware, request correlation/structured access logs,
liveness/readiness endpoints, bounded Prometheus metrics, graceful shutdown,
local and S3/MinIO-compatible object storage adapters with direct presigned
upload/download URLs, per-runner credentials with legacy-token migration and
revocation/rotation, deterministic runner stale/offline/revoked state
transitions, authorized job cancel/retry with token invalidation, policy-driven
stale-runner/expired-lease job recovery, hardened webhook egress/SSRF policy
with verified SMTP TLS, versioned rotating notification/presign keyrings,
deterministic audit JSONL export, redacted outbox/delivery operator
observability APIs with audit links, WorkItem attachments with bounded
path/type/size validation, presigned object upload/download, quota/GC/backup
integration and immutable metadata, lock-free read-only repository browsing
with tree/file metadata and presigned downloads, deterministic commit history
with parents/metadata, changed-path listings and text/binary-aware diffs,
confirmed project/repository rename/display/visibility updates, archive
read-only states, soft-delete retention with active-work/force safety checks,
config-repository protection and fork/sync provenance preservation, an
explicit opt-in real Engine+FreeCAD cross-repository release gate with
CLI backup/restore validation, opt-in bounded load/soak, failure-injection,
and migration/backup/key-rotation validation stages, a complete production
deployment/operations runbook, and append-only audit events. The canonical
design and ownership documents live in `parametron-docs`:

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [System Overview](https://github.com/parametron-io/parametron-docs/blob/main/docs/architecture/system-overview.md)
- [Repository Boundaries](https://github.com/parametron-io/parametron-docs/blob/main/docs/architecture/repo-boundaries.md)

Implementation decisions for this repository are recorded in
[`docs/decisions/`](docs/decisions/).

## Repository Layout

| Path | Responsibility |
| --- | --- |
| `cmd/parametron-pdm/` | PDM HTTP server entry point |
| `cmd/parametron-runner/` | Persistent Runner worker entry point |
| `internal/pdm/config/` | Server configuration parsing |
| `internal/pdm/model/` | Domain types, visibility ceiling, slug validation, and stable error codes |
| `internal/pdm/audit/` | Append-only audit event writer |
| `internal/pdm/gitstore/` | Bare Git repository initialization and plumbing commit construction |
| `internal/pdm/objstore/` | Immutable content-addressed object storage and presigned URLs |
| `internal/pdm/store/` | SQLite persistence, locks, intents, and audit co-writes |
| `internal/pdm/service/` | Project, repository, workspace, and job flows |
| `internal/pdm/runner/` | Runner protocol client, worker loop, and Engine CLI executor |
| `internal/pdm/e2e/` | End-to-end Hello CAD proof (PDM API + Runner + Engine CLI) |
| `internal/pdm/policy/` | `.parametron` config schemas, diagnostics, default templates, compiler |
| `internal/pdm/storage/` | SQLite storage, embedded migrations, and core schema |
| `internal/pdm/httpapi/` | Product-facing HTTP API handlers |
| `testdata/hello-cad/` | Committed Hello CAD fixture project and controlled runtime |
| `scripts/run_real_release_gate.py` | Opt-in real Engine+FreeCAD cross-repository release gate wrapper |
| `scripts/run_production_validation.py` | Opt-in bounded load/soak, failure-injection, and upgrade validation stage runner |
| `api/openapi.yaml` | OpenAPI surface description |
| `docs/` | Repository-local development docs and decision records |

The Runner worker service lives under `cmd/parametron-runner/` in this
repository.

## Development

See the [Production Operations Runbook](docs/development/production-operations-runbook.md),
[Local Development](docs/development/local-development.md),
[Running with Docker](docs/development/docker.md),
[Testing Strategy](docs/development/testing-strategy.md), and the
[Documentation Map](docs/development/docs-map.md).

## License

Parametron PDM is distributed under the GNU Affero General Public License v3.0
(AGPL-3.0). See [LICENSE](LICENSE).
