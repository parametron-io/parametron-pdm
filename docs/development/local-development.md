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
go run ./cmd/parametron-pdm --addr :8080 --data-dir ./data
```

On startup, PDM creates the data directory, opens `<data-dir>/pdm.db` (SQLite,
WAL mode), applies embedded migrations, and listens on `--addr`.

Check liveness:

```bash
curl -i http://127.0.0.1:8080/healthz
```

The response is JSON:

```json
{"service":"parametron-pdm","status":"ok","version":"dev"}
```

The default data directory layout is:

```text
<data-dir>/
  pdm.db            SQLite database (metadata, locks, intents, audits)
  git/              bare Git repositories (added by the repository task)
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
