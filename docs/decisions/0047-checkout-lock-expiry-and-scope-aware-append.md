# ADR 0047: Checkout Lock Expiry and Scope-Aware Lock-Group Append

- Status: Accepted
- Date: 2026-12-28

## Context

Checkout and checkout-append responses did not expose when acquired lock
groups expire. Checkout-append also always applied dependency graph expansion
even for file-scope lock groups, gave appended locks a fresh expiry different
from existing group locks, and could revive expired groups.

## Decision

- `CheckoutResult` includes `lock_expires_at` (nullable, always present): the
  exact expiry timestamp stored on the lock group rows when a positive
  `lease_hours` applies, otherwise `null`. Checkout returns the acquired group
  expiry; checkout-append preserves and returns the group's existing expiry so
  every lock in the group shares one expiry. Heartbeat keeps its existing
  `expires_at` response contract.
- Checkout-append is scope-aware: file-scope groups add only explicitly
  requested paths (no dependency graph expansion and no dependency exclude
  processing); dependencies-scope groups keep the existing union-of-roots
  transitive graph expansion with `exclude_paths`. The store append transaction
  reads the current group rows' expiry inside the transaction and uses it for
  new locks and the response, preserving a concurrent heartbeat extension.
- Append requires an active lock group owned by the actor. Released groups
  (no rows) and expired or partially expired groups return `not_found` with
  no lock/expiry mutation and are never revived. Store append validates group
  activity/ownership inside the lock transaction, normalizes all group locks to
  the shared expiry, and skips duplicate paths already in the same group so no
  duplicate rows are created.
- Non-partial append conflicts fail atomically without adding paths or
  changing existing locks; partial append adds available paths and returns
  conflicts. Paths not yet present in the repository tree may be locked.
- Append serializes with check-in on the resolved branch lock; store
  transactions keep append/check-in/release/expiry races free of half state.
  Mechanical actors use `repo:checkout` without `repo:write`; archived and
  read-only repository rules still apply.

## Consequences

- Clients can display group expiry consistently from checkout and append.
- Append behavior matches checkout scope semantics and group lifecycle.
