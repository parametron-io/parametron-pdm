# ADR 0026: S3/MinIO-Compatible Object Storage Adapter and Presigned URLs

- Status: Accepted
- Date: 2026-12-26

## Context

Task #48 adds a production object-storage adapter so PDM deployments can use
shared S3/MinIO-compatible object storage while keeping local filesystem
storage as the default. Upload/download/artifact/workspace/backup contracts
must remain unchanged, with deterministic integrity verification, error
mapping, retries/timeouts, and presigned URLs testable without external cloud
accounts.

## Decision

- **Adapter contract:** `internal/pdm/objstore` keeps the `Store` interface
  (`Put/Open/Read/Stat/Delete/List`) and adds `HealthChecker` (`Check(ctx)`)
  plus `URLSigner` (`PresignedURL(method,digest,at)`). `Local` remains the
  default; `S3` implements the same interface over S3-compatible REST APIs
  using Go stdlib HTTP and AWS Signature Version 4 (no AWS SDK dependency).
- **Content-addressed layout:** object keys are `<sha256[:2]>/<sha256>` inside
  the configured bucket, matching local storage's `<aa>/<sha256>` layout under
  `<data-dir>/objects/` for straightforward operator migration. `List` filters
  to that layout, paginates `ListObjectsV2` continuation tokens, rejects
  duplicate/negative sizes, and returns objects sorted deterministically by
  digest.
- **Integrity and errors:** `Put` stages content to a temporary file while
  hashing, rejects `ErrDigestMismatch` before upload, uploads with verified
  SHA-256 payload header, and treats existing content-addressed objects as
  immutable. `Read` verifies the downloaded SHA-256 (`ErrObjectCorrupt`);
  `Stat` requires content length; missing objects map to `ErrObjectNotFound`;
  4xx/access/signature errors map to `ErrBackendFailure`; transport/timeouts/
  429/5xx after retries map to `ErrBackendUnavailable`. Retries reopen the
  staged body safely (default 3 retries, exponential backoff capped at 1s),
  with per-request timeout from config; context cancellation is preserved.
  S3/HTTP error bodies are bounded and secrets/credentials never appear in
  errors, logs, or audit metadata.
- **Presigned URLs:** `objstore.Presigner` (local HMAC) keeps returning
  relative `/api/v1/objects/{sha256}?expires=...&signature=...` URLs, preserving
  existing local PDM upload/download flows. `objstore.S3Presigner` implements
  `URLSigner` and returns direct SigV4 query-string presigned PUT/GET URLs
  (`X-Amz-Algorithm=...`, `X-Amz-Credential`, `X-Amz-Date`,
  `X-Amz-Expires`, `X-Amz-SignedHeaders=host`, optional session token,
  `X-Amz-Signature`) with configured TTL (default 15m, max 7 days).
  `Service` keeps local PDM API-level presign verification for the local
  `/api/v1/objects/{sha256}` endpoints while generating upload/artifact/
  workspace/record download URLs through `URLSigner`; local mode emits the
  identical relative URLs as before, S3 mode emits direct bucket URLs usable by
  Studio/Runner without API shape changes.
- **Configuration:** `object_store` / `--object-store` / `PDM_OBJECT_STORE`
  selects `local` (default) or `s3`. S3 settings: `s3_endpoint`,
  `s3_bucket`, `s3_region` (default `us-east-1`), `s3_access_key_id`,
  `s3_secret_access_key`/`s3_secret_access_key_file` (and `PDM_*` env),
  optional `s3_session_token`/`s3_session_token_file`,
  `s3_path_style` (default true), `s3_use_tls` (default true when endpoint has
  no scheme), `s3_timeout` (default 30s), `s3_retries` (default 3), and
  `s3_presign_ttl` (default 15m, max 7 days). Endpoints accept `http(s)://` or
  `host:port` (scheme derived from `s3_use_tls` when absent); URL
  userinfo/path/query/fragment are rejected. Secret files are regular bounded
  files with single non-empty token validation and direct/file conflict
  rejection per source; secret values are never echoed in config errors or
  startup logs.
- **Startup/readiness:** main builds local or S3 adapter from resolved config;
  local mode creates `<data-dir>/objects`, S3 mode skips the local objects
  directory and readiness calls S3 `Check` (HEAD bucket), reporting `503
  not_ready` without exposing credentials/endpoint details.
- **Backup/restore and GC/quota:** backup/restore already depend on
  `objstore.Store`; backup CLI `create`/`restore` now accept the object-store
  flags (`--object-store`, `--s3-*`, with `PDM_*` env defaults and secret-file
  references) so operators can back up from a local/S3 source into the portable
  backup directory and restore into a local/S3 target. Quota reservations,
  check-in references, artifact checks, and recovery orphan discovery/deletion
  run through `Store` unchanged and are covered with S3 fakes.
- **Tests:** fake `httptest` S3 server verifies SigV4 header and presigned query
  signatures, content-addressed layout, immutability, digest/corruption checks,
  paginated List, retries/timeouts/cancellation/error mapping, path-style and
  virtual-host URL construction, TLS endpoint, presigned PUT/GET direct flows,
  deterministic presigned URLs and method binding; service tests cover S3
  workspace download URLs, upload targets, quota rejection and orphan GC;
  backup tests cover S3 source backup, S3 target restore, and CLI secret-file
  flags; config tests cover precedence, secret references, validation, and
  failure cases.

## Limitations

- Single-node topology remains the only supported server topology. S3 provides
  shared object storage for objects (CAD binaries/artifacts) only; SQLite and
  bare Git repositories remain local to the PDM data directory.
- Single-request PUT with local staging disk; multipart upload for very large
  objects, server-side lifecycle policies, CDN integration, managed KMS, and
  bucket auto-provisioning are out of scope.
- `Open` streams object bytes without re-hashing the stream; `Read`, `Put`, and
  backup/restore verification enforce SHA-256 checks. Failed mid-stream
  transfers rely on client retry.
- PDM `/api/v1/objects/{sha256}` endpoints remain local-mode signed endpoints;
  in S3 mode clients must use the direct presigned URLs returned by PDM (same
  `upload_url`/`download_url` contract).

## Migration

Operator migration procedure between local and remote storage is documented in
[Object Storage Adapter and Local/Remote Migration](../development/object-storage-migration.md).
No automatic background object migration is implemented; backups contain a
portable `objects/<aa>/<sha>` copy and restore can upload into a selected
local/S3 target.

## Related architecture

- [ADR 0002: Bare Git and Object Storage Separation](0002-bare-git-and-object-storage.md)
- [ADR 0023: Hybrid Backup and Restore](0023-hybrid-backup-restore.md)
- [ADR 0025: Production Server Configuration and Observability](0025-production-server-configuration-and-observability.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
