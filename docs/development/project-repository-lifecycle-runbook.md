# Project / Repository Lifecycle Operator Runbook

> See the [Production Operations Runbook](production-operations-runbook.md) for
> the complete deployment, backup schedule, upgrade, monitoring, and incident
> recovery context.

Safe rename, archive, and deletion/retention procedures for production PDM
administration. Contract details live in
[ADR 0032](../decisions/0032-project-repository-lifecycle.md). All lifecycle
operations require a project/repository visible to the actor and the
`repo:admin` RBAC ceiling (project owner/policy admin/instance admin) and are
recorded in append-only audit events.

## Rename / display / visibility updates

```bash
# Project display/rename/visibility (PATCH body fields are optional; at least one required)
curl -X PATCH -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"name":"Customer A (Production)","description":"Line A production project"}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a

curl -X PATCH -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"slug":"customer-a-prod"}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a

# Repository display/rename/visibility
curl -X PATCH -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"slug":"part-x-prod","name":"Part X","description":"Production geometry"}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a-prod/repos/part-x
```

- Old project/repository URLs stop resolving immediately after rename; update
  Studio/integration configs. Audit `project.updated`/`repo.updated` records
  old/new changed fields.
- Project visibility narrowing fails `409 visibility_exceeds_project` with
  `details.repositories` while any non-following non-config repository is
  broader; narrow repository visibility first. Repositories with
  `visibility_follows_project: true` follow the project automatically, and the
  `.parametron` config repository visibility is synchronized automatically.
  `PATCH` also accepts admin-only `visibility_follows_project`,
  `max_file_bytes` (number or `null`), and `delete_merged_branch`;
  `visibility` together with `visibility_follows_project: true` returns
  `400 invalid_request`, and `visibility` alone stops following.
- Check-ins above `max_file_bytes` return `413 file_too_large` with `path`,
  `size_bytes`, `limit_bytes`; upload targets reject oversize before upload
  starts. Existing files and merges of existing files remain allowed.
- Config repository `.parametron` cannot be renamed (slug or name); attempts
  return `409 config_repo_protected`. Config repository archive/delete are
  blocked as well; it is retained/tombstoned only as part of project deletion.

## Archive / unarchive (read-only freeze)

```bash
curl -X POST -H "Authorization: Bearer $ADMIN" \
  http://127.0.0.1:8080/api/v1/projects/customer-a/repos/part-x/archive
curl -X POST -H "Authorization: Bearer $ADMIN" \
  http://127.0.0.1:8080/api/v1/projects/customer-a/repos/part-x/unarchive
curl -X POST -H "Authorization: Bearer $ADMIN" \
  http://127.0.0.1:8080/api/v1/projects/customer-a/archive
curl -X POST -H "Authorization: Bearer $ADMIN" \
  http://127.0.0.1:8080/api/v1/projects/customer-a/unarchive
```

- Archive is idempotent and audited (`repo.archived`/`repo.unarchived`,
  `project.archived`/`project.unarchived`).
- Archived repository/project is read-only: reads/browse/audit remain allowed
  under existing RBAC/visibility, but checkout/check-in, jobs, branches,
  work-items/PRs/comments/attachments, metadata/membership/quota/webhook
  mutations and repo updates return `409 repository_archived` or
  `409 project_archived` until unarchived.
- Default `GET /api/v1/projects` and `GET /api/v1/projects/{project}/repos`
  exclude archived entities; use `?include_archived=true` for inventory and
  direct `GET` to inspect `archivedAt`. Archived repos are excluded from
  Project Manager views.
- Before archiving, drain or explicitly accept frozen work: active locks/jobs/
  open PRs are not destroyed by archive, but normal writes are blocked until
  unarchive or deletion after resolving them.

## Delete / retention (confirmed soft delete)

Deletion is explicit soft-delete retention. Rows, bare Git, content-addressed
objects, durable records/artifacts/attachments, sync plans, fork provenance,
and append-only audit remain retained; deleted entities become inaccessible
(404) and their slugs are released (`deleted-<id>` tombstone slug). There is no
undelete or purge API; restore from backup is the recovery path.

```bash
# Preview checks before deletion (inventory, quota usage, locks/jobs/PRs)
curl -H "Authorization: Bearer $ADMIN" \
  "http://127.0.0.1:8080/api/v1/projects/customer-a/repos?include_archived=true"
curl -H "Authorization: Bearer $ADMIN" \
  http://127.0.0.1:8080/api/v1/projects/customer-a/storage-quota

# Repository delete (query form or JSON body; confirm=true is mandatory)
curl -X DELETE -H "Authorization: Bearer $ADMIN" \
  "http://127.0.0.1:8080/api/v1/projects/customer-a/repos/part-x?confirm=true"
curl -X DELETE -H "Authorization: Bearer $ADMIN" -H 'Content-Type: application/json' \
  -d '{"confirm":true,"force":true}' \
  http://127.0.0.1:8080/api/v1/projects/customer-a/repos/part-x

# Project delete (confirm alone only for config-repo-only projects; force required otherwise)
curl -X DELETE -H "Authorization: Bearer $ADMIN" \
  "http://127.0.0.1:8080/api/v1/projects/customer-a?confirm=true&force=true"
```

Deterministic preflight refusals (resolve before retrying):

| Check | Error (409 unless noted) | Details |
| --- | --- | --- |
| Missing confirmation | `confirmation_required` (400) | pass `confirm=true` |
| Active file locks | `repository_has_active_locks` / `project_has_active_locks` | `paths` / per-repo list |
| Queued/running jobs | `repository_has_active_jobs` / `project_has_active_jobs` | `job_ids` / per-repo list |
| Open PRs | `repository_has_open_pull_requests` / `project_has_open_pull_requests` | `pr_numbers` / per-repo list |
| Config repository direct delete | `config_repo_protected` | `.parametron` protected |
| Fork/sync provenance (repo) | `force_required` without `force=true` | `fork_references`, `sync_plans` |
| Project with non-config repos/fork/sync refs | `force_required` without `force=true` | `non_config_repositories`, `fork_references`, `sync_plans` |

Active locks/jobs/open PRs always block deletion, even with `force=true`;
release locks, cancel/finish jobs, and close/release PRs first. `force=true` is
only the explicit acknowledgement for provenance/dependent repositories (fork
references and sync plans) and project deletion with non-config repositories.
Config repositories cannot be deleted directly; project deletion retains the
config repository tombstone.

Post-delete verification:

- `GET` deleted project/repository and old URLs return `404`; old project/
  repository slugs can be reused for new entities.
- Audit contains `repo.deleted` (and `project.deleted` for project delete)
  with `oldSlug`, `deletedAt`, `forced`, fork/sync counts and
  `retention:"soft_delete"`; project deletion also records per-repository
  `repo.deleted` events (`projectDeleted:true`).
- Fork repositories in other projects keep `forkedFromRepoId` tombstone
  pointer, `forkedFromLabel`, `forkedFromSha` and get
  `forkedFromSourceDeletedAt`; they remain usable independently, while sync
  preview/apply returns `404 fork_source_not_found` (retained sync plans stay
  in the database).
- Project storage quota usage drops for the deleted repository's digests
  (shared digests referenced by live repositories remain counted). Retained
  objects/Git content stay on disk and are included by backup/verify/restore;
  orphan GC does not remove them because retained tombstone rows still
  reference them.
- Metrics project/repository counts exclude deleted rows.

## Backup/restore and retention operations

- Run scheduled backups per the
  [Backup/Restore Runbook](backup-restore-runbook.md) before/after lifecycle
  changes. Backups include soft-deleted rows, Git directories, objects and
  audit; restore preserves tombstones and fork source-deleted markers.
- No automatic purge/retention scheduler exists: disk reclaim for retained
  tombstones is an explicit operator database/storage maintenance decision
  outside the API (restore from backup if data is ever needed). Do not edit
  `audit_events`; it is append-only by contract.
- If a deleted project/repository must be recovered, restore a backup into a
  new data directory with the backup/restore CLI; deleted entities are not
  restored into a live server via API.
