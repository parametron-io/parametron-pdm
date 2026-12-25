# Local Development

This document covers building, running, and developing `parametron-pdm`
locally.

## Prerequisites

- Go 1.26+ (provided by the Nix devShell)
- Git (provided by the Nix devShell; used for bare repository operations)
- Python 3.10+ (provided by the Nix devShell)

The repository provides `flake.nix` with a development shell. Run project
commands through the devShell for determinism:

```bash
nix develop --command go build ./...
nix develop --command go test ./...
nix develop --command go vet ./...
```

## Running the PDM Server

```bash
go run ./cmd/parametron-pdm --addr :8080 --data-dir ./data --bootstrap-token dev-token
```

`--bootstrap-token` is required and has no built-in default. On startup, PDM
creates the data directory, opens `<data-dir>/pdm.db` (SQLite, WAL mode),
applies embedded migrations, ensures the fixed bootstrap identity (`admin`),
and listens on `--addr`.

Check liveness (public):

```bash
curl -i http://127.0.0.1:8080/healthz
```

The response is JSON:

```json
{"service":"parametron-pdm","status":"ok","version":"dev"}
```

All `/api/v1/...` endpoints require the bearer token:

```bash
AUTH="Authorization: Bearer dev-token"

# Create a project (visibility defaults to private)
curl -i -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"slug":"customer-a","name":"Customer A"}' \
  http://127.0.0.1:8080/api/v1/projects

# List projects (deterministic slug order)
curl -i -H "$AUTH" http://127.0.0.1:8080/api/v1/projects

# Create a repository; this initializes <data-dir>/git/<repo-id>.git on main
curl -i -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"slug":"part-x"}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a/repos

# Get the repository
curl -i -H "$AUTH" \
  http://127.0.0.1:8080/api/v1/projects/customer-a/repos/part-x
```

Errors use a stable JSON envelope:

```json
{"error":{"code":"visibility_exceeds_project","message":"repository visibility cannot be broader than project visibility"}}
```

Repository visibility defaults to `private` and cannot be broader than the
owning project's visibility.

The default data directory layout is:

```text
<data-dir>/
  pdm.db            SQLite database (metadata, locks, intents, audits)
  git/              bare Git repositories (<repo-id>.git)
  objects/          content-addressed object storage (added by the storage task)
```

## Database Migrations

Migrations are embedded SQL files under
`internal/pdm/storage/migrations/` and applied in filename order by
`DB.Migrate`. Applied versions are recorded in `schema_migrations`. Never edit
an applied migration file; add a new numbered migration instead.

## Testing

```bash
nix develop --command go test ./...
nix develop --command go vet ./...
```
