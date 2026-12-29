# ADR 0052: Pull Request Diff Endpoint

- Status: Accepted
- Date: 2026-12-29

## Context

PDM exposes commit and compare diffs but not a pull-request diff. Clients need
the changed files and text/binary-aware diff for a PR using the same merge-base
comparison point that mergeability and release use, with pagination, exact path
filtering, deterministic ordering, and repository read access.

## Decision

- Add authenticated `GET /api/v1/repos/{repo}/pull-requests/{number}/diff`,
  requiring repository read permission (`repo:read`). Missing authentication
  is `401`, missing permission is `403 forbidden`, unknown repository/PR (or a
  work item that is not a PR) is `404` (`not_found`/`work_item_not_found`), and
  missing live source/target branches are `404 branch_not_found`.
- Resolve live source and target branch heads exactly like
  `ReleasePullRequest` / `mergeReadinessResult`, then compute the comparison
  point with `gitstore.MergeBase(ctx, repoDir, targetHead, sourceHead)`. The
  result's `base_sha` is this merge-base and `commit_sha` is the live source
  head, so advancing the target branch after PR creation does not change the PR
  diff or leak target-only changes.
- Reuse existing `gitstore.ListCommitFileChanges` / `CommitFileDiffText`,
  `service/browse.go` `binaryDiffSummary`, `truncateRepoDiff`,
  `maxRepoDiffBytes`, `validateBrowseQueryPath`, and
  `validateBrowsePagination` through the shared
  `buildRepoDiffFromChangeSet` builder. Files are ordered by path ascending;
  binary/CAD files return `binary: true` plus safe `binary_summary`
  (`binary file added`/`deleted`/`binary files differ`) and old/new
  sha256/size metadata without raw bytes or pointer diff; text patches are
  bounded/truncated exactly like commit/compare diffs.
- Support optional exact `path` filter and `limit` (default 50, max 200) /
  `offset` pagination on the filtered merge-base change set; out-of-range
  offsets return an empty non-null `files` array. Response reuses
  `RepoDiffResult` (`repo_id`, `commit_sha`, `base_sha`, `files`, `total`,
  `limit`, `offset`).
- Reads are side-effect free (no ref/PR/audit/notification/object writes).
  Out of scope: 3D CAD diffing, inline review notes, Studio UI.

## Consequences

- Clients can render PR file lists and text diffs consistent with merge
  semantics and merge-base accuracy.
- Binary CAD changes remain safe metadata summaries and never dump content.

## Verification

- Service tests cover open PR diff, merge-base accuracy after target branch
  advances (target-only file does not leak), binary CAD summary, exact path
  filtering, pagination including empty pages, deterministic repeated results,
  and `forbidden`/`not_found`/`work_item_not_found`.
- HTTP tests cover `401` missing/unknown token, `403` lacking repo read,
  `404` missing repository/PR, full/filtered/paginated diffs, binary safe
  summary with no raw bytes, determinism, and target-advance merge-base.
