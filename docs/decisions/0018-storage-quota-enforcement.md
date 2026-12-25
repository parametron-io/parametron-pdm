# ADR 0018: Deterministic Project Storage Quota Enforcement

- Status: Accepted
- Date: 2026-12-26

## Context

Task #32 enforces project `storage_quota_bytes` limits deterministically across
PDM storage-writing paths with stable quota errors, concurrency-safe
reservations, authoritative usage reads, and audit evidence so Phase 3 storage
features (hard fork, generic executors, backup/restore) share one quota
boundary.

## Decision

- **Quota semantics:** `projects.storage_quota_bytes` is `NULL` = unlimited,
  `0` = zero allowed bytes, or a positive byte limit. Project creation accepts
  an optional initial quota; `PATCH /api/v1/projects/{project}/storage-quota`
  updates it and `GET` returns authoritative usage.
  `project.quota_updated` audit records old/new limit and current used bytes.
- **Logical project accounting:** usage is the sum of distinct SHA-256 content
  digests referenced by non-config repositories of the project across
  `lfs_objects`, `artifacts`, `record_packages` manifest bytes,
  `normalized_records` payload bytes, `record_package_raw_evidence`, and
  `record_package_artifact_files`. Duplicate references/digests within a
  project count once; cross-project physical storage deduplication policy is
  unchanged. `.parametron` config repositories are exempt so project bootstrap
  and policy changes do not consume user storage quota. Unreferenced object
  files/temporary uploads are not durable usage; active reservations account
  for pending writes.
- **Reservations (migration `0012`):** `storage_quota_reservations`
  (`project_id`, `repo_id`, `sha256`, `size_bytes`, `owner_kind`
  `upload|artifact|checkin|fork|restore`, `owner_key`, `expires_at`,
  `created_at`, unique `(project_id, sha256)` with expiry/project indexes).
  Reservations are short-lived (default 1 hour), are cleaned on quota
  operations and recovery, and stop counting when expired or once the digest
  becomes durable. `used_bytes` and `reserved_bytes` are always derived from
  source tables/active reservations rather than cached counters, so
  failed/expired/GC operations cannot corrupt accounting.
- **Enforcement points:**
  - `POST /api/v1/repos/{repo}/objects` (`CreateUploadTarget`) and
    `POST /api/v1/runner/jobs/{id}/objects`
    (`CreateRunnerArtifactUploadTarget`) reserve the requested digest/size
    (skipped when the project already durably references the digest or an
    active reservation exists) before issuing a presigned target.
  - Check-in reserves new object digests before creating the write-ahead
    intent; failures release the reservation, and `FinalizeCheckin` re-checks
    quota atomically before inserting durable references, then releases
    reservations for the new digests. Rejected check-ins return
    `quota_exceeded` before committing an intent/ref.
  - `CompleteJob` checks quota atomically for artifact rows and all record
    package referenced objects (manifest, record payloads, raw evidence,
    artifact files) before inserting them; rejection rolls back completion so
    the job remains `running` and the job token stays usable. Accepted
    completion releases matching reservations in the same transaction.
  - Shared service/store hooks `ReserveProjectStorageQuota`,
    `CheckProjectStorageQuota`, `ReleaseProjectQuotaReservations`, and
    `GetProjectStorageUsage` are available for hard-fork/restore integration.
- **Stable rejection:** quota violation returns `409 quota_exceeded` (domain
  error code `quota_exceeded`) with deterministic details:
  `project_id`, `repo_id`, `limit_bytes`, `used_bytes`, `reserved_bytes`,
  `requested_bytes`, `additional_bytes`, `projected_bytes`; it records
  `project.quota_rejected` audit with operation/actor/credential context.
- **Read/update API:** `GET/PATCH /api/v1/projects/{project}/storage-quota`
  returns `ProjectStorageUsage` (`project_id`, `storage_quota_bytes`,
  `used_bytes`, `reserved_bytes`, `remaining_bytes`; remaining null when
  unlimited, may be negative after quota shrink). Reads require visible
  project + `repo:read`; updates require visible project + `repo:admin`.
  Project JSON responses expose `storageQuotaBytes`. Shrinking below current
  usage is allowed; existing content remains readable, new distinct content is
  rejected until usage fits.
- **Tests:** upload-target reservation/zero/unlimited/concurrent single-connection
  reservation/expiry/recovery cleanup, checkin finalization/atomic rejection/
  dedup/config-policy exemption/exact boundary/GC stability/shrink behavior,
  runner artifact target/completion plus record-package completion rejection
  and job-token retry, and HTTP API quota create/read/update/validation/RBAC/
  audit coverage.

## Consequences

- Storage quota is enforced consistently at pre-signed capacity reservation,
  check-in finalization, and job/record package completion with deterministic
  quota errors and audit evidence.
- Derived accounting avoids counter drift across failures, retries, expiry, and
  orphan GC.

## Boundaries

This decision does not:

- implement billing/chargeback, cross-project physical storage deduplication
  policy changes, object-storage lifecycle/cloud quotas, HA/multi-instance
  accounting, or Studio UI;
- alter object-store content addressing or retention/GC policy;
- implement hard fork/restore themselves (they consume the shared quota hooks).

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
- [ADR 0011: Dependency Locks and Lock Policy](0011-dependency-locks-and-lock-policy.md)
- [ADR 0017: Record-Package Ingestion and Query](0017-record-package-ingestion-and-query.md)
