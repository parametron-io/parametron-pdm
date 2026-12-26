# ADR 0031: Read-Only Repository Browsing, Commit History, and Diffs

- Status: Accepted
- Date: 2026-12-27

## Context

Task #53 provides lock-free, deterministic read APIs Studio needs to browse
repository trees/files, inspect commit history, and review diffs without
acquiring checkout locks or mutating Git.

## Decision

All endpoints are read-only under `/api/v1/repos/{repo}` and require a visible
repository with `repo:read` (plus existing config-repository policy-admin
rule and workflow visibility narrowing; hidden in-revision teams and outsiders
are forbidden). Browsing never acquires/releases file locks, never updates
refs/commits, never appends audit events, and never changes checkout/check-in
semantics.

### Revisions and path confinement

- Revision selection accepts either `branch` (default repository default
  branch, validated branch name; unknown non-default branch -> `404
  branch_not_found`) or explicit `commit` (full lowercase 40/64-hex Git commit
  id; malformed -> `400 invalid_commit`, missing -> `404 commit_not_found`).
  Supplying both is `400 invalid_request`. An unborn default branch yields an
  empty tree/commit list (`commit_sha=""`) rather than an error.
- Paths are repository-relative POSIX paths validated with `model.ValidateRepoPath`:
  no leading/trailing slash, empty/dot/dot-dot segments, backslashes, or
  control characters. Invalid paths return `400 invalid_path`; a valid path not
  present as a blob returns `404 file_not_found`. Git pathspecs use literal
  `:(literal)` addressing so glob/ magic characters cannot escape path
  confinement.

### Tree and file endpoints

- `GET /api/v1/repos/{repo}/tree?branch=&commit=&path=&recursive=&limit=&offset=`
  returns `RepoTreeResult {repo_id, branch?, commit_sha, path, recursive,
  entries, total, limit, offset}`. Without `recursive`, entries are direct
  children under `path`: files (`type="file"`, `sha256`, `size_bytes`) and
  synthesized directories (`type="directory"`), sorted deterministically by
  full path ascending. `recursive=true` returns flat files under the prefix
  sorted by path. `limit` defaults to 200 (1..500), `offset >= 0`; unknown or
  invalid query values return `400 invalid_request`. A nonexistent directory
  prefix returns an empty page (`total=0`).
- `GET /api/v1/repos/{repo}/files/{path...}?branch=&commit=` returns
  `RepoFileMetadata {repo_id, branch?, commit_sha, path, sha256, size_bytes,
  binary, download_url?, download_expires_at?}`. Metadata identity comes from
  the bare Git tree; binary files stored as LFS-style pointers resolve to their
  real content-addressed object digest/size and `binary=true`. The referenced
  object must exist in object storage (`storage_failed` with path/sha details
  when missing); the download URL is a presigned GET URL (local relative or
  S3 SigV4) using existing presign TTL semantics and is only issued to
  authorized readers.
- `GET /api/v1/repos/{repo}/file-download?branch=&commit=&path=` returns a
  fresh presigned `RepoFileDownloadTarget {repo_id, branch?, commit_sha, path,
  sha256, size_bytes, binary, download_url, expires_at}`.

### Commit history endpoints

- `GET /api/v1/repos/{repo}/commits?branch=&commit=&limit=&offset=` returns
  `RepoCommitList {repo_id, branch?, start_commit_sha, commits, total, limit,
  offset}`. Commits are newest-first in deterministic Git `--topo-order`;
  `limit` defaults to 50 (1..200), `offset >= 0`. Each `RepoCommit` includes
  `sha`, `tree_sha`, `parents` (empty array for root), author/committer
  name/email, UTC RFC3339 authored/committed timestamps, subject, and message.
- `GET /api/v1/repos/{repo}/commits/{sha}` returns one `RepoCommit`
  (`400 invalid_commit`, `404 commit_not_found`). Explicit `commit` may be used
  as the history start revision; `branch` and `commit` remain mutually
  exclusive.
- `GET /api/v1/repos/{repo}/commits/{sha}/changes?base=&path=&limit=&offset=`
  returns `RepoCommitChanges {repo_id, commit_sha, base_sha?, changes, total,
  limit, offset}`. Base defaults to the commit's first parent (root commits
  compare against an empty tree); explicit `base` must be a full existing
  commit id. Each `RepoChangedPath` has `path`, `change_type`
  (`added|modified|deleted`), `binary`, old/new sha256 and size bytes, sorted
  by path ascending; `path` filters exact file. Pagination defaults 50,
  max 200.
- `GET /api/v1/repos/{repo}/commits/{sha}/diff?base=&path=&limit=&offset=`
  returns `RepoDiffResult {repo_id, commit_sha, base_sha?, files, total, limit,
  offset}`. Each `RepoFileDiff` has path/change_type/binary/old-new metadata;
  text files include a unified Git patch (`diff`, bounded to 64 KiB with
  `truncated=true` if cut on a UTF-8 boundary); binary files never include
  pointer/raw content—`binary=true`, `diff` omitted, and `binary_summary` is
  `binary file added|deleted` or `binary files differ`.
- `GET /api/v1/repos/{repo}/diff?base=&head=&path=&limit=&offset=` compares two
  explicit full commit ids and returns the same `RepoDiffResult` shape
  (`commit_sha=head`, `base_sha=base`).

### Implementation

`internal/pdm/gitstore/browse.go` implements read-only Git plumbing:
metadata/commit log (`show`/`log --topo-order`/`rev-list --count`), literal
tree lookup (`ls-tree -- :(literal)` + `cat-file blob`), changed paths
(`diff-tree --name-status -z --no-renames --root`), and text patches
(`diff-tree --patch --no-color --no-ext-diff --no-textconv --unified=3`). It
imports no model/mutation paths; all service methods only authorize, validate,
read Git/object metadata, sign presigned URLs, and paginate deterministically.

## Tests

Gitstore tests cover commit metadata/parents/order/pagination, file metadata
and LFS binary detection, changed paths/content, root commits, text diffs, and
path confinement. Service tests cover tree directory/recursive/path listing,
pagination/order, historical commit trees, presigned file download content,
binary flags, history/get/changes/diff/compare, validation/branch/commit/
unborn cases, outsider and hidden in-revision visibility, zero locks/audit/Git
mutation. HTTP tests cover every route/query/status mapping, presigned
download fetch, WorkItem-independent RBAC/401/403, hidden-repo enforcement, and
no lock/audit/head mutation.

## Boundaries

No Studio UI/local cache behavior, checkout/check-in/lock semantic changes,
rename detection, file-content search, or direct authenticated content
streaming endpoint is added; downloads use presigned object URLs. No Git
mutation or audit events occur on read paths.

## Related architecture

- [ADR 0002: Bare Git and Object Storage](0002-bare-git-and-object-storage.md)
- [ADR 0009: Declarative RBAC and Effective Permissions](0009-declarative-rbac-and-effective-permissions.md)
- [ADR 0010: Branch Model and Branch-Aware Flows](0010-branch-model-and-branch-aware-flows.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
