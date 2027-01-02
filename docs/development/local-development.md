# Local Development

This document covers building, running, and developing `parametron-pdm`
locally.

> Production deployment, configuration, security, monitoring, backup
> scheduling, upgrades, rollback, and incident recovery are covered by the
> [Production Operations Runbook](production-operations-runbook.md). This
> document focuses on local development and endpoint workflows.

## Prerequisites

- Go 1.26+ (provided by the Nix devShell)
- Git (provided by the Nix devShell; used for bare repository operations)
- Python 3.10+ (provided by the Nix devShell)

The repository provides `flake.nix` with a development shell. Run project
commands through the devShell for determinism:

```bash
nix develop --command go build ./...

# Release/versioned binary (injects the version reported by /healthz, /readyz,
# and parametron_pdm_build_info on /metrics; default is "dev"):
nix develop --command go build -ldflags "-X parametron/internal/pdm/httpapi.Version=0.1.0" -o ./bin/parametron-pdm ./cmd/parametron-pdm
nix develop --command go test ./...
nix develop --command go vet ./...
```

## Running the PDM Server

```bash
go run ./cmd/parametron-pdm --addr :8080 --data-dir ./data --bootstrap-token dev-token --runner-token dev-runner-token
```

`--bootstrap-token`/`--bootstrap-token-file` are optional; without them a
fresh server prints a one-time setup code block and exposes the unauthenticated
first-setup endpoints (`GET /api/v1/setup`, `GET /api/v1/setup/logo`,
`POST /api/v1/setup/verify`, `POST /api/v1/setup`) until setup completes.
`--runner-token`/`--runner-token-file` (or the corresponding `PDM_*`
environment/config-file values) are required while
`runner_legacy_token_enabled` is true (the default); strict per-runner mode
does not require the shared token. On startup, PDM creates the data directory,
opens `<data-dir>/pdm.db` (SQLite, WAL mode), applies embedded migrations,
creates the fixed bootstrap identity (`admin`) only when a bootstrap token is
configured, and listens on `--addr`.

### Production Configuration, Secret Files, and Topology

Prefer a config file plus secret files instead of putting long-lived tokens on
the command line. Precedence is: defaults -> config file (`--config` or
`PDM_CONFIG`, strict YAML/JSON with snake_case keys) -> `PDM_*` environment
variables -> explicit CLI flags (highest). Relative key paths default to
`<data-dir>/presign.key` and `<data-dir>/notification.key`.

```yaml
# pdm.yaml (example)
addr: "127.0.0.1:8080"
data_dir: "/var/lib/parametron-pdm"
deployment_mode: "single-node"
bootstrap_token_file: "/run/secrets/pdm-bootstrap-token"
runner_token_file: "/run/secrets/pdm-runner-token"
presign_key_file: "/var/lib/parametron-pdm/presign.key"
notification_key_file: "/var/lib/parametron-pdm/notification.key"
read_header_timeout: "10s"
read_timeout: "30s"
write_timeout: "0s"        # 0 keeps SSE streams alive
idle_timeout: "120s"
shutdown_timeout: "15s"
max_request_body_bytes: 1048576
rate_limit_per_minute: 0   # 0 disables; e.g. 600 enables per-IP token bucket
rate_limit_burst: 60
cors_allowed_origins: ["https://studio.example"]  # exact origins or "*"
```

```bash
PDM_CONFIG=pdm.yaml go run ./cmd/parametron-pdm
# Equivalent env overrides (flags override env/file):
# PDM_ADDR, PDM_DATA_DIR, PDM_BACKUP_DIR, PDM_DEPLOYMENT_MODE,
# PDM_BOOTSTRAP_TOKEN_FILE / PDM_BOOTSTRAP_TOKEN,
# PDM_RUNNER_TOKEN_FILE / PDM_RUNNER_TOKEN,
# PDM_PRESIGN_KEY_FILE, PDM_NOTIFICATION_KEY_FILE,
# PDM_READ_HEADER_TIMEOUT, PDM_READ_TIMEOUT, PDM_WRITE_TIMEOUT,
# PDM_IDLE_TIMEOUT, PDM_SHUTDOWN_TIMEOUT,
# PDM_MAX_REQUEST_BODY_BYTES, PDM_RATE_LIMIT_PER_MINUTE,
# PDM_RATE_LIMIT_BURST, PDM_CORS_ALLOWED_ORIGINS
```

Secret files must be regular files containing a single non-empty token (max 8
KiB; surrounding whitespace trimmed). Do not set both a token and its token
file in the same source. The supported topology is **single-node** only:
one PDM process owns one local data directory (SQLite, bare Git, objects,
keys); multi-instance/shared-data-directory/HA deployments are rejected.
See [ADR 0025](../decisions/0025-production-server-configuration-and-observability.md).

The server applies configured HTTP read-header/read/write/idle timeouts and
drains in-flight requests on shutdown up to `shutdown_timeout`. Middleware adds
safe `X-Request-ID` correlation, structured `slog` access logs without query
strings/headers/bodies/secrets, panic recovery, explicit CORS origin
allowlisting (403 `cors_origin_not_allowed` for unlisted Origins), optional
per-IP rate limiting (429 `rate_limited`, health/readiness/metrics GETs exempt),
and bounded request bodies (413 `request_too_large`).

Check liveness (public, process only):

```bash
curl -i http://127.0.0.1:8080/healthz
```

Readiness (public, database + storage directories):

```bash
curl -i http://127.0.0.1:8080/readyz
```

```json
{"checks":{"dependencies":"ok"},"service":"parametron-pdm","status":"ready","version":"dev"}
```

Liveness response is JSON:

```json
{"service":"parametron-pdm","status":"ok","version":"dev"}
```

The default version is `dev`; build-time injection uses Go `-ldflags -X`:
`go build -ldflags "-X parametron/internal/pdm/httpapi.Version=0.1.0" ./cmd/parametron-pdm`.
The injected value appears in `/healthz`, `/readyz`, and
`parametron_pdm_build_info{version="0.1.0"} 1` on `/metrics` without changing
their schemas. To verify the ldflags injection in isolation:
`PDM_EXPECT_BUILD_VERSION=0.1.0 go test -ldflags "-X parametron/internal/pdm/httpapi.Version=0.1.0" ./internal/pdm/httpapi -run TestBuildTimeVersionInjectionContract`.

Operator metrics are exposed publicly at `GET /metrics` in Prometheus text
format 0.0.4 (protect at the reverse proxy if required). They include bounded
HTTP method/route/status counters and durations, in-flight gauge,
database-ready/project/repository/check-in-intent/quota gauges, lock
active/expired gauges, job and notification outbox/delivery status gauges, and
`parametron_pdm_backup_last_restore_timestamp_seconds` from the last
`restore.completed` audit event (0 when none).

All `/api/v1/...` endpoints require the bearer token:

```bash
AUTH="Authorization: Bearer dev-token"

# Create a project (visibility defaults to private)
curl -i -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"slug":"customer-a","name":"Customer A"}' \
  http://127.0.0.1:8080/api/v1/projects

# List projects (deterministic slug order)
curl -i -H "$AUTH" http://127.0.0.1:8080/api/v1/projects

# Create a repository; this initializes <data-dir>/git/<repo-id>.git on the
# configured main branch (built-in default main)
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

Repository visibility follows `defaults.repository.visibility` (`project` by
default, or `private`) and cannot be broader than the owning project's
visibility. Repository-specific `visibility_follows_project`,
`max_file_bytes`, and `delete_merged_branch` settings are admin-only PATCH
fields; see [Server-Wide Settings](server-settings.md) and
[ADR 0066](../decisions/0066-repository-defaults-and-settings.md).

The default data directory layout is:

```text
<data-dir>/
  pdm.db            SQLite database (metadata, locks, intents, audits)
  git/              bare Git repositories (<repo-id>.git)
  objects/          content-addressed local object storage (<aa>/<sha256>)
  presign.key       local HMAC key for local PDM presigned URLs (0600, generated)
  notification.key  notification endpoint encryption key (0600, generated)
```

### S3/MinIO-Compatible Object Storage (Optional)

`object_store` defaults to `local`. To use S3/MinIO-compatible object storage
for content-addressed objects without changing API shapes, configure:

```yaml
object_store: "s3"
s3_endpoint: "https://minio.example.internal:9000"  # or host:port + s3_use_tls
s3_bucket: "parametron-pdm-objects"
s3_region: "us-east-1"
s3_access_key_id: "pdm-access-key"
s3_secret_access_key_file: "/run/secrets/pdm-s3-secret"
s3_path_style: true
s3_use_tls: true
s3_timeout: "30s"
s3_retries: 3
s3_presign_ttl: "15m"
```

External delivery security settings (defaults shown):

```yaml
webhook_allow_http: false              # require https unless explicitly allowed
webhook_allow_private_targets: false   # deny loopback/private/link-local unless explicitly allowed (metadata always denied)
webhook_max_redirects: 0               # 0 denies redirects; up to 5 revalidated hops
smtp_allow_insecure: false             # only with explicit true may endpoints use use_tls=false
smtp_ca_file: ""                       # optional PEM CA bundle for SMTP TLS trust
smtp_timeout: "20s"                    # SMTP dial/TLS/send timeout (endpoint timeout_seconds overrides)
```

Env: `PDM_WEBHOOK_ALLOW_HTTP`, `PDM_WEBHOOK_ALLOW_PRIVATE_TARGETS`,
`PDM_WEBHOOK_MAX_REDIRECTS`, `PDM_SMTP_ALLOW_INSECURE`, `PDM_SMTP_CA_FILE`,
`PDM_SMTP_TIMEOUT`, `PDM_SMTP_HOST`, `PDM_SMTP_PORT`, `PDM_SMTP_FROM`,
`PDM_SMTP_USERNAME`, `PDM_SMTP_PASSWORD_FILE`; flags use the matching
`--webhook-*` / `--smtp-*` names. Server-wide SMTP configuration and the
admin status/test endpoints are documented in
[Server Status and Server-Wide Email](server-status-and-server-email.md).
Webhook config allows `url` and `timeout_seconds` (1..300); email config allows
`host`, `port`, `from`, `username`, `use_tls` (default true), `timeout_seconds`
(1..300). Unsafe webhook targets/redirects fail deterministically with
`failureCode` audit metadata (`webhook_scheme_not_allowed`,
`webhook_target_denied`, `webhook_dns_failed`, `webhook_redirect_denied`,
`webhook_redirect_limit`, `webhook_timeout`, etc.); SMTP failures classify
`smtp_tls_required`, `smtp_tls_failed`, `smtp_timeout`,
`smtp_insecure_transport_denied`, etc. Failing destinations never block in-app
notification delivery.

### Bounded Production Validation Stages (Opt-in)

Default tests remain fast/hermetic; bounded load/soak, failure-injection, and
upgrade/backup validation are explicit opt-in targets:

```bash
nix develop --command python3 scripts/run_production_validation.py \
  --stage all \
  --workspace /tmp/parametron-pdm-production-validation \
  --report /tmp/parametron-pdm-production-validation/production-validation-report.json
```

Stages: `load` (`PARAMETRON_LOAD_SOAK=1`), `failure`
(`PARAMETRON_FAILURE_INJECTION=1`), `upgrade`
(`PARAMETRON_UPGRADE_VALIDATION=1`). Bounded load knobs
(`PARAMETRON_LOAD_WORKERS`, `PARAMETRON_LOAD_ITERATIONS`,
`PARAMETRON_LOAD_JOBS`, `PARAMETRON_LOAD_SSE_CLIENTS`) have documented defaults
and ranges; direct `go test` commands and CI stage wiring are in
[Production Validation Targets](production-validation.md). The wrapper
requires Nix, verifies the expected test actually passed (never silently
skips), writes an explicit JSON report, and exits non-zero on failure. The CI
workflow runs the stages on manual dispatch, weekly schedule, or a PR labeled
`production-validation`; default `test-suite.yml` stays hermetic.

### Real Engine + FreeCAD Release Gate (Opt-in)

The default test suite is hermetic; the cross-repository real gate is explicit:

```bash
nix develop --command python3 scripts/run_real_release_gate.py \
  --engine-repo ../parametron-engine \
  --freecad-repo ../parametron-freecad \
  --workspace /tmp/parametron-pdm-release-gate \
  --report /tmp/parametron-pdm-release-gate/release-gate-report.json
```

Prerequisites: Nix, sibling `parametron-engine` and `parametron-freecad`
checkouts (or `PARAMETRON_ENGINE_BIN`, `PARAMETRON_FREECAD_RUNTIME`,
`PARAMETRON_PDM_BIN` env/bin flags), FreeCAD 1.1.4 available through the
FreeCAD flake build/smoke, and the canonical_lifecycle fixture with Git LFS data
(`git lfs pull`); a Git LFS pointer fails explicitly. The wrapper builds the
Engine CLI, production `parametron-freecad` launcher, and PDM CLI, runs the
gate test (`PARAMETRON_RELEASE_GATE=1`) through the real Engine CLI/Runner/
FreeCAD path, and writes wrapper + harness reports. Missing prerequisites never
silently skip and produce `status:"failed"` reports; see
[Release Gate](release-gate.md) for exact flags, evidence schema, CI workflow,
and non-claims.

### Project/Repository Lifecycle Administration

```bash
# Rename/display/visibility updates (owner/policy admin; active entities only)
curl -X PATCH -H "Authorization: Bearer $AUTH" -H 'Content-Type: application/json' \
  -d '{"name":"Customer A Prod","description":"Production line"}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a
curl -X PATCH -H "Authorization: Bearer $AUTH" -H 'Content-Type: application/json' \
  -d '{"slug":"part-x-prod","name":"Part X","visibility":"private"}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a/repos/part-x
# Archive/unarchive (idempotent read-only freeze; default lists exclude archived)
curl -X POST -H "Authorization: Bearer $AUTH" http://127.0.0.1:8080/api/v1/projects/customer-a/repos/part-x/archive
curl -X POST -H "Authorization: Bearer $AUTH" http://127.0.0.1:8080/api/v1/projects/customer-a/repos/part-x/unarchive
curl -X POST -H "Authorization: Bearer $AUTH" http://127.0.0.1:8080/api/v1/projects/customer-a/archive
curl -H "Authorization: Bearer $AUTH" "http://127.0.0.1:8080/api/v1/projects?include_archived=true"
# Confirmed soft-delete retention (query or JSON body; force required for repos/forks/project repos)
curl -X DELETE -H "Authorization: Bearer $AUTH" \
  "http://127.0.0.1:8080/api/v1/projects/customer-a/repos/part-x?confirm=true&force=true"
curl -X DELETE -H "Authorization: Bearer $AUTH" -H 'Content-Type: application/json' \
  -d '{"confirm":true,"force":true}' http://127.0.0.1:8080/api/v1/projects/customer-a
```

Updates record `project.updated`/`repo.updated`; archive/unarchive records
`project.archived|unarchived`/`repo.archived|unarchived`; delete records
`repo.deleted`/`project.deleted`. Default list endpoints exclude archived
entities; pass `include_archived=true` to include them. Archived projects/
repositories are read-only (`409 project_archived`/`repository_archived` for
mutations) while reads/browse/audit remain available. Deletion requires
`confirm=true` (`400 confirmation_required`); active locks/jobs/open PRs always
refuse (`409 *_has_active_locks|jobs|open_pull_requests`); fork/sync provenance
or non-config project repos require `force=true` (`409 force_required`);
`.parametron` config repos are protected (`409 config_repo_protected`) from
direct rename/archive/delete. Soft delete retains rows/Git/objects/records/
audit, frees original slugs for reuse (`deleted-<id>` tombstone slug), drops
deleted repos from project quota accounting, keeps fork provenance and marks
forks source-deleted (sync returns `404 fork_source_not_found`), and is
preserved by backup/restore. See
[ADR 0032](../decisions/0032-project-repository-lifecycle.md) and the
[Lifecycle Runbook](project-repository-lifecycle-runbook.md).

### Read-Only Repository Browsing and History

Studio-facing read APIs browse trees, files, commit history, and diffs without
locks or Git mutation (visible repo + `repo:read`; hidden in-revision teams and
outsiders are forbidden):

```bash
# Direct children at a path or recursive flat files (path ASC, limit 1..500 default 200)
curl -H "Authorization: Bearer $AUTH" "http://127.0.0.1:8080/api/v1/repos/1/tree?branch=main&path=docs"
curl -H "Authorization: Bearer $AUTH" "http://127.0.0.1:8080/api/v1/repos/1/tree?commit=<sha>&recursive=true&limit=100&offset=0"
# File metadata + presigned GET URL (binary flag resolves LFS pointer identity)
curl -H "Authorization: Bearer $AUTH" "http://127.0.0.1:8080/api/v1/repos/1/files/docs/readme.md?branch=main"
curl -H "Authorization: Bearer $AUTH" "http://127.0.0.1:8080/api/v1/repos/1/file-download?commit=<sha>&path=docs/readme.md"
# Commit history newest-first (limit 1..200 default 50), get, changed paths, diffs
curl -H "Authorization: Bearer $AUTH" "http://127.0.0.1:8080/api/v1/repos/1/commits?branch=main&limit=20&offset=0"
curl -H "Authorization: Bearer $AUTH" "http://127.0.0.1:8080/api/v1/repos/1/commits/<sha>"
curl -H "Authorization: Bearer $AUTH" "http://127.0.0.1:8080/api/v1/repos/1/commits/<sha>/changes?path=docs/readme.md"
curl -H "Authorization: Bearer $AUTH" "http://127.0.0.1:8080/api/v1/repos/1/commits/<sha>/diff?limit=50&offset=0"
curl -H "Authorization: Bearer $AUTH" "http://127.0.0.1:8080/api/v1/repos/1/diff?base=<baseSha>&head=<headSha>"
```

`branch` and `commit` are mutually exclusive; invalid/unknown paths, branches,
or commits return deterministic `invalid_path`/`branch_not_found`/
`invalid_commit`/`commit_not_found`/`file_not_found`/`invalid_request` errors.
Text diffs are unified Git patches truncated at 64 KiB (`truncated=true`);
binary files report `binary=true` plus `binary_summary` and never return binary
bytes. Browsing never acquires locks, appends audit events, or changes refs.
See [ADR 0031](../decisions/0031-read-only-repository-browsing.md).

### WorkItem Attachments

Attachments are immutable content-addressed objects linked to an Issue/PR via
metadata. Upload uses a presigned PUT target, then metadata is created with the
same checksum/size; download returns presigned GET targets only to authorized
`work-items:read` users.

```bash
# 1. Request upload target (requires work-items:write + visible repo)
curl -i -H "Authorization: Bearer $AUTH" -H 'Content-Type: application/json' \
  -d '{"path":"docs/spec.txt","content_type":"text/plain","sha256":"<64-hex>","size_bytes":1234}' \
  "http://127.0.0.1:8080/api/v1/repos/1/work-items/1/attachments/upload-target"
# -> {"sha256":"...","size_bytes":1234,"upload_url":"/api/v1/objects/<sha>?expires=...&signature=...","expires_at":"...","already_present":false}

# 2. Upload bytes via PRESIGNED PUT (no Authorization header)
curl -X PUT --data-binary @spec.txt \
  "http://127.0.0.1:8080/api/v1/objects/<sha>?expires=...&signature=..."

# 3. Create immutable attachment metadata (same path/content_type/sha/name checks)
curl -i -H "Authorization: Bearer $AUTH" -H 'Content-Type: application/json' \
  -d '{"path":"docs/spec.txt","content_type":"text/plain","sha256":"<64-hex>","size_bytes":1234}' \
  "http://127.0.0.1:8080/api/v1/repos/1/work-items/1/attachments"

# 4. List/filter/get/download target/delete metadata (delete leaves object for GC)
curl -H "Authorization: Bearer $AUTH" \
  "http://127.0.0.1:8080/api/v1/repos/1/work-items/1/attachments?path=docs/spec.txt"
curl -H "Authorization: Bearer $AUTH" \
  "http://127.0.0.1:8080/api/v1/repos/1/work-items/1/attachments/1/download"
curl -X DELETE -H "Authorization: Bearer $AUTH" \
  "http://127.0.0.1:8080/api/v1/repos/1/work-items/1/attachments/1"
```

Alias `POST .../attachments/upload` accepts the same body as upload-target.
Limits: path max 255 safe POSIX relative segments and no executable/active
extensions; content-type allowlist (plain/markdown/csv text, JSON, PDF, ZIP,
gzip, STEP/DXF/IGES, STL, PNG/JPEG/WebP/GIF, octet-stream; HTML/script/
executable rejected); size >0 and <=25 MiB (`attachment_too_large` 413);
checksum strict lowercase SHA-256. Duplicate path -> `409 attachment_exists`;
metadata add before object upload -> `409 attachment_object_missing`; size
mismatch -> `409 object_conflict`. Attachments count in project quota (reserved
at upload target, durable at metadata add; config repos exempt), are retained
by orphan GC and carried/verified by backup/restore. WorkItem responses include
`attachments` metadata; `GET /api/v1/repos/{repo}/work-items` filters
`has_attachments=true|false`, `attachment_path`, `attachment_content_type`.
Replacement is delete metadata + upload/add a new path entry (no in-place
mutation or version replacement). Mutations audit `issue.attachment_added` /
`issue.attachment_deleted`. See
[ADR 0030](../decisions/0030-workitem-attachments.md).

### Audit Export and Delivery Observability

Audit JSON export (existing `events` array plus `total`/`limit`/`offset`) and
streaming JSONL download:

```bash
# JSONL stream (deterministic ascending id; attachment download)
curl -i -H "$AUTH" \
  "http://127.0.0.1:8080/api/v1/projects/customer-a/audit-events?format=jsonl"
# Same via export alias, with action/scope filters and pagination
curl -i -H "Authorization: Bearer $BOOTSTRAP" \
  "http://127.0.0.1:8080/api/v1/projects/customer-a/audit-events/export?action=repo.checkin&scope=repo&scope_id=2&limit=500&offset=0"
```

Query filters: `action`, `scope`/`scope_type` (`all|project|repo`, never
`system`), `scope_id`, `limit` (1..1000; omitted preserves unbounded legacy
behavior), `offset`, `format` (`json|jsonl`). JSONL responses use
`Content-Type: application/x-ndjson; charset=utf-8`,
`Content-Disposition: attachment; filename="parametron-pdm-audit-<project>.jsonl"`,
`Cache-Control: no-store`, `X-Content-Type-Options: nosniff`; authorization
remains `policy:admin` on a visible project. Audit events stay append-only
(retained indefinitely; no update/delete path).

Outbox and external delivery status APIs (visible project +
`notifications:manage` or `policy:admin`; bounded `limit` 1..200, default 50,
stable ascending id order):

```bash
# Outbox observation: status=pending|dispatched|failed, event_type, endpoint_id
curl -H "Authorization: Bearer $BOOTSTRAP" \
  "http://127.0.0.1:8080/api/v1/projects/customer-a/notification-outbox?status=failed&limit=50&offset=0"

# Delivery observation: status=pending|delivered|failed, event_type, endpoint/endpoint_slug,
# endpoint_id, outbox_id, recipient_user_id
curl -H "Authorization: Bearer $BOOTSTRAP" \
  "http://127.0.0.1:8080/api/v1/projects/customer-a/notification-deliveries?status=failed&endpoint=primary-hook"
```

Aliases `/notifications/outbox` and `/notifications/deliveries` accept the same
filters. Responses include redacted payloads (`[REDACTED]`/`[REDACTED_URL]`,
bounded depth/size), safe `failure_code`/`last_error` only, endpoint slug/type
without config/secret values, delivery `status`/`terminal`/`attempt_count`/
`max_attempts`/`next_attempt_at`/`delivered_at`, and linked `audit_event_id`/
`audit_action`. Outbox rows retain pending/dispatched/failed history; deliveries
retain until endpoint deletion (cascade) or operator database maintenance; no
purge API is provided. See
[ADR 0029](../decisions/0029-audit-export-and-delivery-observability.md).

### Local Key Rotation (`notification.key` / `presign.key`)

Key files accept the legacy 32-byte hex format and a versioned JSON keyring
(`version: 1`, active `current` key id, retained keys with ids/hex/timestamps).
New notification encryption uses `v2:<key-id>:<payload>` and legacy values keep
`v1:`; decryption of old values falls back across retained keys. Presigned URLs
are signed with the active key and verified against all retained keys so old
URLs keep working during rotation. Rotate locally with:

```bash
parametron-pdm key rotate --notification-key-file /var/lib/parametron-pdm/notification.key
parametron-pdm key rotate --presign-key-file /var/lib/parametron-pdm/presign.key
# or: --kind notification|presign --key-file PATH
```

Rotation is atomic (0600), prints only key IDs/key count/timestamp, and keeps
previous keys for backward-compatible decryption/verification; backups copy
the keyring files and restore them unchanged. Restart the server after rotating
so it loads the new active key. Keep keyring files protected like secrets; no
external KMS is used.

Runner lifecycle settings (defaults shown):

```yaml
runner_legacy_token_enabled: true   # set false after migrating runners to per-runner credentials
runner_stale_after: "90s"
runner_offline_after: "5m"          # must be >= runner_stale_after
job_lease_duration: "30m"
stale_job_policy: "requeue"         # requeue | fail
```

Environment variables: `PDM_RUNNER_LEGACY_TOKEN_ENABLED`,
`PDM_RUNNER_STALE_AFTER`, `PDM_RUNNER_OFFLINE_AFTER`,
`PDM_JOB_LEASE_DURATION`, `PDM_STALE_JOB_POLICY`; flags use the matching
`--runner-*` / `--job-lease-duration` / `--stale-job-policy` names. When
legacy mode is disabled, `--runner-token`/`runner_token` may be omitted.

### Runner Credentials, Migration, Cancel/Retry, and Stale Recovery

- `POST /api/v1/runner/register` with the shared legacy token (while
  `runner_legacy_token_enabled=true`) registers/updates the runner and returns
  a one-time per-runner credential in `runner_token` (`pdp_runner_...`); only
  its SHA-256 hash is stored in `runner_credentials`. The bundled Runner worker
  automatically adopts `runner_token` for subsequent heartbeat/pick calls.
  Existing clients that keep using the shared token remain compatible until
  legacy mode is disabled.
- Instance-admin API to enroll/manage runners:
  `POST /api/v1/runners` (create offline runner + one-time credential),
  `GET /api/v1/runners`, `GET /api/v1/runners/{id}`,
  `GET /api/v1/runners/{id}/credentials`,
  `POST /api/v1/runners/{id}/credentials/rotate` (revokes old credentials,
  returns new raw token once),
  `DELETE /api/v1/runners/{id}/credentials` (revoke all), and
  `POST /api/v1/runners/{id}/revoke` (revoked runner cannot authenticate and its
  running jobs recover under `stale_job_policy`).
- Migration: (1) keep default hybrid mode, let legacy runners register and
  capture/configure their `pdp_runner_` tokens (or rotate credentials via
  admin API); (2) update runner configs/secret storage to per-runner tokens;
  (3) verify heartbeat/pick with credential tokens; (4) set
  `runner_legacy_token_enabled: false` and restart PDM. In strict mode the
  shared token is rejected; use admin enrollment for new runners.
- `POST /api/v1/jobs/{id}/cancel` cancels queued/running jobs (`repo:write`);
  `POST /api/v1/jobs/{id}/retry` (alias `/requeue`) requeues failed/canceled
  jobs. Both invalidate job tokens, clear job artifacts/artifact quota
  reservations, increment `attempt_count` on retry, and audit
  `job.canceled`/`job.requeued`. Terminal-state violations return
  `409 invalid_job_state`.
- Heartbeats older than `runner_stale_after`/`runner_offline_after` transition
  runners to `stale`/`offline` (`runner.stale`/`runner.offline` audit; heartbeat
  restores online with `runner.online`). Recovery passes (`RunRecovery`) recover
  running jobs assigned to stale/offline/revoked/missing runners or with
  expired job lease/token using `stale_job_policy`: `requeue` returns them to
  queued with incremented attempts and `job.requeued` audit, `fail` marks them
  failed with deterministic failure code and `job.failed` audit. Old runner
  job tokens are invalid immediately (`401 invalid_job_token`).
- See [ADR 0027](../decisions/0027-runner-credentials-and-job-lifecycle.md).

Equivalent `PDM_*` env vars and flags exist (`PDM_OBJECT_STORE`,
`PDM_S3_ENDPOINT`, `PDM_S3_BUCKET`, ..., `--object-store`, `--s3-endpoint`,
`--s3-bucket`, `--s3-secret-access-key-file`, ...). Secret files follow the
same single-token regular-file rules as other PDM secrets; direct and file
secrets cannot both be set in one source. In S3 mode `upload_url` and
`download_url` fields are direct SigV4 presigned URLs against the bucket;
local `/api/v1/objects/{sha256}` endpoints remain the local-mode flow. SQLite
and bare Git stay local under `<data-dir>`; local `objects/` is optional in
S3 mode and `/readyz` checks the bucket. Backup/restore CLI accepts the same
S3 flags and env defaults so operators can back up from or restore into S3.
See [Object Storage Adapter and Migration](object-storage-migration.md) and
[ADR 0026](../decisions/0026-s3-object-storage-adapter.md).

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
  LFS-style pointer in Git while the bytes remain in object storage. Both are
  streamed one file at a time instead of loaded into memory; the whole object
  is still read to EOF and checked against its SHA-256 (including S3 uploads),
  and a wrong object refuses the check-in without moving the branch (ADR 0062).
- A background recovery pass expires locks, finalizes or fails stale prepared
  intents, and deletes unreferenced objects older than the grace period.

## Running a Runner

Runner is a persistent worker that registers with PDM, polls outbound for jobs,
materializes the job workspace from presigned URLs, runs Engine CLI one-shot,
uploads artifacts, and reports completion:

```bash
go run ./cmd/parametron-runner \
  --pdm-url http://127.0.0.1:8080 \
  --token dev-runner-token \
  --name local-runner \
  --engine-version dev \
  --adapters freecad \
  --license-slots 1 \
  --scope global \
  --engine-bin parametron \
  --work-dir ./runner-work
```

Two runners on one computer without Docker need a separate `--work-dir` each,
because a runner empties `<work-dir>/jobs` when it starts.

Key flags: `--once` runs one register/heartbeat/pick cycle and exits; `--scope`
is `global` or `project:<id>`; `--job-timeout` bounds Engine execution;
`--poll-interval` and `--heartbeat-interval` tune polling. Engine is invoked as
`<engine-bin> --project <workspace>/prm.project.json --out <output-dir>` from
the job workspace directory. Runner owns timeout and cancellation (process
group kill) and reports explicit failure codes such as `engine_exit_nonzero`,
`job_timeout`, `job_canceled`, `invalid_engine_output`, `artifact_missing`,
`artifact_checksum_mismatch`, `artifact_size_mismatch`,
`workspace_materialization_failed`, and `artifact_upload_failed`.

Job-written files are opened through `os.OpenRoot` with a non-blocking open
and must be regular files; a named pipe (`mkfifo`) at the Engine report, record
package, or a declared artifact fails the job immediately with the existing
non-regular-file/artifact error code instead of hanging, and the next job runs.
When started as root with `--job-user`, before each job the runner makes itself
the Linux child subreaper (`prctl PR_SET_CHILD_SUBREAPER`) so orphaned job
descendants reparent to it; after every finished job (passed, failed, canceled,
or timed out) it walks the process tree below itself, kills every descendant
with the job user's UID until none remain, and reaps ended children with
`wait4` on their exact PID before reading results or starting the next job.
This covers `setsid`, double forks, and `env -i`; an unrelated process of the
same user outside the runner's process subtree is never touched. If processes
remain after the cleanup limit, the job fails instead of passing; in join mode
with a job user the runner reports that failed job, takes no other job, and
exits with an error so a container restart policy can start it again. Without
`--job-user`, process handling is unchanged (process-group kill only) and no
subreaper/tree cleanup is enabled. See
[ADR 0060](../decisions/0060-runner-job-files-and-process-cleanup.md).

Enqueue a job and inspect it:

```bash
# Enqueue an Engine job for the current default-branch head
curl -sS -H "$AUTH" -H 'Content-Type: application/json' -d '{}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/jobs

# Inspect job state, normalized record, failures, and artifacts
curl -sS -H "$AUTH" http://127.0.0.1:8080/api/v1/jobs/1
```

Job lifecycle: `queued -> running -> passed | failed | canceled`. Pick assigns
the oldest eligible queued job (scope, engine version, adapter capability, and
license-slot checks) and returns a short-lived job-scoped token used for
artifact upload targets and completion.

### Production User Authentication and API Tokens

Normal users authenticate with local username/email + password at
`POST /api/v1/auth/login`, receiving a short-lived bearer session token; the
raw token is returned once and stored hashed. Users can issue/list/revoke
personal API tokens under `/api/v1/auth/tokens`, and `POST /api/v1/auth/logout`
revokes the current session/API token. Passwords are PBKDF2-HMAC-SHA256 and are
never returned/logged/audited.

```bash
# Create a normal (optionally instance-admin) user with the bootstrap token
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"username":"alice","email":"alice@example.test","password":"correct-horse-battery"}' \
  http://127.0.0.1:8080/api/v1/users

# Login and capture the short-lived session token
curl -sS -X POST -H 'Content-Type: application/json' \
  -d '{"username":"alice","password":"correct-horse-battery"}' \
  http://127.0.0.1:8080/api/v1/auth/login

# Issue/list/revoke a personal API token (session or API bearer token auth)
curl -sS -X POST -H "Authorization: Bearer $SESSION" -H 'Content-Type: application/json' \
  -d '{"name":"studio-local"}' http://127.0.0.1:8080/api/v1/auth/tokens
curl -sS -H "Authorization: Bearer $SESSION" http://127.0.0.1:8080/api/v1/auth/tokens
curl -sS -X DELETE -H "Authorization: Bearer $SESSION" \
  http://127.0.0.1:8080/api/v1/auth/tokens/1

# Break-glass bootstrap rotation/disable (instance admin only; raw token returned once)
curl -sS -X POST -H "$AUTH" http://127.0.0.1:8080/api/v1/auth/bootstrap/rotate
curl -sS -X POST -H "$AUTH" http://127.0.0.1:8080/api/v1/auth/bootstrap/disable
```

`--bootstrap-token` seeds the persisted break-glass credential on first startup
only; later rotations/disables persist across restarts. Create a normal admin
account before disabling bootstrap. A fresh server without a bootstrap token is
configured through the printed setup code and the `/api/v1/setup*` endpoints;
once a real instance administrator exists (migrated, created through the admin
API, or created by setup), the persistent setup marker is set and setup is
never offered again. Admin user APIs: `POST/GET /api/v1/users`,
`GET /api/v1/users/{id}`, `POST /api/v1/users/{id}/disable|enable`; project
discovery: `GET /api/v1/projects/{project}/users`. Disabling a user revokes
active sessions/API tokens and blocks login; self/last-admin disable returns
`self_lockout`. Full admin management (`GET/POST /api/v1/admin/users`,
`GET/PATCH /api/v1/admin/users/{id}`, temporary password, sign-out, rename,
`release_locks`, self-service `POST /api/v1/auth/password`, and the
`must_change_password` route gate) is documented in
[User Management and Password Change](user-management.md). Project inventory,
ownership transfer, project limits, stored repository sizes, and admin lock
release are documented in [Admin Projects](admin-projects.md).

### Hybrid Backup and Restore

Operator CLI covers SQLite + object storage + bare Git + optional local key
files with a deterministic manifest (`manifest.json`) and integrity
verification. Prefer quiescing or stopping writes during backup for a strict
cross-component snapshot.

```bash
# Create (destination must be outside data-dir and missing/empty)
parametron-pdm backup create --data-dir ./data --out /var/backups/pdm/2026-12-26

# Verify manifest/database/migrations/objects/git fsck+refs/keys
parametron-pdm backup verify --backup /var/backups/pdm/2026-12-26

# Restore into a fresh data directory (non-empty target requires --force)
parametron-pdm restore --backup /var/backups/pdm/2026-12-26 --data-dir ./data-restored
parametron-pdm restore --backup /var/backups/pdm/2026-12-26 --data-dir ./data-restored --force
```

Backup is read-only on the source data directory and writes
`<backup-dir>.audit.jsonl` receipts. Restore verifies completely, builds a
verified staging tree, refuses unsafe/non-empty targets unless `--force` (which
atomically swaps the previous target aside), leaves failed targets untouched
for restartable retries, appends `restore.completed` to restored DB audit and
sidecar receipts, and logs `restore.failed` receipts beside the target. Secret
key files (`notification.key`, `presign.key`) are included when present and
restored mode 0600; protect backups accordingly. Remote object storage is
supported through the Go API `backup.CreateOptions.Objects` /
`backup.RestoreOptions.ObjectStore`; no HTTP endpoints are added. See
[Backup/Restore Runbook](backup-restore-runbook.md) and ADR 0023.

### Generic Shell / Container Job Definitions

Repositories declare jobs in compiled `templates/ci.yaml` alongside the
default Engine job:

```yaml
apiVersion: parametron.pdm/v1
kind: JobTemplate
jobs:
  - name: shell-lint
    workflow: shell            # or executor: shell
    working_directory: src     # confined relative workspace directory
    script: |
      mkdir -p ../out
      cat input.txt > ../out/lint.txt
    environment:
      LINT_MODE: strict        # PATH/HOME/TMPDIR/LANG/PDM_*/PARAMETRON_* reserved
    artifacts:
      - out/lint.txt
    required_capabilities: [shell-lint]
    timeout_seconds: 120
  - name: container-build
    workflow: container
    image: ghcr.io/example/build:1.0
    command: ["/bin/sh", "-c", "echo build > out/build.txt"]
    working_directory: "."
    artifacts: ["out/build.txt"]
    required_capabilities: [container-build]
```

Create a job by repository definition name (or legacy workflow name):

```bash
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"job_definition":"shell-lint"}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/jobs
```

Runner registration/CLI advertises explicit capabilities
(`--capabilities`, default `engine,shell`; include `container` explicitly to
opt in): `--shell-interpreter` defaults `/bin/sh`, `--container-runtime`
defaults `docker`. Pick eligibility requires all required capabilities
(including executor), engine version/adapters when declared, project scope,
and license slots. Shell/container workers materialize the commit workspace
with job-scoped tokens, confine working directories inside the workspace,
never inherit PDM bootstrap/runner credentials or bare Git access, kill process
groups on timeout/cancel, keep only bounded log tails, and upload declared
artifact globs (sorted, SHA-256 checksummed) through quota-enforced job artifact
targets. Container jobs run through an injectable runtime adapter; the default
command runtime invokes `docker run --rm --network=none -v workspace:/workspace:rw
-w /workspace/<wd> -e K=V... <image> <command...>` with only declared
environment. Default tests use fake runtimes; real Docker/network is never
required. Engine jobs remain unchanged.

### Project Manager Views (Board / Table / Roadmap)

Read-only deterministic views at two levels:

```bash
# Repository / product portfolio views
curl -sS -H "$AUTH" "http://127.0.0.1:8080/api/v1/projects/customer-a/views/repo?view=board"
curl -sS -H "$AUTH" "http://127.0.0.1:8080/api/v1/projects/customer-a/views/repo/table?status=in-progress&limit=50"

# Engineering work-item views across visible project repositories
curl -sS -H "$AUTH" "http://127.0.0.1:8080/api/v1/projects/customer-a/views/work-items?view=board&kind=issue"
curl -sS -H "$AUTH" "http://127.0.0.1:8080/api/v1/projects/customer-a/views/work-items/roadmap?date_from=2026-01-01&date_to=2026-12-31"
```

Board groups by compiled `status` (repo) or `card_status` (work-items) in
option order; Table rows are sorted by repository slug then work-item number;
Roadmap uses compiled `target_date`/`due_date` sorted by date then stable key
(undated items excluded from roadmap). Filters: repo `status`, `priority`,
`owner_team`; work-items `kind`, `state`, `issue_type`, `card_status`,
`priority`, `assignee`, `owner_team`, `label`, `repo_id`; roadmap `date_from`,
`date_to` (YYYY-MM-DD); pagination `limit` 1..200 default 50/`offset`.
Unknown/invalid filters fail `400 invalid_view_filter`; invalid level/view
fails `400 invalid_view`. Items are permission-filtered per current RBAC
ceiling and workflow narrowing (hidden in-revision repositories and config
repos excluded) and include live lock/latest-job/open-PR/review summaries.
Responses contain no server timestamps.

### Hard Fork and Intentional Two-Stage Sync

Hard fork creates an independent repository with provenance
(`forkedFromRepoId`/`forkedFromLabel`/`forkedFromSha`), copied bare Git
branches/objects, a provenance tag `forked-from/<sourceProject>/<sourceSlug>`,
and copied lfs/artifact/record-package data. Config repos cannot be forked;
internal/public forks cannot come from private source repos; target visibility
ceiling, source read/target admin permissions, and target project storage quota
are enforced atomically.

```bash
# Independent hard fork into target project
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"project":"customer-a","slug":"part-x-fork"}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/fork

# Stage 1: deterministic preview plan (commits, changed files, conflicts, records)
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' -d '{}' \
  http://127.0.0.1:8080/api/v1/repos/$FORK_REPO/sync/preview

# Stage 2: explicit confirmation opens snapshot tag + sync branch + PR
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"plan_id":1,"confirm":true}' \
  http://127.0.0.1:8080/api/v1/repos/$FORK_REPO/sync/apply
# Conflicts require explicit resolution: "resolution":"source" or "target"
```

Preview stores a plan with deterministic `plan_hash` and never changes fork
refs/PRs. Apply requires `confirm=true`, verifies source/target heads (stale
plans return `409 sync_plan_stale` and are marked stale), rejects unresolved
conflicts with `409 sync_conflict` + audit, preserves the pre-sync target head
as `sync-snapshot-<planHash12>`, creates a two-parent merge commit on
`sync/<sourceSlug>-<planID>`, and opens a PR through the existing PR workflow.
The fork target branch is not mutated directly; copied source record/artifact
context is quota-checked and audited (`repo.forked`, `repo.synced`). Replaying
an applied plan returns the same plan/PR idempotently. No background/automatic
synchronization exists.

### Project Storage Quota

Project `storage_quota_bytes` limits distinct content digests referenced by
non-config repositories across lfs objects, artifacts, and accepted record
packages (`.parametron` config repo content is exempt). `NULL` means unlimited,
`0` means zero allowed bytes. Usage reports durable used bytes plus active
pending reservations; upload targets, check-ins, and job/record-package
completion enforce the limit with `409 quota_exceeded` details
(`limit_bytes`, `used_bytes`, `reserved_bytes`, `requested_bytes`,
`additional_bytes`, `projected_bytes`) and `project.quota_rejected` audit.

```bash
# Read authoritative usage/quota
curl -sS -H "$AUTH" http://127.0.0.1:8080/api/v1/projects/customer-a/storage-quota

# Set a limit, or null for unlimited
curl -sS -X PATCH -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"storage_quota_bytes":104857600}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a/storage-quota
curl -sS -X PATCH -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"storage_quota_bytes":null}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a/storage-quota
```

Quota reads require project visibility + `repo:read`; updates require the
server `admin` role (project owners cannot change their project quota).
Shrinking below current usage is allowed (existing content remains readable,
new distinct content is rejected until usage fits). Pending upload targets and
check-in intents hold one-hour reservations; failed/expired operations and
recovery cleanup never corrupt derived usage.

New projects copy `defaults.project.storage_limit_gb` (default 20 GiB) and
`defaults.project.max_repositories` (default 50) at creation; existing
projects are unchanged. Server user roles (`admin`, `manager`, `member`) and
per-manager project limits are described in
[Server-Wide Settings](server-settings.md) and
[ADR 0064](../decisions/0064-server-roles-and-limits.md).

### Engine Record Packages and Normalized Record Queries

Runner job completion accepts an optional `record_package` descriptor set for
the Engine `parametron-record-package/` output (manifest plus normalized record,
raw evidence, and packaged artifact files uploaded through job-scoped object
targets). PDM validates contract/layout version `1.0`, the six normalized
families, outcome scoped paths, raw evidence allowlist, Engine identities, and
package file integrity; accepted packages are stored atomically with job
completion (`record_package.ingested` audit) and rejected packages return
deterministic `400 record_package_invalid` details plus a
`record_package.rejected` audit event without consuming the job token or
persisting partial records.

```bash
# Query normalized records for a repository
curl -sS -H "$AUTH" \
  "http://127.0.0.1:8080/api/v1/repos/$REPO/records?family=verification&plan_hash=$PLAN_HASH"

# Record detail (payload, provenance, artifact links with download URLs)
curl -sS -H "$AUTH" "http://127.0.0.1:8080/api/v1/repos/$REPO/records/$RECORD_ID"

# Accepted package detail (manifest, records, raw evidence/artifact download links)
curl -sS -H "$AUTH" "http://127.0.0.1:8080/api/v1/jobs/$JOB_ID/record-package"

# Project-wide query across visible project repositories
curl -sS -H "$AUTH" "http://127.0.0.1:8080/api/v1/projects/customer-a/records?repo_id=$REPO"
```

Record queries support filters `commit_sha`, `job_id`, `package_id`, `family`,
`outcome_key`, `record_key`, `identity_id`, `contract_path`, `plan_id`,
`plan_hash`, `source_revision_id`, `input_kind`, `input_identity`,
`verification_outcome`, `failure_class`, plus `limit` (1..200, default 50) and
`offset`, ordered deterministically by package id and manifest sequence. Reads
enforce repo/project visibility and RBAC/workflow narrowing; raw evidence stays
opaque metadata/object content and is never converted into normalized facts.

### External Notification Endpoints (Webhook / Email)

Optional project-scoped endpoints route outbox notifications externally while
in-app delivery stays the default. Endpoint config and secret are encrypted at
rest (AES-256-GCM with `<data-dir>/notification.key`); responses never return
secrets, only `has_secret` and decrypted non-secret config. Management requires
`notifications:manage`.

```bash
# Create a signed webhook endpoint
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"slug":"ops-hook","target_type":"webhook","config":{"url":"https://hooks.example/notify","timeout_seconds":15},"secret":"shared-secret"}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a/webhooks

# Create an email endpoint (SMTP transport config; password via secret)
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"slug":"mailer","target_type":"email","config":{"host":"smtp.example","port":587,"from":"pdm@example","username":"pdm","use_tls":true},"secret":"smtp-password"}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a/webhooks

# List/get/update/delete (update merges config; secret omitted keeps, "" clears)
curl -sS -H "$AUTH" "http://127.0.0.1:8080/api/v1/projects/customer-a/webhooks?limit=50"
curl -sS -X PATCH -H "$AUTH" -H 'Content-Type: application/json' -d '{"enabled":false}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a/webhooks/ops-hook
```

Outbox dispatch queues one webhook delivery per event and enabled webhook
endpoint when at least one rule recipient, **including the event actor**, passes
visibility/RBAC checks; the diff-only payload contains `recipients` as an
always-present JSON list (never `null`, never containing the actor; `[]` when
only the actor may see the event). Email delivery is queued once per visible
non-actor recipient with a non-empty email address, only for enabled endpoints.
Webhook requests
include `X-Parametron-Event`, `X-Parametron-Delivery`, `X-Parametron-Timestamp`,
and HMAC `X-Parametron-Signature: sha256=<hex>` over
`"<timestamp>.<raw-body>"` when a secret is set. Deliveries retry up to 3
attempts with linear backoff `30s * attempt` (cap 5m), then record terminal
failure audit; audit/log/errors contain no secret/config/URL values or email
addresses. Webhook/email transports are injectable for tests
(`SetNotificationWebhookTransport`, `SetNotificationEmailTransport`) so default
tests use fakes/httptest without external network or SMTP.

### Server-Wide Admin Webhooks

Instance admins configure global webhooks with
`GET/POST /api/v1/admin/webhooks`, `PATCH/DELETE /api/v1/admin/webhooks/{id}`,
and `POST /api/v1/admin/webhooks/{id}/test`. Events are fixed to `pr.opened`,
`pr.merged`, `issue.opened`, `job.failed`; they come from every project (private
included), do not depend on `.parametron` notification rules, and `.parametron`
itself sends nothing. Requests use the same headers, HMAC signature, retry and
egress/redirect rules as project webhooks; URL and secret are encrypted and
redacted from answers/audit/logs/errors. See
[Server-Wide Webhooks](server-webhooks.md) and
[ADR 0073](../decisions/0073-server-wide-admin-webhooks.md).

Project webhook deliveries take a fresh time directly before each send for
`X-Parametron-Timestamp` and the signature, and count retry delays from the
answer time; a message queued behind a slow project address does not carry the
pass-start time. Admin job listings include `queued_at`, and admin activity
search also matches detail `username`/`oldUsername`/`changedUsername` and
`runner.*` detail `name` (no other details). See
[Admin Jobs and Activity](admin-jobs-activity.md) and [Tasks](tasks.md).

### In-App Notifications, Outbox, and Live Stream

Compiled `notifications/rules.yaml` routes fine-grained events to users/teams
and dynamic PR roles (`role: pr_author` resolves to the PR author; `role:
reviewers` resolves to configured approval-team members plus users who
reviewed the PR) through a durable outbox with debounce/coalescing, diff-only
payloads, and visibility/RBAC filtering at dispatch. The event actor is always
excluded from in-app notifications and email during recipient resolution so
nobody is notified about their own action; webhooks follow the channel rule
above (ADR 0058). PR events include `pr.opened`, `pr.review_requested` (ask
again),
`pr.changes_requested`, `pr.approved`, and `pr.merged`; invalid recipient roles
fail policy validation (`invalid_value` at `recipients[j].role`).

```bash
# List own notifications (newest first; filters read state, event_type, project_id)
curl -sS -H "$AUTH" \
  "http://127.0.0.1:8080/api/v1/notifications?read=false&limit=50"

# Mark notifications read
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"ids":[1,2]}' http://127.0.0.1:8080/api/v1/notifications/read
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' -d '{"all":true}' \
  http://127.0.0.1:8080/api/v1/notifications/read

# Live stream (Server-Sent Events: `event: notification` frames with JSON data)
curl -sS -N -H "$AUTH" http://127.0.0.1:8080/api/v1/notifications/stream
```

The server dispatches due outbox rows every 5 s. Repeated events by the same
actor/target/rule/event within the rule debounce window (default 45 s, rule
`debounce_seconds` override) coalesce into one summary with `coalesced_count`;
dedup keys include `repo_id` so the same target number in different repos of a
project stays separate, and migration 0022 rewrites legacy pending keys from
their payload repo_id without dropping them. Per-row failures retry up to 3 times then transition to `failed` with
`notification.failed` audit; successful dispatch records
`notification.dispatched`. Summary payloads are diff-only (lengths, counts,
changed field maps, paths) and never contain full issue bodies. Recipients are
re-checked at dispatch and list time: hidden `in-revision` repositories and
unauthorized users/outsiders receive no notifications. `GET` default order is
newest-first (`id DESC`) with `limit`/`offset` pagination; SSE handshake emits
`: connected` and streams only notifications dispatched after subscription.

### Repository Metadata and Workflow Engine

Repository metadata is validated against compiled `metadata/repo.yaml` and
evaluated through compiled `workflows/repo-lifecycle.yaml` rules (guards and
actions) on `PATCH /api/v1/repos/{repo}/metadata`; `GET` returns effective
values (defaults overlaid by stored values).

```bash
# Set metadata / request a manual status transition
curl -sS -X PATCH -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"status":"in-review","priority":"high"}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/metadata

# Read effective metadata
curl -sS -H "$AUTH" http://127.0.0.1:8080/api/v1/repos/$REPO/metadata
```

Rules evaluate in declared order; conditions are checked against evolving
working metadata. Guard failures return `409 workflow_guard_failed` with
`workflow`, `event`, `rule`, `guard`, `failedGuards`, and details; unmatched
status transitions return `409 workflow_transition_not_allowed`; invalid fields
return `400 invalid_repo_metadata` diagnostics. Guards are `locks_empty`,
`ci_passed` (latest PR/repo job passed), `metadata_required`,
`blocking-issues-closed`, and `sub-issues-completed`. Actions are
`set-repo-metadata`, `set-repo-readonly`, `hide-repo-from-teams`,
`set-work-item-field`, and `assign-reviewer` (first team member by user id).
`ci_passed` is opt-in; the default repository workflow template does not
require it, so runnerless projects can transition without a job. Compiled
policies without an `approval` section use the read-only compatibility fallback
(`needed: 1`, `ask_again: true`, reason `approval_policy_defaulted`; owner plus
`managers` reviewers when that team exists, otherwise owners only). Invalid
compiled approval policy data fails resolution instead of being treated as zero
approvals. PR authors cannot approve their own PR (`self_review_not_allowed`,
HTTP 400); `.parametron` approvals must target the current source head and a
sole active policy admin may use their own current-head approval with an
audited `solePolicyAdminException` (active policy admins are the owner when
project_owner grants `policy:admin`, plus members of teams whose role grants
`policy:admin`, deduplicated and excluding disabled/instance-admin-only users;
the count is recomputed at merge time). Normal-repository release enforces the
effective approval policy at merge time after branch locks: distinct eligible
reviewers with current `repo:approve` and owner/team membership, `ask_again`
current-head rules, and exclusion of the source branch's latest PDM check-in
actor (for `.parametron` too; the sole policy-admin exception still applies and
is audited); `needed: 0` skips approval blocking and last check-in exclusion.
Failures return structured `approval_required` details. Direct check-in to a
normal repository's default branch is rejected with
`default_branch_checkin_blocked` (HTTP 409) after the per-branch lock when the
effective approval policy requires `needed >= 1` (including legacy fallback);
empty-repo first check-ins, non-default branches, and `needed: 0` remain
allowed, and completed idempotency-key replays return the original result. After branch
locks, valid unresolved `changes_requested` reviews block release with
`changes_requested_blocked` (reviewer/commit blocker details) on normal and
`.parametron` PRs even with `needed: 0` or sufficient approvals; a same-reviewer
later approval resolves it, comments never clear it, author/disabled/no-permission
requesters are ignored, and the sole policy-admin exception does not bypass it.
Default repository completion (`done` + read-only) is bound to the `pr.merged`
repo workflow event and evaluated only for default-branch target merges after
locks (guards checked before ref mutation, metadata committed after successful
merge; guard failure leaves main/PR/repo state unchanged; non-default merges do
not complete the repo); approved unmerged PRs stay writable and accept source
check-ins, while legacy compiled policies explicitly bound to `pr.approved`
keep evaluating on approval until migrated via #87. Normal-repository PR release
requires current `repo:checkin` (`.parametron` keeps `repo:approve` +
`policy:admin`), and read-only lifecycle states still deny merge. The default
repo-lifecycle template also includes `resubmit-for-review`
(`in-revision -> in-review`, guard `locks_empty`) so repeated revisions reach
`done` again and restore product-team visibility; legacy projects need the #87
config migration. PR authors can call `POST
/api/v1/repos/{repo}/pull-requests/{number}/request-review` under the
source-branch lock after a new commit (requires `work-items:write`; archived
repos rejected) to dismiss only old-commit
`changes_requested` blockers (current-head blockers remain; `new_commit_required`
when no older blocker exists); repeated calls for the same head without a newer
dismissable or current-head request return the existing marker without a new
row/audit, while a new head, new dismissable request, or new current-head
`changes_requested` after the marker creates a new marker or returns
`new_commit_required`; historical review rows are preserved, old rows
are tracked in migration 0020 request/dismissal tables, approval counting and
`ask_again` are unchanged, and `.parametron` requesters without current
`policy:admin` no longer block. Legacy compiled-policy migration and recovery of
a repository stuck at `done` read-only after approval are documented in
[Legacy Policy Migration Guide](legacy-policy-migration.md); migration is always
performed through a `.parametron` config PR with no silent rewrite. Open PR
detail responses include PDM-computed `mergeability` blockers from the same
shared evaluator used by release (fixed order: repository/project archived
with source, read-only, forbidden, branch missing/in-use, changes requested,
approval, every failed workflow rule with rule/guard and `locks_empty`
active-lock ownerUsername context, resolvable merge conflict);
closed/released PRs omit mergeability, lists never compute it, reads write
nothing, and release re-evaluates everything under branch locks. Releases
write a durable `merge_intents` row before updating the target ref; `RunRecovery`
finishes or cancels interrupted merges under the same source/target branch
locks, preserves the original actor/time/sole-admin metadata, protects merged
objects in orphan cleanup, and blocks new merges, source-branch check-ins, and
branch deletion with `merge_in_progress` while pending. Checkout accepts
`create_branch`/`start_point` to create the named branch under `repo:checkout`
(without `repo:write`); locks are acquired first and branch creation/failures
roll back atomically, with the same pending-merge name guard under the branch
lock. Checkout and checkout-append responses include `lock_expires_at` (exact
stored group expiry or null when no lease applies); append is scope-aware
(file groups add only requested paths, dependency groups expand the graph),
preserves the group expiry, rejects expired/released groups, and keeps
conflicts atomic/partial as specified. Append expiry is derived inside the
append transaction from current group rows so heartbeat extensions are never
reverted. Check-in accepts optional bounded `message` (normalized CRLF/UTF-8,
reserved `Parametron-Intent:` lines rejected) included in request hash/commit
message while empty/whitespace keeps legacy hash/message; recovery still finds
the trailer at the final line. Events include
`repo.first_checkin`, `manual.transition`, `pr.approved`,
`issue.opened`, `issue.field_changed`, `issue.sub_issues_completed`,
`pr.opened`, `pr.review_submitted`, `pr.ci_completed`, and `pr.merged`; PR
release is blocked by open blocking issues or sub-issues via compiled guards;
PR open assigns the reviewer and sets `card_status`, review submission advances
`card_status`, and field changes trigger automation with `source: workflow`
domain events. Audit evidence is recorded as `workflow.rule_applied` and
`workflow.guard_failed` plus standard `repo.metadata_changed`/`*.field_changed`
events.

### Pull Requests, Reviews, Hybrid Release, and Config Gating

Open PRs from a source branch into a target branch, review with `repo:approve`
(`policy:admin` + approved review on `.parametron`), and release with hybrid
merge:

```bash
# Open a PR
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"title":"Feature","source_branch":"feature","target_branch":"main"}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/pull-requests

# Review (approved | changes_requested | commented)
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"status":"approved"}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/pull-requests/1/reviews

# Release (resolution source|target required only when conflicts are reported)
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' -d '{}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/pull-requests/1/release
```

Text/DSL/YAML files merge with real three-way Git merge; binary content is
copied from the source side when unconflicted. Binary inspection/copies stream
without full-file memory; only a real three-way text merge reads the three text
versions fully (ADR 0062). Divergent changes return `409
merge_conflict` with deterministic path/kind/reason entries; resolve with
`{"resolution":"source"}` or `{"resolution":"target"}` (never silent). Release
fast-forwards when possible or creates a two-parent merge commit with target
ref CAS, marks the PR `released`, deletes the source branch, and audits
`pr.merged` metadata. `pr.opened`, `pr.review_submitted`, `pr.approved`, and
`pr.merged` events are recorded.

`.parametron` config repos reject direct default-branch check-in after
bootstrap (`409 config_repo_pr_required`); PRs must target the default branch,
reviews require policy:admin, and release requires an approved review. On
release the policy compiler validates/recompiles synchronously; invalid or
protection-rejected policies keep the last working policy active with
`degradedPolicy` and `policy_compile_failed` audit.

### Work Items: Issues, Typed Fields, Relations, and Comments

Repository-scoped Issues live under `/api/v1/repos/{repo}/work-items` and are
validated against compiled `metadata/issues-pr.yaml` (issue types, typed fields
and defaults, labels; `work-items:read`/`work-items:write` plus project-scope
`user`/compiled `team` field reference checks).

```bash
# Create an Issue with typed fields, labels, and checklist body
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"issue_type":"design-change","title":"Tolerance issue","body":"- [ ] inspect","labels":["bug"],"fields":{"priority":"high","assignee":"alice","owner_team":"mechanical"}}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/work-items

# Patch fields/title/body/labels, close/reopen
curl -sS -X PATCH -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"title":"Updated","body":"- [x] inspect","fields":{"priority":"low","needs_review":null}}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/work-items/1
curl -sS -X POST -H "$AUTH" http://127.0.0.1:8080/api/v1/repos/$REPO/work-items/1/close

# Comments, relations, linked paths
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' -d '{"body":"note"}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/work-items/1/comments
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' -d '{"relation_type":"sub_issue","target_number":2}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/work-items/1/relations
curl -sS -X PUT -H "$AUTH" -H 'Content-Type: application/json' -d '{"paths":["parts/a.FCStd"]}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/work-items/1/linked-paths
```

Field validation failures return `400 invalid_work_item_fields` with structured
`diagnostics` (`field`, `code`, `message`). Issue numbering is deterministic per
repository and list order is ascending number. Mutations emit durable
audit/domain events (`issue.opened`, `issue.title_changed`,
`issue.body_edited`, `issue.checklist_toggled`, `issue.field_changed`,
`issue.closed`, `issue.reopened`, plus comment/relation/linked-path events) for
later workflow and notification consumers. Relations (`sub_issue`, `blocks`) are
directed acyclic edges; self/duplicate/cycle attempts return deterministic
errors.

### Dependency Graph, Dependency Locks, and Lock Policy

Cache a repository reference graph for a commit and use it for server-side
dependency locking:

```bash
# Ingest graph edges (source: local_checkin or runner_engine)
curl -sS -X PUT -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"commit_sha":"<40-hex>","source":"local_checkin","edges":[{"path":"assemblies/top.FCStd","depends_on":["parts/a.FCStd","library/bolt.FCStd"]}]}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/dependency-graph

# Dependency-scope checkout (adds transitive child locks; exclude_paths stay read-only)
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"scope":"dependencies","paths":["assemblies/top.FCStd"]}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/checkout

# Repo-scope checkout (entire repository; paths may be omitted)
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"scope":"repo"}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/checkout

# Server-resolved append into the existing lock group
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"lock_group_id":"<group>","paths":["parts/new.FCStd"]}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/checkout/append
```

`scope: "repo"` locks the whole repository (stored as one wildcard lock row),
covers paths not yet present, blocks other users' file/dependencies/repo lock
acquisitions with `lock_conflict`, and does not block read access. A successful
check-in or explicit release clears the repo lock group.

`GET /api/v1/projects/{project}/teams` lists compiled team slugs/names in
deterministic order with safe fields. `GET /api/v1/projects/{project}/settings/approval`
returns the resolved `EffectiveApprovalPolicy` (`team`, `needed`,
`ask_again`, `defaulted`, `reason`). `PUT /api/v1/projects/{project}/settings/approval`
validates `team`/`needed` (0..3)/`ask_again` through the policy compiler and
opens or updates an `approval-settings` pull request in the `.parametron` config
repository instead of changing the default branch directly; it returns the PR
number/branch summary and requires policy:admin/owner authorization.

`GET /api/v1/repos/{repo}/pull-requests/{number}/diff` returns base-relative
changed files and text/binary-aware diffs at the merge-base of live target and
source heads, with optional exact `path`, `limit`, and `offset`; binary CAD
files return safe summaries only.

`GET /api/v1/repos/{repo}/locks` lists active (non-expired) repository locks in
deterministic path/id order with safe fields (id, lock_group_id, scope, path
when applicable, holder id/username, created_at, expires_at); tokens and emails
are never returned. See
[ADR 0051](../decisions/0051-active-repository-locks-listing.md).

Compiled `.parametron/policies/lock.yaml` supplies `lease_hours` (`null` or
positive hours), heartbeat interval, `exclude_paths` (globs with `**`), and
`force_unlock`/`transfer` permission atoms. Use `partial: true` to lock the
available subset and inspect `conflicts` (sorted by path) while unavailable
paths stay read-only. `POST /api/v1/repos/{repo}/locks/heartbeat` extends the
actor's active leases; `POST /api/v1/repos/{repo}/locks/{id}/transfer` moves one
lock to a validated user with the transfer permission; `DELETE
/api/v1/repos/{repo}/locks/{group}` releases own locks or force-unlocks another
owner's group when the actor holds the policy force-unlock permission (audited
as `repo.lock_released` vs `repo.lock_force_unlocked`). Expired locks reclaimed
during acquisition or recovery emit `repo.lock_expired`.

### Branches and Branch-Aware Flows

Repositories expose branch refs through
`GET/POST /api/v1/repos/{repo}/branches` and
`GET/DELETE /api/v1/repos/{repo}/branches/{name}`. The default branch is always
listed (even when unborn) and cannot be deleted; non-default branch deletion
uses ref CAS and is blocked while a prepared check-in intent targets the branch.

```bash
# Create a branch from the default branch head or a commit/branch start point
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"name":"feature/x","start_point":"main"}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/branches

# Checkout/checkin on a branch (omit branch for the default branch)
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"branch":"feature/x","paths":["docs/a.txt"]}' \
  http://127.0.0.1:8080/api/v1/repos/$REPO/checkout
```

Check-in request hashes and intents include the branch; locks remain
repository-global across branches, so the same path locked on one branch
conflicts with another branch. `POST /api/v1/repos/{repo}/jobs` accepts
optional `branch` and resolves that branch head when `commit_sha` is omitted;
Runner execution stays commit-addressed.

### RBAC, Team Membership, and Workflow Narrowing

Authorization uses the compiled `.parametron` RBAC policy. The fixed bootstrap
token maps to the instance-admin bootstrap identity and keeps full access.
Additional non-bootstrap actors are resolved through the handler's pluggable
`TokenAuthenticator` boundary (password login/sessions remain out of scope).

Team membership APIs (project members can read; `policy:admin` required to
assign):

```bash
# Bulk replace team members by user ids and/or usernames
curl -sS -X PUT -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"usernames":["alice","bob"]}' \
  http://127.0.0.1:8080/api/v1/projects/$PROJECT/teams/mechanical/members

# Read concrete team assignments
curl -sS -H "$AUTH" \
  http://127.0.0.1:8080/api/v1/projects/$PROJECT/teams/mechanical/members
```

Effective permissions are the RBAC ceiling (project owner `project_owner` role
or team role permissions) intersected with workflow-state narrowing from the
compiled repository lifecycle policy. The default template hides `in-revision`
repositories from `product-team` and makes `done` repositories read-only
(`set-repo-readonly` action). Repository state values live in
`repo_metadata_values` (field `status`); metadata transitions and workflow
guards arrive with the workflow engine task. Forbidden actions return
deterministic `403 forbidden`; hidden repositories are omitted from lists.
Validation and compilation reject config changes with `orphaned_binding` or
`self_lockout` diagnostics, keeping the last working compiled policy active.

### Project `.parametron` Configuration and Policy Validation

Creating a project bootstraps a reserved `.parametron` repository containing
the default policy template tree (`rbac/`, `metadata/`, `workflows/`,
`notifications/`, `policies/lock.yaml`, `templates/`). The template is
committed through the normal object-storage/bare-Git/checkout/check-in flow and
compiled into `compiled_policies`; project responses expose `configRepoId` and
`degradedPolicy`.

Validate a candidate config snapshot without persisting anything:

```bash
curl -sS -X POST -H "$AUTH" -H 'Content-Type: application/json' \
  -d '{"files":{"rbac/teams.yaml":"...","rbac/roles.yaml":"...", "...": "..."}}' \
  http://127.0.0.1:8080/api/v1/projects/$PROJECT/policy/validate
```

Send `{}` to validate the current `.parametron` head. The response contains
`{"valid": bool, "diagnostics": [{code, file, path, message}]}` with
deterministic ordering. `workflows/repo-lifecycle.yaml` may declare an optional
`approval` section (`team`, `needed` 0–3, `ask_again`); the default template
includes `team: managers`, `needed: 1`, `ask_again: true`. Invalid committed
config changes keep the last working compiled policy active, set
`degradedPolicy=true`, and record a `policy_compile_failed` audit event with
structured diagnostics; a later valid config check-in clears the degraded state
and records `policy_compiled`.

### Hello CAD End-to-End Proof

The Phase 1 exit proof runs the full flow with the committed
`testdata/hello-cad` fixture, a real Engine CLI, and the controlled external CAD
runtime:

```bash
nix develop --command go test ./internal/pdm/e2e -run TestHelloCADEndToEnd -v
```

It requires the Engine CLI via `PARAMETRON_ENGINE_BIN`, `PARAMETRON_ENGINE_REPO`,
or a sibling `../parametron-engine` checkout. Real FreeCAD coverage is opt-in
with `PARAMETRON_HELLO_CAD_REAL_FREECAD=1` and a
`PARAMETRON_FREECAD_RUNTIME` wrapper. See
[Hello CAD End-to-End Proof](hello-cad-e2e.md) for the scripted flow,
assertions, and non-claims.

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
