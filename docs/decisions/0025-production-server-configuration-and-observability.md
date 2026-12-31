# ADR 0025: Production Server Configuration, Topology, and Observability

- Status: Accepted
- Date: 2026-12-26

## Context

Task #47 hardens the PDM server for production operations: secret loading that
does not depend only on CLI flags, explicit topology limits, HTTP timeouts and
graceful shutdown, CORS/origin policy, rate limiting, request correlation and
structured access logging, readiness/liveness semantics, and bounded
Prometheus-style metrics for HTTP, locks, jobs, notifications/outbox, and
storage/backup health.

## Decision

### Supported deployment topology

The only supported production topology is **single-node** (`deployment_mode:
single-node`). One PDM server process owns one local data directory containing:

- the SQLite database (`<data-dir>/pdm.db`, WAL mode, single writer),
- bare Git repositories (`<data-dir>/git/<repo-id>.git`),
- content-addressed object storage (`<data-dir>/objects/`),
- local key files (`presign.key`, `notification.key`, configurable paths).

Multi-process, active/active, shared-data-directory, network filesystem, or
multi-writer deployments are explicitly unsupported and rejected by
configuration validation. Scaling tests/PPM tiers use one PDM backend per
data directory; backup/restore is the offline maintenance boundary. Run behind
a TLS-terminating reverse proxy when exposed outside a trusted host; protect
`/metrics` at the proxy if it must not be publicly readable.

### Configuration precedence and secret loading

Configuration is resolved in this precedence order: defaults -> optional
YAML/JSON config file (`--config` / `PDM_CONFIG`, strict known fields) ->
environment variables (`PDM_*`) -> explicitly provided CLI flags (flags win).
Supported settings include `addr`, `data_dir`, `deployment_mode`,
`read_header_timeout`, `read_timeout`, `write_timeout`, `idle_timeout`,
`shutdown_timeout`, `max_request_body_bytes`, `rate_limit_per_minute`,
`rate_limit_burst`, `cors_allowed_origins`, `presign_key_file`,
`notification_key_file`, and secret file paths.

Long-lived secrets can be supplied via `--bootstrap-token-file`,
`--runner-token-file`, `PDM_BOOTSTRAP_TOKEN_FILE`, `PDM_RUNNER_TOKEN_FILE`,
or config-file token-file fields; secret files are regular files read with a
size bound and single-token validation, trimmed of surrounding whitespace, and
never echoed in errors. Direct token flags/env/config values remain supported
for compatibility/tests but secret files are recommended. Providing both a
direct token and its token file within the same source is rejected; a
higher-precedence source replaces the lower-precedence token source.
Key files default to `<data-dir>/presign.key` and
`<data-dir>/notification.key`.

### HTTP hardening

- Server-level timeouts come from config: `ReadHeaderTimeout` (default 10s),
  `ReadTimeout` (default 30s), `WriteTimeout` (default 0 to preserve SSE
  streaming; explicitly configurable), `IdleTimeout` (default 120s), and
  graceful `ShutdownTimeout` (default 15s). Shutdown waits for in-flight
  requests; timeout force-closes and returns an explicit shutdown error.
- Request bodies are bounded by `max_request_body_bytes` (default 1 MiB).
  Oversized requests with a known Content-Length return `413
  request_too_large`. `PUT /api/v1/objects/{sha256}` is exempt from
  `max_request_body_bytes` so local storage can accept large CAD files; instead,
  local PUT URLs sign the declared `size_bytes`, the handler requires a
  matching `Content-Length`, and streaming stops immediately if the body does
  not match the signed size (with no object or temporary file left on disk).
- CORS is an explicit exact-origin allowlist (`cors_allowed_origins`), or
  explicit `*`; default is deny for requests carrying an `Origin` header.
  Allowed origins receive `Vary: Origin`, `Access-Control-Allow-Origin`,
  allowed methods (`GET, POST, PUT, PATCH, DELETE, OPTIONS`), allowed headers
  (`Authorization, Content-Type, X-Request-ID`), exposed `X-Request-ID`, and
  preflight `204` handling. Unlisted origins return `403
  cors_origin_not_allowed`.
- Rate limiting is an optional per-client-IP token bucket
  (`rate_limit_per_minute`, default 0 disabled; `rate_limit_burst`, default 60)
  returning `429 rate_limited` with `Retry-After: 60`. `/healthz`, `/readyz`,
  and `/metrics` GETs are exempt. Client identity uses the direct socket peer
  address (no untrusted `X-Forwarded-For` trust).

### Correlation, structured logging, and panic handling

Every request receives a safe `X-Request-ID` (validated incoming value or
generated `req-<24 hex>`), propagated in context and response headers.
Structured `slog` access logs include `request_id`, `method`, matched route
pattern (or `unmatched`), `status`, `duration_ms`, `bytes`, `remote_ip`, and
`user_id` when authenticated. Logs never include query strings, headers,
cookies, request/response bodies, bearer tokens, or password material. A panic
in a handler is recovered, logged with request ID/method/route, and returned as
`500 internal_error`.

### Liveness, readiness, and metrics

- `GET /healthz`: process liveness only, public `200`.
- `GET /readyz`: dependency readiness (default DB ping; main server also
  verifies data/git/objects directories); public, returns `200 ready` or `503
  not_ready` with checks.
- `GET /metrics`: public Prometheus text format 0.0.4 endpoint with bounded
  labels (method/route/status), HTTP in-flight/requests/duration counters,
  `parametron_pdm_storage_database_ready`, project/repository counts, prepared
  check-in intents, active quota reservations, lock active/expired gauges, job
  status gauges, notification outbox/delivery status gauges, and
  `parametron_pdm_backup_last_restore_timestamp_seconds` derived from the last
  `restore.completed` audit event (0 when none). Metrics never include query
  strings, tokens, secrets, user identities, or unbounded paths. Backup health
  remains operator-managed through `/metrics` restore state plus the hybrid
  backup/restore runbook.

### Tests and documentation

Tests cover config defaults/file/env/flag precedence, secret-file loading and
validation errors, topology/limits/CORS validation, middleware request IDs and
structured log redaction, CORS allow/deny/preflight, body limit 413, rate-limit
429 and exemptions, readiness/liveness separation, metrics content and store
count aggregation, server timeout wiring, graceful in-flight drain, and
shutdown-timeout error behavior. OpenAPI and development docs are synchronized.

## Consequences

Production operators get file/env secret loading, explicit single-node limits,
bounded request handling, safe logs/correlation, clear liveness/readiness
signals, and operator metrics. Existing flag-based local commands continue to
work.

## Boundaries

This decision does not add TLS termination, reverse-proxy trust
configuration, distributed rate limiting, multi-instance/HA storage, external
metrics push, alerting rules, or a full production operations runbook beyond
the topology constraints recorded here; those remain deployment/operator
concerns or later Phase 4 tasks.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
- [Local Development](../development/local-development.md)
- [Production Operations Runbook](../development/production-operations-runbook.md)
- [Backup and Restore Runbook](../development/backup-restore-runbook.md)
- [ADR 0024: Production User Authentication](0024-production-user-authentication.md)
