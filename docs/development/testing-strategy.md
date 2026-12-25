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
| (request validation, auth, status mapping)                  |
+-------------------------------------------------------------+
| Storage and domain packages                                 |
| (SQLite migrations, repositories, ordering, determinism)    |
+-------------------------------------------------------------+
```

## Current Coverage

- `internal/pdm/config`: configuration parsing and validation, including the
  required bootstrap token.
- `internal/pdm/storage`: embedded SQLite migrations, idempotent re-run,
  foreign-key enforcement, and append-only `audit_events` triggers.
- `internal/pdm/model`: visibility parsing/defaults, visibility-ceiling matrix,
  slug and name validation, stable error codes.
- `internal/pdm/audit`: append-only event insertion with deterministic metadata
  serialization and database-level UPDATE/DELETE rejection.
- `internal/pdm/gitstore`: bare repository initialization under
  `<data-dir>/git/<repo-id>.git` on branch `main`, no worktree, `HEAD` check.
- `internal/pdm/store`: bootstrap identity idempotency, project/repository
  persistence, deterministic slug ordering, duplicate conflicts, transactional
  rollback when bare Git initialization fails, and audit co-writing.
- `internal/pdm/service`: project creation defaults/validation, repository
  visibility ceiling matrix, bare Git coordination, rollback behavior.
- `internal/pdm/httpapi`: `/healthz`, bearer-token authentication, project and
  repository create/get/list flows, strict JSON decoding, error envelope and
  status mapping, visibility ceiling rejection, not-found behavior.

## Future Layers

Later Phase 1 tasks add coverage for object storage, checkout/check-in with
global locks and write-ahead intents, the runner protocol, the Engine CLI
executor, and an end-to-end Hello CAD flow. Bare Git tests use temporary
directories and never depend on a remote or network.

## Verification Commands

```bash
nix develop --command go test ./...
nix develop --command go vet ./...
```
