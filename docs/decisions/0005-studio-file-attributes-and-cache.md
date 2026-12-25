# ADR 0005: Studio File Attributes and Content-Cache Contract

- Status: Accepted
- Date: 2026-12-25

## Context

Two lessons from the DB Project pilot affect the PDM-to-Studio contract even
though Studio is delivered in Phase 4:

1. HTTP locks alone do not make local files read-only. SolidWorks can silently
   modify child files while saving an assembly, so a locked vs unlocked file
   must be distinguishable on disk.
2. Extracting files from `~/.parametron/cache/<sha256>` via hardlinks into a
   writable working folder lets the CAD application modify the cached inode and
   corrupt the content-addressed cache.

## Decision

- The checkout response includes, per path: the content `sha256`, the
  `base_commit_sha`, the active lock state (`locked` by the caller or not),
  the lock or lock-group identifier, and a `writable` flag.
- Studio applies local file attributes explicitly:
  - files covered by the caller's active lock (`file`, `dependencies`, or
    `repo`) are writable (`+0200`);
  - `exclude_paths` (e.g. `library/**`) and files opened without a lock
    (including `partial: true` results) are read-only (`&^0222`).
- After check-in or lock release (`DELETE /locks/...`), Studio makes the
  affected files read-only again.
- Studio cache rules:
  - read-only (unlocked/library) files may be hardlinked or reflinked from the
    cache into the workspace;
  - writable (locked) files are always independent copies;
  - cached files themselves stay read-only under
    `~/.parametron/cache/<sha256>`.
- PDM verifies uploaded object SHA-256 and supports optional integrity
  verification of cached content on checkout/read.
- `checkout --append` (Phase 2) is resolved on the server from
  `repo_dependency_graph`: Studio sends only the selected or newly saved paths
  or asks PDM for an atomic additional lock. Studio never implements CAD
  dependency resolution itself.

## Consequences

- Phase 1 checkout responses must already carry `writable`, lock identifiers,
  and `base_commit_sha` so Studio can honor this contract in Phase 4 without a
  protocol change.
- Object-store and cache content stays immutable; only workspace copies are
  editable.
