# ADR 0016: Engine Record-Package Ingestion Boundary

- Status: Accepted
- Date: 2026-12-25

## Context

Issue #6 defines the bounded ingestion boundary for Engine-produced normalized
record packages. PDM is the durable product authority and first-class read/query
API owner, while Engine owns engineering semantics, normalization, record
identity, verification, and local record-package layout. The canonical
cross-repository boundary is
[PDM Engine Record-Package Ingestion Boundary](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/record-package-ingestion.md).

## Decision

- **Canonical boundary location:** the public boundary is maintained in
  `parametron-docs` (`docs/pdm/record-package-ingestion.md`) and linked from
  the PDM design area, Repository Boundaries, and PDM Design Manifest. This ADR
  records PDM's adoption of that boundary without duplicating its contract
  prose.
- **Ingestion path:** PDM accepts Engine normalized record packages only as
  job-scoped Engine CLI outputs collected and reported by Runner through the
  job-completion boundary. PDM does not call Engine directly and exposes no
  Engine-dependent service invocation path; local record packages remain valid
  standalone outputs.
- **Retained normalized families:** PDM durably retains and indexes the
  registered Engine contract version `1.0` families — execution, artifact
  (plural identity-addressed records), observation (including occurrence
  summaries and bounded engineering fact observations inside the observation
  family), reference, failure, and verification — preserving outcome-scoped
  layout and deterministic ordering. PDM does not invent families, re-normalize
  payloads, re-verify outcomes, reinterpret raw CAD evidence, or inspect CAD
  files.
- **Raw evidence separation:** raw runtime evidence under the Engine allowlist is
  preserved and retrievable as opaque evidence with integrity material, never
  treated as a normalized record or used to manufacture engineering facts.
- **Managed context association:** accepted records are associated with
  project, repository, selected revision, PDM job/runner context, declared
  inputs, preserved Engine provenance, artifact storage references, raw-evidence
  references, and package identity. Engine record identity
  (`sha256-canonical-json-v1`) is preserved; PDM does not derive a second
  canonical record hash.
- **Acceptance and read boundary:** PDM validates package manifests at
  acceptance (version/layout/index/integrity and duplicate/conflict principles),
  treats replayed identical packages idempotently, and exposes deterministic
  read/query through the product-facing API under existing RBAC and visibility
  ceilings. Concrete schema, storage tables, endpoints, and ingestion
  implementation are follow-up work, not part of this decision.

## Consequences

- `parametron-pdm` and `parametron-engine` share one documented ownership
  boundary for record-package ingestion and query without duplicating Engine
  contracts in PDM.
- Current PDM job completion retains the Engine normalized record manifest and
  artifact metadata/objects; per-family durable record ingestion and query APIs
  require a separate implementation task following this boundary.

## Boundaries

This decision does not:

- implement PDM record-family storage, indexing, or query APIs;
- change Engine record-package layout, payload contracts, family registry,
  version, or identity derivation;
- change Runner protocol, scheduling, or Engine CLI invocation;
- define concrete database schema, table layout, or API JSON schemas;
- add external notification/webhook adapters or Studio UI behavior.

## Related architecture

- [PDM Engine Record-Package Ingestion Boundary](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/record-package-ingestion.md)
- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [Engine Record Contracts](https://github.com/parametron-io/parametron-docs/blob/main/docs/engine/reference/record-contracts.md)
- [ADR 0004: Engine CLI Invocation Boundary](0004-engine-cli-invocation.md)
- [ADR 0007: Runner Protocol and Job Lifecycle](0007-runner-protocol-and-job-lifecycle.md)
