# ADR 0040: Unresolved Changes-Requested Release Blocker

- Status: Accepted
- Date: 2026-12-28

## Context

Approval counting and the default-branch guard existed, but `changes_requested`
reviews did not block release and could be ignored or cleared inconsistently.
The rule must work for normal and `.parametron` config repositories, tolerate
legacy/invalid requesters, and stay coherent with author and last-check-in
reviewer exclusions.

## Decision

- `ReleasePullRequest` computes unresolved `changes_requested` blockers after
  acquiring source/target branch locks and resolving the exact source head, and
  before approval-policy/sole-policy-admin release decisions. Any valid blocker
  blocks release with `changes_requested_blocked` (HTTP 409), `sourceHead`,
  `unresolvedCount`, and deterministic `blockers` entries
  (`reviewerId`, `reviewerUsername`, `commitSha`).
- Per reviewer, only the latest non-`commented` decision is considered. A later
  `approved` from the same reviewer resolves that reviewer's earlier
  `changes_requested` (even if that approval is excluded from approval counting
  as the last source-branch check-in actor); another reviewer's approval and
  any `commented` review never clear it. The blocker blocks even with
  `needed: 0` or when required approvals are otherwise satisfied.
- PR-author `changes_requested` submissions return `self_review_not_allowed`
  (HTTP 400) with no sole-policy-admin exception; legacy author rows are
  ignored at release. Disabled requesters and requesters without current
  `repo:approve` permission are also ignored at release.
- The `.parametron` sole active policy-admin self-approval exception does not
  bypass an unresolved valid `changes_requested` blocker.

## Consequences

- Unresolved valid change requests cannot merge around approval counts or the
  single-admin exception.
- Legacy self-requests and departed/disabled/invalid requesters do not deadlock
  PRs permanently.
