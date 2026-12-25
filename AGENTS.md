# Parametron PDM Agent Guide

Cross-repository boundaries, commit messages, phase definitions, and workflow
rules are owned by the `parametron-ecosystem` skill and the canonical
[parametron-docs](https://github.com/parametron-io/parametron-docs) repository.
Read them before cross-repository work. This file covers only
repository-local `parametron-pdm` rules.

## Repository scope

`parametron-pdm` owns the product-level orchestrator and single product-facing
HTTP API: projects and repositories, server-side bare Git, content-addressed
object storage with presigned URLs, global online checkout/locking policy,
durable engineering data, append-only audit events, declarative policy
validation and enforcement, job scheduling, job-scoped tokens, and runner
coordination. The Runner worker service is delivered in this repository during
the initial phases.

PDM does not own Engine validation, planning, engineering verification, CAD
adapter contracts, normalized record semantics, or CAD-native operations. PDM
persists and organizes accepted Engine outputs without reinterpreting raw
native evidence or duplicating Engine normalization and verification rules.

The canonical design manifest is maintained in `parametron-docs`:
[docs/pdm/manifest.md](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md).
The durable ownership boundary is defined by the
[System Overview](https://github.com/parametron-io/parametron-docs/blob/main/docs/architecture/system-overview.md)
and
[Repository Boundaries](https://github.com/parametron-io/parametron-docs/blob/main/docs/architecture/repo-boundaries.md).
Do not duplicate those documents here; link to them instead.

Before changing behavior, inspect the relevant source, tests, and permanent
documentation. Do not describe unsupported behavior as implemented.

## Repository boundaries

Keep PDM on the product-facing orchestration side of the execution flow:

```text
Studio -> PDM
            |
            v
         Runner -> Engine (one-shot CLI) -> CAD adapter
            ^
            |
      job-scoped outputs
```

Ownership rules:

* PDM owns the single product-facing HTTP API, durable orchestration state,
  server-side bare Git, object storage, global locks, audit, policy/RBAC/
  workflow/notification enforcement, and job/runner coordination.
* PDM does not invoke Engine directly; Runner collects job-scoped Engine CLI
  outputs and reports completion through the PDM runner protocol.
* Runner never receives bootstrap credentials or direct bare-Git access;
  job-scoped tokens are short-lived and hashed at rest; Engine receives no PDM
  credentials or job state.
* PDM persists and indexes accepted Engine outputs without re-normalizing,
  re-verifying, or inspecting CAD; raw evidence and normalized records remain
  distinct.
* Keep SQL and Git plumbing behind repository packages; do not leak storage
  mechanics into handlers or introduce a second database driver casually.

Canonical descriptions of this boundary live in
[parametron-docs](https://github.com/parametron-io/parametron-docs/blob/main/docs/architecture/repo-boundaries.md),
including the
[PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
and
[Engine Record-Package Ingestion Boundary](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/record-package-ingestion.md).

Repository-local implementation invariants for storage, locks, check-in,
policy/RBAC, branches, WorkItems/PRs, workflow, notifications, and runner
protocol live in
[PDM Repository Architecture and Invariants](docs/development/architecture.md)
and the linked ADRs. Read that page before changing subsystem behavior instead
of relying on this file as a contract manual.

## Local environment and verification

The repository provides `flake.nix` with a devShell containing Go, Python, and
Git. When a `flake.nix` / Nix devShell is available in the local environment,
run tests and builds inside it for determinism:

```bash
nix develop --command go test ./...
nix develop --command go vet ./...
```

The underlying project-native commands remain the canonical verification
interface:

```bash
go test ./...
go vet ./...
```

Run the narrowest relevant package tests while iterating, then the full suite
before closure when the change can affect shared behavior. The Hello CAD
end-to-end test additionally requires the Engine CLI resolved via
`PARAMETRON_ENGINE_BIN`, `PARAMETRON_ENGINE_REPO`, or a sibling
`../parametron-engine` checkout; CI checks out and builds it explicitly. Do not
bundle or silently fake the sibling binary.

Default tests must not require network access or real FreeCAD availability unless
a task explicitly changes that policy; real FreeCAD coverage remains opt-in.
Failure behavior is part of the contract: invalid inputs should fail
deterministically, at the correct ownership boundary, with stable classification
where the repository defines one. Never claim determinism without repeatable
evidence.

See [testing strategy](docs/development/testing-strategy.md) for test layers and
verification commands, and
[local development](docs/development/local-development.md) for environment
setup and storage layout.

## Determinism

Determinism is a core PDM property.

When changing identities, manifests, records, packages, cache keys,
normalization, workflow evaluation, or notification ordering behavior:

* inspect canonical ordering and serialization rules
* preserve deterministic serialization where defined
* consider repeated equivalent runs
* verify stable identity surfaces
* avoid dependence on map iteration order, filesystem discovery order, or other
  incidental runtime ordering

Raw runtime evidence may intentionally preserve operational timestamps, paths,
or other run-specific material. Do not confuse raw-evidence byte equality with
PDM-owned normalized determinism.

## Naming

Use explicit, descriptive names and established Parametron terminology. Prefer
clarity over brevity. Do not introduce synonyms when a canonical term already
exists.

* `validation` means syntax, semantic, schema, or contract checking
* `observation` means runtime state returned as evidence
* `verification` means Engine-owned expected-versus-observed decisions; PDM does
  not re-verify accepted Engine results
* `raw evidence` means preserved runtime or operational evidence that has not
  become an Engine-normalized record
* `record` means an Engine-owned normalized representation that PDM may
  durably store, index, and query
* `work item` means the repository-scoped Issue/PR core; a pull request is a
  work item with branch/merge lifecycle
* `workflow` means compiled repository-lifecycle or Issue/PR rule evaluation;
  do not confuse it with the product development process

Use lowercase hyphenated names for multi-word documentation files. Versioned
JSON contracts should follow established repository naming and schema
conventions; do not invent parallel formats casually.

## Compatibility and legacy surfaces

Do not preserve or expand compatibility behavior merely because tests exist for
it. First determine whether the behavior is part of the current public contract.
Likewise, do not remove an architectural boundary merely because it has few
callers.

When encountering apparently legacy code: identify current callers, inspect
tests and current documentation, determine whether the behavior is contractual,
transitional, or dead, and report ambiguity before deleting or redesigning it.
Do not reintroduce retired execution models, bridges, shims, or embedded Engine
implementations without an explicit task requiring them.

## Documentation

Public product-level architecture and contracts live in `parametron-docs`.
Repository-local development procedure, layout, testing rules, and subsystem
invariants live under `docs/development/`; local architecture and implementation
decisions are recorded as ADRs in `docs/decisions/`.

Start from [docs/development/docs-map.md](docs/development/docs-map.md) to locate
the canonical document for a subsystem before writing new prose. When source,
tests, and documentation disagree, investigate the discrepancy instead of
choosing whichever version is convenient. Do not create completion reports,
planning scratch files, or temporary logs in the repository.

## Agent behavior

Keep changes narrow. Do not modify unrelated files or silently expand scope.
Treat source and tests as authoritative evidence for implemented behavior, and
permanent documentation as the public contract surface. If they disagree,
investigate and report the inconsistency instead of guessing.

Do not infer that unused code is obsolete solely from caller count. Preserve
backward compatibility and versioned contracts when they are current public
contracts unless the task explicitly requires a breaking change. Do not invent
future architecture, product behavior, or roadmap commitments to fill gaps in
the current implementation.

Before finishing: review the complete diff, confirm changed paths match the
requested scope, and run relevant focused validation and broader validation when
warranted.
