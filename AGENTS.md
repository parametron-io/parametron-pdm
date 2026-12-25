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
validation, job scheduling, job-scoped tokens, and runner coordination. The
Runner worker service is delivered in this repository during the initial
phases.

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

## Hard storage and consistency rules

- **SQLite first:** SQLite (pure-Go `modernc.org/sqlite`) with embedded SQL
  migrations is the Phase 1 persistence layer. Keep SQL behind repository
  packages so a PostgreSQL deployment can be added later without rewriting
  domain logic. Do not add a second database driver casually.
- **Bare Git on local disk:** bare `.git` repositories live on local disk under
  the PDM data directory. Never place bare Git repositories in object storage.
- **Object storage is immutable:** large CAD binaries and artifacts are
  content-addressed by SHA-256 and never mutated in place. Implement storage
  behind an `ObjectStorage` interface with a local adapter first; add
  S3/MinIO without changing API contracts.
- **Locks live in the database:** lock records are global across the repository
  (no `branch` column) and stored in `file_locks`, never in Git.
- **Check-in is write-ahead:** follow Prepare (DB) -> Git commit -> Finalize
  (DB) -> Recovery; `checkin_intents` is the source of truth for recovery and
  idempotency. Never silently overwrite a stale base; return `409 Conflict`.
- **Append-only audit:** `audit_events` rejects UPDATE and DELETE at the
  database layer. Never bypass the triggers or add mutation paths.
- **Serialized branch updates:** protect `(repo_id, branch)` commit updates
  with an in-process mutex plus `git update-ref <ref> <new> <expected>` CAS;
  retry derivation only when lock sets are disjoint.
- **Studio is not a dependency resolver:** `checkout --append` requests are
  resolved by PDM from the stored repository dependency graph; Studio only
  reports paths or asks PDM for additional locks.
- **Config repository ownership:** `.parametron` is a reserved per-project
  repository bootstrapped on project creation. Policy schemas, diagnostics,
  canonical compilation, and degraded fallback are PDM-owned
  (`internal/pdm/policy`); consumers read `compiled_policies`, never re-parse
  YAML. Client repository creation cannot claim the `.parametron` slug.
- **RBAC boundary:** Authorization is evaluated in the service layer from
  `compiled_policies`: effective permission = RBAC ceiling (owner/team roles)
  ∩ workflow-state narrowing (hidden teams/read-only states from compiled
  repository lifecycle rules). Instance admins retain full access; non-admin
  authorization must never bypass the compiled policy. Compile protections must
  reject orphaned bindings and self-lockout with stable diagnostics while
  keeping the last working policy active.
- **Branch boundary:** Branch refs live only in bare Git and are validated with
  deterministic git-safe names. The default branch is protected from deletion;
  non-default deletion uses ref CAS and refuses branches with prepared check-in
  intents. Locks stay repository-global across branches. Check-in request
  hashes, intents, recovery, and audit metadata include the branch; config
  policy only recompiles for default-branch commits until PR release gating.
- **Lock policy boundary:** Dependency expansion always comes from the cached
  `repo_dependency_graph` with a visited set and compiled `exclude_paths`;
  clients never compute dependencies themselves. Lock leases, heartbeat,
  transfer, and force-unlock authority come from compiled `policies/lock.yaml`
  permission atoms; expiry, transfer, and force-unlock append audit events
  (`repo.lock_expired`, `repo.lock_transferred`, `repo.lock_force_unlocked`).
- **WorkItem boundary:** Issues are validated against compiled
  `metadata/issues-pr.yaml` (issue type, allowed typed fields, defaults,
  required checks, labels), with WorkItem read/write permission atoms plus
  project-scope user/team reference checks. Relations (`sub_issue`, `blocks`)
  must be acyclic and same-repo; numbering is deterministic per repo; every
  mutation emits durable `issue.*` audit/domain events in the same transaction
  for downstream workflow/notification tasks.
- **Pull Request boundary:** PRs are WorkItems with live source-branch head
  tracking; reviews require `repo:approve` and emit `pr.review_submitted`/
  `pr.approved`; releases use hybrid three-way text merge + binary content
  copy, return `409 merge_conflict` with explicit source|target resolution,
  update target via CAS, delete the source branch, mark `released`, and emit
  `pr.merged`. `.parametron` direct default-branch check-in is rejected
  (`config_repo_pr_required`); config PRs require policy:admin review/approval
  on release and recompile with degraded fallback/audit on invalid policy or
  protection diagnostics.
- **Workflow boundary:** compiled repo-lifecycle and issues-pr rules evaluate
  in declared order against evolving working metadata/fields; guard failures
  return `409 workflow_guard_failed` with workflow/event/rule/guard context,
  invalid metadata returns `400 invalid_repo_metadata`, and unmatched status
  transitions return `409 workflow_transition_not_allowed`. Actions set repo
  metadata/read-only/visibility narrowing, set Issue/PR typed fields, and
  assign reviewers; workflow updates emit `workflow.rule_applied`/
  `workflow.guard_failed` plus standard domain events (`*.field_changed` with
  `source:"workflow"`, `*.reviewer_assigned`). Workflow evaluation must never
  widen RBAC or visibility ceilings; PR events re-check config repo policy admin
  permissions.
- **Non-blocking compile failure:** Once a config commit is finalized, policy
  compilation failure must not lose the commit or the last working compiled
  policy: set `degradedPolicy`, keep the previous snapshot, and record
  `policy_compile_failed` with structured diagnostics.
- **Runner protocol boundary:** Runners authenticate with the configured runner
  token and never receive bootstrap credentials or direct bare-Git access.
  Job-scoped tokens are short-lived and hashed at rest; Engine receives no PDM
  credentials or job state.

## Determinism

Canonical ordering and serialization are product properties. Keep audit event
ordering, lock-group ordering, JSON payload serialization, presigned URL
parameter ordering, and job/runner assignment deterministic where defined.
Avoid dependence on map iteration order or filesystem discovery order.

## Language policy

All code, comments, documentation, commit messages, issue bodies, and pull
request text in this repository are written in English.

## Local environment and verification

The repository provides `flake.nix` with a devShell containing Go, Python, and
Git. Run Go commands through the devShell:

```bash
nix develop --command go test ./...
nix develop --command go vet ./...
```

Run the narrowest relevant package tests while iterating, then the full suite
before closure. The Hello CAD end-to-end test additionally requires the Engine
CLI (`PARAMETRON_ENGINE_BIN`, `PARAMETRON_ENGINE_REPO`, or a sibling
`../parametron-engine` checkout); CI checks out and builds it explicitly.

## Documentation and decisions

- Public product-level architecture and contracts live in `parametron-docs`.
- Repository-local development procedure, layout, and testing rules live under
  `docs/development/`.
- Architecture and implementation decisions that are local to this repository
  are recorded as ADRs in `docs/decisions/`.
- Start from [docs/development/docs-map.md](docs/development/docs-map.md).

Do not create completion reports, planning scratch files, or temporary logs in
the repository. Keep changes narrow and review the complete diff before
finishing.
