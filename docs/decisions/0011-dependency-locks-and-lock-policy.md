# ADR 0011: Dependency Lock Scope, Reference Graph Cache, and Lock Policy

- Status: Accepted
- Date: 2026-12-25

## Context

Phase 2 task #15 adds dependency-aware locking from a cached reference graph,
server-resolved append locks, declarative lock leases/heartbeat/transfer/
force-unlock policy, and deterministic conflict handling. CAD reference
extraction remains an Engine/FreeCAD responsibility; PDM stores and traverses
reported edges only.

## Decision

- **Reference graph cache:** Migration `0007` adds `repo_dependency_graph`
  (`repo_id`, `commit_sha`, edge JSON, `source` in `local_checkin`/
  `runner_engine`, `updated_at`, primary key `(repo_id, commit_sha)`). Ingestion
  via `PUT /api/v1/repos/{repo}/dependency-graph` requires `repo:write`, a full
  commit SHA that exists in the repository, a valid source, valid repository
  paths, no duplicate parent paths/dependencies, and no self-edges. Edges and
  children are canonicalized sorted. Cycles of length >1 are accepted and
  traversal uses a visited set. `GET` returns the latest graph ordered by
  `updated_at DESC, commit_sha DESC`; missing graph returns
  `dependency_graph_not_found`. Ingestion records
  `repo.dependency_graph_updated`.
- **Dependency lock scope:** `checkout` accepts `scope` `file` (default) or
  `dependencies` (`repo` scope remains out of scope and returns
  `unsupported_lock_scope`). Dependency scope expands requested roots
  transitively through the latest cached graph with deterministic ordering and
  visited-set cycle protection; paths matched by compiled
  `.parametron/policies/lock.yaml` `exclude_paths` (glob with `**` support) are
  never locked and are returned in `excluded_paths` (read-only in `files`).
  Default behavior is all-or-nothing (existing `409 lock_conflict`); `partial:
  true` locks the available subset, returns sorted `conflicts` (path, owner,
  lock group, expiry) and leaves unavailable paths read-only. `lock_group_id`
  is empty when no lock was acquired.
- **Lock policy application:** Compiled lock policy is loaded from
  `compiled_policies` (bootstrap fallback before first compile has no lease;
  normal projects use the default template lease 24 h, heartbeat 15 min,
  excludes `library/**`, force/transfer permission atoms). Checkout assigns
  `expires_at = now + lease_hours` or `NULL` for `lease_hours: null`. Every
  successful check-in extends the actor's active finite leases. Expired locks
  reclaimed on acquisition or by recovery record `repo.lock_expired` audit
  events with previous owner/group/expiry metadata.
- **Heartbeat:** `POST /api/v1/repos/{repo}/locks/heartbeat` extends active
  locks owned by the actor (optionally restricted by `lock_group_id`) to the
  policy lease; requires lock-holding permission (`repo:checkout` or
  `repo:write`, `.parametron` additionally `policy:admin`). Foreign groups are
  forbidden; unknown groups are not found. Unlimited leases clear expiry.
- **Transfer:** `POST /api/v1/repos/{repo}/locks/{id}/transfer` accepts exactly
  one of `user_id` or `username`, requires the compiled lock policy transfer
  permission (default `locks:transfer`; `.parametron` additionally
  `policy:admin`), validates target existence and target lock-holding permission
  (`invalid_transfer_target` for outsiders, read-only/read-only-state targets,
  or same owner), updates ownership, and records `repo.lock_transferred`.
- **Force unlock:** `DELETE /api/v1/repos/{repo}/locks/{group}` releases an
  actor's own group as before (`repo.lock_released`) or, when the actor holds
  the compiled force-unlock permission (default `locks:force_unlock`;
  instance-admin bypass retained), deletes another owner's group and records
  `repo.lock_force_unlocked` with lock group, paths, and previous owner ids.
  Read-only lifecycle states remove force/transfer atoms from effective
  permissions.
- **Server-resolved append:** `POST /api/v1/repos/{repo}/checkout/append`
  extends an existing lock group owned by the actor using existing group paths
  plus requested paths as roots, expands dependencies through the graph with
  excludes honored, supports atomic/partial acquisition, keeps
  `lock_group_id`/branch scope, and audits appended acquisitions. Clients never
  resolve dependencies themselves.

## Consequences

- Dependency-aware checkout and append flows are atomic or deterministically
  partial and honor project lock policy; existing file-scope callers keep their
  default behavior but now receive compiled lease expiry on locks.
- Lock lifecycle (expiry, heartbeat, transfer, force unlock) is permission-
  checked, policy-driven, and fully audited.

## Boundaries and follow-ups

- Graph extraction from CAD artifacts remains Engine/FreeCAD-owned; PDM only
  validates and caches reported edges.
- `repo`-wide lock scope is intentionally out of scope; Studio UI flows and
  automatic graph ingestion from Runner job completion remain later work.
- Lock policy lease/heartbeat timers are evaluated on requests/recovery; there
  is no background expiry daemon beyond the existing recovery pass.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [ADR 0008: Config Repository and Policy Compiler](0008-config-repository-and-policy-compiler.md)
- [ADR 0009: Declarative RBAC](0009-declarative-rbac-and-effective-permissions.md)
- [ADR 0010: Branch Model](0010-branch-model-and-branch-aware-flows.md)
