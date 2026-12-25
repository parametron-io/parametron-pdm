# Testing Strategy

PDM tests verify deterministic, storage-backed behavior without requiring a
real CAD runtime, an external database, or network access.

## Test Layers

```text
+-------------------------------------------------------------+
| End-to-end API & Runner flows                               |
| (checkout/checkin, job dispatch, Engine CLI execution)      |
+-------------------------------------------------------------+
| Workspace, lock, and commit orchestration                   |
| (write-ahead check-in, ref CAS, recovery, orphan GC)        |
+-------------------------------------------------------------+
| HTTP API handlers                                           |
| (request validation, auth, status mapping)                 |
+-------------------------------------------------------------+
| Storage and domain packages                                 |
| (SQLite migrations, repositories, ordering, determinism)    |
+-------------------------------------------------------------+
```

## Current Bootstrap Coverage

- `internal/pdm/config`: configuration parsing and validation.
- `internal/pdm/storage`: embedded SQLite migrations, idempotent re-run,
  foreign-key enforcement, and append-only `audit_events` triggers.
- `internal/pdm/httpapi`: `/healthz` status code, method handling, and JSON
  payload.

## Future Layers

The Phase 1 task breakdown adds coverage for project/repository persistence,
object storage, checkout/check-in with global locks and write-ahead intents,
the runner protocol, the Engine CLI executor, and an end-to-end Hello CAD
flow. Bare Git tests must use temporary directories and must not depend on a
remote or network.

## Verification Commands

```bash
nix develop --command go test ./...
nix develop --command go vet ./...
```
