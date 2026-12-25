# ADR 0017: Durable Engine Record-Package Ingestion and Query APIs

- Status: Accepted
- Date: 2026-12-26

## Context

Task #31 implements the bounded PDM ingestion boundary from #6 and ADR 0016:
durably accept, store, index, and expose normalized Engine record families and
separated raw evidence with managed PDM context, without re-normalizing,
re-verifying, or inspecting CAD.

## Decision

- **Schema (migration `0011`):**
  - `record_packages`: accepted package identity/context (`project_id`,
    `repo_id`, `commit_sha`, unique `job_id`, `runner_id`, `schema_version`,
    `layout_version`, `package_key`, `manifest_sha256`, exact `manifest_json`,
    `ownership_json`, counts, `created_at`).
  - `normalized_records`: one row per accepted normalized record preserving
    exact `payload_json`, `payload_sha256`, `provenance_json`,
    `identity_algorithm`, `identity_id`, `record_key`, `contract_path`,
    `family`, `outcome_key`, manifest `sequence`, and indexed provenance
    columns (`source_revision_id`, `plan_id`, `plan_hash`,
    `input_kinds_json`, `input_identities_json`, `verification_outcome`,
    `failure_class`, artifact metadata columns) with unique package identity
    and contract path constraints.
  - `normalized_record_inputs` (ordered provenance inputs for filter queries),
    `normalized_record_artifact_links` (artifact records linked to PDM
    `artifacts` rows), `record_package_raw_evidence` (opaque raw evidence
    contract path/outcome/sha256/size metadata), and
    `record_package_artifact_files` (packaged artifact payload references).
- **Runner completion integration:** Engine package outputs are collected by
  the Runner from `parametron-record-package/` (manifest, normalized records,
  raw evidence, packaged artifact payload files), uploaded through existing
  job-scoped presigned object targets, and submitted additively as
  `record_package: {manifest: {contract_path, sha256, size_bytes}, files:
  [...]}` in the job completion payload. Existing completions without
  `record_package` and existing Runner artifact/normalized-record fields remain
  compatible.
- **Deterministic validation (`internal/pdm/recordpkg`):** accepts contract
  version/layout `1.0`; validates manifest schema/package key/records;
  validates the six registered families (`execution`, plural identity-addressed
  `artifact`, `observation` including facts inside `observation.facts[]`,
  `reference`, `failure`, `verification`), family contract paths and
  outcome-scoped paths, raw evidence allowlist paths, artifact payload paths,
  descriptor set equality (no missing/duplicate/unexpected files), object
  size/SHA-256 integrity, payload family/version/recordKey/identity fields
  (`sha256-canonical-json-v1`), duplicate family scopes and record/artifact
  identities. Validation never re-normalizes or re-verifies engineering facts.
  Rejections return `400 record_package_invalid` with deterministic
  `{code, path?, message}` details and record a `record_package.rejected` audit
  event; the job remains running and no package rows are persisted.
- **Atomic acceptance:** package validation happens before job completion;
  `CompleteJob` inserts package rows, indexed records/inputs, raw/artifact
  references, artifact links, and the `record_package.ingested` audit event in
  the same SQLite transaction as job completion/artifacts/token invalidation.
  Accepted package rows keep exact manifest, ownership, payload, and provenance
  bytes; Engine identities/ordering are preserved. Object-store GC references
  include package manifest, record payload, raw evidence, and artifact file
  digests.
- **Query APIs:** deterministic read APIs with package-id/manifest-sequence
  ordering, total/limit/offset pagination (limit 1..200, default 50), and
  filters for `commit_sha`, `job_id`, `package_id`, `family`, `outcome_key`,
  `record_key`, `identity_id`, `contract_path`, `plan_id`, `plan_hash`,
  `source_revision_id`, `input_kind`, `input_identity`,
  `verification_outcome`, `failure_class`:
  - `GET /api/v1/repos/{repo}/records` and
    `GET /api/v1/repos/{repo}/records/{id}`
  - `GET /api/v1/projects/{project}/records` (visible/readable repositories
    only; optional `repo_id`)
  - `GET /api/v1/repos/{repo}/record-packages` and
    `GET /api/v1/repos/{repo}/record-packages/{id}`
  - `GET /api/v1/jobs/{id}/record-package`
  - `GET /api/v1/jobs/{id}` exposes `record_package_id` when ingested.
  All record/package reads require repo/project visibility and read permission
  under the RBAC ceiling and workflow narrowing; hidden `in-revision`
  repositories and outsiders receive forbidden/empty results. Package/record
  responses include artifact links and raw evidence/artifact file metadata with
  presigned download URLs.
- **Raw evidence separation:** raw evidence bytes remain opaque objects; only
  metadata (contract path, outcome scope, sha256, size, download URL) is
  indexed. PDM never converts raw evidence into facts or substitutes it for a
  missing normalized record.

## Consequences

- Real Engine CLI runs through the Runner job path now durably ingest normalized
  families, outcome scopes, raw evidence, and artifact links with preserved
  identity and provenance.
- Deterministic rejection/audit behavior protects the boundary from malformed or
  conflicting packages without losing job state.

## Boundaries

This decision does not:

- change Engine record contracts/layout/identity or CAD adapter behavior;
- implement storage quota enforcement, hard fork, Project Manager views,
  external notification adapters, generic runner executors, or backup/restore
  (other Phase 3 tasks);
- define Studio UI or reinterpret raw evidence.

## Related architecture

- [PDM Engine Record-Package Ingestion Boundary](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/record-package-ingestion.md)
- [ADR 0016: Engine Record-Package Ingestion Boundary](0016-record-package-ingestion-boundary.md)
- [ADR 0007: Runner Protocol and Job Lifecycle](0007-runner-protocol-and-job-lifecycle.md)
- [Engine Record Contracts](https://github.com/parametron-io/parametron-docs/blob/main/docs/engine/reference/record-contracts.md)
