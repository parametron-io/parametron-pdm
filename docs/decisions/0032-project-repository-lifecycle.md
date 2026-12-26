# ADR 0032: Project and Repository Lifecycle Management

- Status: Accepted
- Date: 2026-12-27

## Context

Task #54 completes production administration of projects and repositories:
bounded rename/display/visibility updates, archive/unarchive read-only states,
and explicit confirmed/forced delete semantics that preserve audit, quota
correctness, fork/sync provenance, and storage integrity.

## Decision

### Schema

Migration `0019_project_repository_lifecycle.sql` adds:

- `projects`: `description`, `archived_at`, `deleted_at`, index on
  `(deleted_at, slug)`.
- `repositories`: `name` (backfilled from `slug`), `description`,
  `archived_at`, `deleted_at`, `forked_from_source_deleted_at`, index on
  `(project_id, deleted_at, slug)`.

Deleted rows are retained tombstones; normalized store lookups (`GetProjectBySlug`,
`GetProjectByID`, `GetRepositoryBySlug`, `GetRepositoryByID`, list queries)
filter `deleted_at IS NULL`, while direct SQL/backup/restore/audit retain them.

### Update operations (rename, display metadata, visibility policy)

- `PATCH /api/v1/projects/{project}` body optional `{slug,name,description,visibility}`:
  - Requires visible project + `repo:admin` ceiling (owner/policy admin/admin),
    active (not archived/deleted); archived updates return `409 project_archived`.
  - `slug` validated (`invalid_slug`) and unique (`409 project_exists`);
    `name` validated (`invalid_name`); `description` trimmed, max 2048 chars,
    no NUL/CR; empty request `400 invalid_request`; invalid visibility
    `400 invalid_visibility`.
  - Visibility change may broaden; narrowing is refused with
    `409 visibility_exceeds_project` and `details.repositories` when any
    non-config repository is broader than the new project ceiling. The
    bootstrapped `.parametron` config repository visibility is synchronized to
    the project visibility atomically.
  - Atomic `project.updated` audit with old/new changed fields and best-effort
    `project.updated` notification event.
- `PATCH /api/v1/projects/{project}/repos/{repo}` body optional
  `{slug,name,description,visibility}`:
  - Requires visible repo + `repo:admin` ceiling; archived repository ->
    `409 repository_archived`, archived project -> `409 project_archived`.
  - `slug` validated/unique within project (`repository_exists`); `name`
    validated; description bounded; visibility cannot exceed project ceiling
    (`visibility_exceeds_project`); empty request invalid_request.
  - Config repository protection: `.parametron` cannot be renamed (slug or
    name); attempts return `409 config_repo_protected`; description/visibility
    remain project-managed metadata (project narrowing syncs visibility).
  - Atomic `repo.updated` audit with changed old/new fields and best-effort
    `repo.updated` notification event.

### Archive/unarchive and read-only/visibility effects

- `POST /api/v1/projects/{project}/archive` and `/unarchive`:
  owner/admin `repo:admin` ceiling; idempotent (no duplicate audit); sets/clears
  `archived_at`, records `project.archived`/`project.unarchived`, emits
  best-effort lifecycle notification.
- `POST /api/v1/projects/{project}/repos/{repo}/archive` and `/unarchive`:
  same RBAC; config repository archive is refused `409 config_repo_protected`;
  idempotent `repo.archived`/`repo.unarchived` audit/notification.
- Effective archived state = project archived OR repository archived:
  - Read permissions remain: `repo:read`, `work-items:read`,
    `notifications:read`, browse/tree/file/commit/history reads, audit export
    for policy admins. Direct `GET` project/repository returns with `archivedAt`.
  - All mutating operations are refused before permission fallback with
    `409 project_archived` or `409 repository_archived` (checkout/check-in,
    jobs, branches, forks into archived target, work items/PRs/comments/
    relations/linked paths/attachments, metadata, membership changes, quota
    updates, webhooks, create repository in archived project, repository
    updates/archive). Unarchive restores normal behavior; delete remains
    allowed for lifecycle admins. Config repository reads remain
    policy-admin-only inside archived projects.
  - Visibility/list effects: default `GET /api/v1/projects` and
    `GET /api/v1/projects/{project}/repos` exclude archived entities;
    `?include_archived=true` includes visible archived entities with
    `archivedAt`. Project Manager views exclude archived repositories/archived
    projects; direct reads/browse/audit remain available to authorized users.
  - Active locks/jobs/open PRs are not implicitly destroyed by archive; they
    remain frozen for normal writes until unarchive/resolution/delete checks.

### Delete/retention semantics (confirmed soft-delete retention)

- Endpoints:
  - `DELETE /api/v1/projects/{project}`
  - `DELETE /api/v1/projects/{project}/repos/{repo}`
  Flags accepted via JSON body `{confirm:true, force?:bool}` or query
  `?confirm=true&force=true` (body overrides when both present). Unknown query
  or malformed body/boolean -> `400 invalid_request`; missing `confirm=true` ->
  `400 confirmation_required`.
- Authorization: visible entity + `repo:admin` ceiling; non-admin/outsider
  forbidden (401 unauthenticated handled by middleware).
- Config-repo protection: direct `.parametron` repository deletion returns
  `409 config_repo_protected`. Project deletion tombstones its config
  repository as part of the retained project (it is never independently
  targetable).
- Active-work refusal checks (checked for the repository, and across all
  repositories for project deletion; always checked even with `force=true`):
  - unexpired or non-expiring file locks -> `409 repository_has_active_locks` /
    `project_has_active_locks` with `paths` / per-repo details;
  - `queued`/`running` jobs -> `409 repository_has_active_jobs` /
    `project_has_active_jobs` with `job_ids` / per-repo details;
  - open PRs (`kind=pr,state=open`) -> `409 repository_has_open_pull_requests` /
    `project_has_open_pull_requests` with `pr_numbers` / per-repo details.
- Force rules:
  - Repository deletion without `force=true` returns `409 force_required` when
    referenced as a fork source or when any `repo_sync_plans` rows reference it
    (`fork_references`, `sync_plans` details).
  - Project deletion without `force=true` returns `409 force_required` when it
    has any non-config repository, any fork referencing its repositories, or
    any sync plans sourcing its repositories (`non_config_repositories`,
    `fork_references`, `sync_plans` details). A project containing only its
    bootstrapped config repository can be deleted with `confirm=true` alone.
- Soft-delete retention operation (atomic transaction):
  - repository: mark `deleted_at`, replace slug with `deleted-<repoID>` (frees
    original slug for reuse), preserve original slug/name in audit metadata;
    mark forks `forked_from_source_deleted_at`; record `repo.deleted` with
    `forced`, counts, `retention:"soft_delete"`;
  - project: mark project and all its non-deleted repositories deleted, replace
    slugs with `deleted-<id>` (original project/repository slugs become
    reusable), mark forks of any project repository source-deleted, record a
    `repo.deleted` (`projectDeleted:true`) audit per repository and one
    `project.deleted` audit with repository summary/counts/force/retention.
  - Return `RepositoryDeleteResult` / `ProjectDeleteResult` (original slug/name,
    deletedAt, repository summaries, fork/sync counts, forced).
- Retention guarantees:
  - Database rows, Git bare directories, content-addressed objects, durable
    records/artifacts/attachments, sync plans, and append-only audit logs are
    retained (never hard-deleted); deleted entities are unreachable through
    normal APIs (404) and cannot be restored via an undelete API (only via
    backup/restore).
  - Quota accounting excludes soft-deleted repositories (all repository joins
    require `deleted_at IS NULL`), immediately freeing project usage/reserved
    references attributable to them while shared digests remain counted for
    live repositories in other projects.
  - Orphan GC reference discovery still sees retained rows, so retained
    objects/Git content are not reclaimed; backups include tombstones and
    restore preserves them (verified by backup tests).
- Fork/sync provenance behavior (ADR 0019 source deletion semantics):
  - Forks retain `forked_from_repo_id` pointing at the retained source
    tombstone plus `forked_from_label` and `forked_from_sha`;
    `forked_from_source_deleted_at` marks source deletion. Sync plans are
    retained.
  - Fork repositories remain readable/usable independently; sync preview/apply
    against a soft-deleted source fails deterministically with
    `404 fork_source_not_found` because source lookups filter tombstones.
- Notifications: update/archive/unarchive emit best-effort domain events
  (`project.updated|archived|unarchived`, `repo.updated|archived|unarchived`);
  deletion events are retained in audit and `repo.deleted`/`project.deleted`
  audit metadata (no live target notification dispatch is required after
  deletion).
- Metrics counts exclude deleted projects/repositories.

## Tests

Service tests cover rename/display/visibility updates and RBAC/validation,
config repository protection, archive/unarchive idempotence, read-only
refusals, default/include-archived listing, delete confirmation/force/active
lock/job/open PR refusals, fork/sync provenance and `force_required`,
soft-delete retention/quota release/slug reuse, project deletion incl.
config-only project allowed and populated project forced, audit actions, and
source-deleted fork sync refusal. HTTP tests cover all routes, query/body
delete forms, status mappings (400/401/403/404/409), list visibility, active
lock refusal, config protection, slug reuse, and audit evidence. Backup tests
verify soft-deleted tombstones, provenance marker and retained objects survive
backup/verify/restore. Storage tests assert 19 migrations.

## Boundaries

No automatic retention scheduler/purge, hard-delete API, undelete API,
hosted storage lifecycle management, owner transfer, branch/default-branch
rename, custom repository metadata fields beyond name/description, or
deleted-entity recovery outside backup/restore is added.

## Related architecture

- [ADR 0008: Config Repository and Policy Compiler](0008-config-repository-and-policy-compiler.md)
- [ADR 0018: Storage Quota Enforcement](0018-storage-quota-enforcement.md)
- [ADR 0019: Hard Fork and Sync](0019-hard-fork-and-sync.md)
- [ADR 0023: Hybrid Backup and Restore](0023-hybrid-backup-restore.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
- [Project/Repository Lifecycle Runbook](../development/project-repository-lifecycle-runbook.md)
