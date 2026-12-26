# ADR 0030: WorkItem Attachments with Immutable Object Storage

- Status: Accepted
- Date: 2026-12-27

## Context

Task #52 adds deferred WorkItem attachment capability so Studio can attach
engineering files to Issues/PRs through PDM object storage and quota controls
without weakening visibility/RBAC or immutable object semantics.

## Decision

### Metadata schema and linkage

Migration `0018_work_item_attachments.sql` adds `work_item_attachments`:

- `id`, `work_item_id` (FK work_items, cascade), `repo_id` (FK repositories,
  cascade), `project_id` (FK projects, cascade), `path`, `content_type`,
  `size_bytes > 0`, `sha256` (64 chars), `uploaded_by` (FK users), `created_at`;
- unique `(work_item_id, path)` prevents duplicate paths on one WorkItem;
- deterministic indexes for work item path/id, repository, project/digest, and
  digest; rows are immutable metadata (no update API/operation).

The migration also rebuilds `storage_quota_reservations` preserving rows and
indexes to allow the dedicated `attachment` owner kind.

### API and presigned object flows

Existing work-item routes are extended under
`/api/v1/repos/{repo}/work-items/{number}/attachments`:

- `POST .../attachments/upload-target` (alias `POST .../attachments/upload`):
  validates the work item, `work-items:write` + visibility, attachment
  path/type/size/sha256, checks existing object size conflict, reserves project
  quota (`owner_kind=attachment`, `owner_key=attachment-upload:<workItemID>:<sha256>`),
  and returns the existing `UploadTarget` shape with a presigned PUT URL (local
  `/api/v1/objects/{sha256}?expires=&signature=` or direct S3 SigV4 URL).
- `POST .../attachments`: body `{path, content_type, sha256, size_bytes}`;
  requires `work-items:write`; verifies the content-addressed object exists and
  matches size, creates immutable metadata transactionally with quota check,
  releases the matching upload reservation, emits `issue.attachment_added`
  audit, returns `201` + `Location` with attachment metadata and presigned
  `download_url`/`download_expires_at`.
- `GET .../attachments`: requires `work-items:read`; deterministic ordering
  `path ASC, id ASC`; optional exact filters `path`, `content_type`, `sha256`;
  unknown/invalid query parameters return `400 invalid_request`; returns
  `{work_item_id, number, attachments}` with presigned download URLs.
- `GET .../attachments/{id}`: metadata with presigned download URL.
- `GET .../attachments/{id}/download`: fresh presigned GET target
  `{attachment_id,path,content_type,sha256,size_bytes,download_url,expires_at}`.
- `DELETE .../attachments/{id}`: requires `work-items:write`; deletes metadata
  only, emits `issue.attachment_deleted`, returns deleted metadata; the
  immutable object remains until orphan GC (a replaced path is delete + new
  upload; no in-place mutation/version replacement).
- WorkItem responses (`get/list/patch/close/reopen/create`) include
  `attachments` metadata (path/id ordered, with download URL); `GET work-items`
  supports `has_attachments=true|false`, exact `attachment_path`, and
  `attachment_content_type` filters (invalid filter/boolean -> 400).
- Unauthorized/outsider/non-visible users cannot list/discover metadata,
  obtain download targets, or mutate; presigned URLs are only issued by
  authorized metadata responses and use existing presign TTL semantics.
  `work-items:write` on config repositories retains existing policy-admin
  restriction through `loadWorkItemContext`.

### Path/type/size/checksum limits

- Path: non-empty, max 255 characters, no surrounding whitespace/control
  characters/backslashes, safe repository-relative POSIX segments (no empty,
  `.`, `..`, leading/trailing slash), and rejects executable/active-content
  extensions (`.exe`, `.dll`, `.sh`, `.bat`, `.html`, `.js`, `.svg`, etc.).
  Violations return `400 invalid_attachment_path`.
- Type: canonical media type allowlist via `mime.ParseMediaType` (parameters
  stripped/lowercased): PDF, JSON, ZIP, gzip, STEP/DXF/IGES, STL, octet-stream,
  plain/markdown/csv text, PNG/JPEG/WebP/GIF. Active web/script/executable types
  (`text/html`, `application/javascript`, etc.) and malformed values return
  `400 invalid_attachment_type`.
- Size: `> 0` and `<= 25 MiB` (`model.MaxAttachmentSizeBytes`); zero/negative
  returns `400 invalid_attachment_size`, over-limit returns
  `413 attachment_too_large`.
- Checksum: lowercase 64-hex SHA-256 validated with existing `invalid_sha256`;
  object upload verifies digest and immutable digest/size consistency.
- Errors: duplicate path `409 attachment_exists`, missing uploaded object
  `409 attachment_object_missing`, object size mismatch `409 object_conflict`,
  attachment missing `404 attachment_not_found`, work item missing
  `404 work_item_not_found`.

### Quota, GC, backup/restore, and audit integration

- Quota durable references include distinct `work_item_attachments` digests per
  non-config project; upload targets reserve under `attachment` owner kind;
  metadata creation checks quota inside the transaction (rejections emit
  `project.quota_rejected` with operation `attachment_upload`) and releases the
  upload reservation; deleting metadata removes the durable reference so usage
  drops. Config repositories remain quota-exempt per existing invariant;
  distinct digests are counted once across all references.
- Orphan GC reference discovery (`ListReferencedObjectSHAs`) includes
  `work_item_attachments.sha256`, so referenced objects survive recovery and
  unreferenced objects become collectible only after metadata deletion + grace.
- Backup database object-reference inventory includes
  `SELECT sha256, size_bytes FROM work_item_attachments`; backup/verify/restore
  carry metadata rows and object bytes, and verification fails when an
  attachment reference object is missing/mismatched. Restore preserves rows and
  downloadable object content.
- Audit evidence: `issue.attachment_added` / `issue.attachment_deleted` with
  workItemId, number, attachmentId, path, contentType, sizeBytes, sha256 (never
  content bytes/secrets) in the repository audit scope; quota rejections use
  existing `project.quota_rejected`.

## Tests

Service tests cover upload target reservation -> presigned PUT -> add
transaction/quota release, distinct-digest accounting, ordering/filters,
presigned download content, duplicate/immutable replacement semantics,
read/write RBAC/visibility, GC retention/deletion, validation matrix, and quota
rejection audit. HTTP tests cover full presigned transfer flow, alias, list/get/
download/delete endpoints, WorkItem attachment exposure/filters, validation
status mappings (400/404/409/413), RBAC/401/403, and audit evidence. Backup
tests seed an attachment, assert restored rows/objects, and verify missing
attachment object reference failure. Storage tests assert the new table and
18 migrations.

## Boundaries

No CAD preview/rendering, attachment editing/version replacement, virus
scanning/external DLP, direct authenticated content streaming endpoint, or
attachment-specific purge API is added; replacement is delete + new upload and
objects remain immutable content-addressed data.

## Related architecture

- [ADR 0002: Bare Git and Object Storage](0002-bare-git-and-object-storage.md)
- [ADR 0012: WorkItem Core Issues](0012-workitem-core-issues.md)
- [ADR 0018: Storage Quota Enforcement](0018-storage-quota-enforcement.md)
- [ADR 0023: Hybrid Backup and Restore](0023-hybrid-backup-restore.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
