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
  objects/          content-addressed object storage (<aa>/<sha256>)
  presign.key       local HMAC key for presigned object URLs (0600, generated)
```

## Workspace Flow (Checkout / Check-in)

Object content is uploaded first through a presigned PUT URL, then locked and
checked in through the workspace API. All `/api/v1/...` calls require the
bearer token; presigned `/api/v1/objects/{sha256}` URLs are used without it.

```bash
REPO=1
AUTH="Authorization: Bearer dev-token"
SHA=$(printf 'hello\n' | sha256sum | cut -d' ' -f1)
SIZE=6

# 1. Request a presigned upload URL and PUT the bytes
UPLOAD_URL=$(curl -sS -H "$AUTH" -H 'Content-Type: application/json' \
  -d "{\"sha256\":\"$SHA\",\"size_bytes\":$SIZE}" \
  http://127.0.0.1:8080/api/v1/repos/$REPO/objects | python3 -c 'import sys,json; print(json.load(sys.stdin)["upload_url"])')
printf 'hello\n' | curl -sS -X PUT --data-binary @- "http://127.0.0.1:8080$UPLOAD_URL"

# 2. Checkout: atomically lock file paths and receive tree/download links
curl -sS -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"scope":"file","paths":["docs/a.txt"]}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/checkout

# 3. Check-in using base_commit_sha from checkout (empty on an unborn branch)
curl -sS -H "$AUTH" -H 'Content-Type: application/json' \
  -d "{\"base_commit_sha\":\"\",\"idempotency_key\":\"first-checkin\",
       \"changes\":[{\"path\":\"docs/a.txt\",\"action\":\"add\",\"sha256\":\"$SHA\"}]}" \
  http://127.0.0.1:8080/api/v1/repos/$REPO/checkin

# 4. Release the lock group when the lock is no longer needed
curl -sS -X DELETE -H "$AUTH" \
  http://127.0.0.1:8080/api/v1/repos/$REPO/locks/$LOCK_GROUP_ID
```

Check-in behavior:

- Locks are repository-global (no branch column) and acquired all-or-nothing.
- Every changed path must be locked by the calling actor; check-in does not
  release locks, so call `DELETE .../locks/{group}` explicitly when done.
- `request_hash` is computed deterministically by the server; reusing an
  idempotency key with the same request returns the same commit.
- Stale `base_commit_sha` with disjoint changed paths is re-derived on the
  current head; overlapping changes return `409 stale_base`.
- Text content is stored raw in Git blobs; binary content is stored as an
  LFS-style pointer in Git while the bytes remain in object storage.
- A background recovery pass expires locks, finalizes or fails stale prepared
  intents, and deletes unreferenced objects older than the grace period.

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
