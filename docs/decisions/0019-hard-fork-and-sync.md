# ADR 0019: Hard Fork Provenance and Two-Stage Intentional Sync

- Status: Accepted
- Date: 2026-12-26

## Context

Task #33 adds independent repository hard forks with provenance and an explicit
two-stage synchronization flow from source to fork, preserving fork
independence, quota enforcement, durable record/artifact context, and audit
evidence.

## Decision

- **Independent hard fork (`POST /api/v1/repos/{repo}/fork`):** creates a new
  repository identity in a target project (default source project) with
  `forked_from_repo_id`, `forked_from_label` (default
  `<sourceProject>/<sourceSlug>`, optional label), and `forked_from_sha`
  (source default-branch head). Bare Git refs/objects are copied with
  `git clone --bare --no-hardlinks` (independent files, origin remote removed),
  and an automatic provenance tag `forked-from/<sourceProject>/<sourceSlug>` is
  created at `forked_from_sha`. The fork's durable context is copied into its
  own project/repo: `lfs_objects`, terminal/all source jobs, artifacts, record
  packages, normalized records, provenance inputs, artifact links, raw evidence
  metadata, and packaged artifact file metadata; object-storage content remains
  content-addressed and shared by digest, so the fork stays usable if the
  source repository/Git path is deleted.
- **Fork authorization/protection:** actor needs source repository read and
  target project `repo:admin`; target visibility must satisfy the project
  ceiling; an internal/public fork cannot be created from a private source
  repository (`403 fork_visibility_exceeds_source`); config repositories cannot
  be forked (`400 config_repo_fork_prohibited`); duplicate target slugs return
  `409 repository_exists`. Target project `storage_quota_bytes` is checked
  atomically in the fork transaction against all copied durable objects and
  rejected with `quota_exceeded`/`project.quota_rejected` before any repository
  or Git path is created. Successful forks record `repo.forked` audit metadata
  (source/provenance/tag/copied counts).
- **Two-stage sync plan (migration `0013`, `repo_sync_plans`):**
  - Stage 1 `POST /api/v1/repos/{repo}/sync/preview` (fork repo; requires
    `repo:write` and source read visibility) uses the last applied source SHA
    for the same source/target branches, or `forked_from_sha` initially, as the
    deterministic base. It verifies source base ancestry, fetches the source
    branch objects into the fork bare repo, lists commits/changed files with
    actions/SHA/size, computes hybrid three-way merge conflicts (text/binary/
    delete-modify) against the fork target tree, and collects affected source
    record-package refs. A canonical JSON hash over repo/source/branches/SHAs/
    commits/changes/conflicts/record packages is stored as `plan_hash`; plans
    are stored with status `previewed` and deterministic ids. Preview does not
    mutate fork refs, PRs, or durable DB content (only Git object store and
    content-addressed merge objects may be populated).
  - Stage 2 `POST /api/v1/repos/{repo}/sync/apply` requires explicit
    `confirm=true` (`400 sync_confirmation_required`), `repo:write` and
    work-items write, and a `previewed` plan. It re-verifies source and target
    branch heads equal the plan; movement marks the plan `stale`, records
    `repo.sync_stale`, and returns `409 sync_plan_stale`. Conflicts without
    `resolution: source|target` return `409 sync_conflict` with conflicts
    details and `repo.sync_conflict` audit (plan remains previewed); explicit
    resolution applies the chosen side to conflicted paths. Up-to-date/no-change
    plans return `409 sync_up_to_date`.
  - Applying never updates the fork target branch directly and never performs
    automatic/background sync. It creates a lightweight snapshot tag
    `sync-snapshot-<planHash12>` at the current fork target head (preserving
    the pre-sync state), creates a deterministic two-parent merge commit
    (`[targetHead, sourceHead]`, intent `sync-<planID>`) on branch
    `sync/<sourceSlug>-<planID>`, opens a PR through the existing PR workflow
    (PR target is the fork target branch), reserves/resolves target project
    quota for copied durable objects (`owner_kind=fork`, `fork_sync`), copies
    lfs/job/artifact/record-package context for the synced commits, marks plan
    `applied` with result branch/commit/snapshot/PR number/resolution, records
    `repo.synced` audit, and returns plan + PR. Replaying an applied plan is
    idempotent and returns the persisted plan/PR without creating a second
    branch/PR/audit.
- **Preserved record/artifact behavior:** copied normalized records keep exact
  payloads/provenance/identities/outcome scopes and artifact links remapped to
  copied PDM artifacts; query APIs under the fork repo expose the same record
  families, outcome scope, and deterministic ordering as the source, while
  remaining independently owned by the fork project/repo. Raw evidence remains
  opaque metadata/object content.

## Consequences

- Hard forks are independent from source changes and carry durable provenance
  plus copied Git and record/artifact state.
- Syncing upstream changes is intentional, previewed, conflict-aware,
  snapshot-preserving, and delivered as a normal PR branch rather than a direct
  target-branch mutation.

## Boundaries

This decision does not implement automatic mirroring/continuous replication,
upstream PR/merge-queue automation, cross-project live sync, Studio UI, or Git
forge import/export.

Source repository deletion semantics are now defined by
[ADR 0032](0032-project-repository-lifecycle.md): deletion is confirmed
soft-delete retention, so the source row/Git/objects/durable data/audit and
fork/sync plan rows are retained, forks keep `forked_from_repo_id` tombstone
pointer plus label/SHA and receive `forked_from_source_deleted_at`, remain
usable independently, and sync preview/apply returns `fork_source_not_found`.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
- [ADR 0013: Pull Request Lifecycle](0013-pull-request-lifecycle-and-hybrid-merge.md)
- [ADR 0017: Record-Package Ingestion and Query](0017-record-package-ingestion-and-query.md)
- [ADR 0018: Storage Quota Enforcement](0018-storage-quota-enforcement.md)
