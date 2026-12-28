# ADR 0043: Ask-to-Review-Again Review Requests and Policy-Admin Requester Eligibility

- Status: Accepted
- Date: 2026-12-28

## Context

After pushing a new source-branch version, the PR author needs a way to
dismiss stale `changes_requested` blockers without fabricating approvals or
deleting historical review rows. On `.parametron` config PRs, a requester who
loses `policy:admin` can no longer resolve their request through the review
API and must also stop blocking merge.

## Decision

- Add `POST /api/v1/repos/{repo}/pull-requests/{number}/request-review`
  callable only by the PR author on an open PR whose account is active and
  still has repository access; require `work-items:write` (same check as
  opening a PR), reject archived repositories before persisting, and run state
  re-read, current source-head check, dismissal computation, and persistence
  under the same per-branch lock used by check-in and merge.
- Persist review request markers in `work_item_review_requests` and exact
  dismissed review ids in `work_item_review_request_dismissals` (migration
  `0020_review_requests.sql`), with `pr.review_requested` audit metadata. Old
  `work_item_reviews` rows are never deleted or updated.
- Dismiss only outstanding valid `changes_requested` reviews whose commit is
  not the current source head; current-head requests stay blocking. When only
  current-head blockers exist, return `new_commit_required` (HTTP 409). Mixed
  old/current blockers dismiss old ones and report remaining current-head ids.
  A later changes_requested review after the request is a new row and blocks
  again. Repeated calls for the same source head with no new dismissable
  changes_requested return the existing request marker and write no new row or
  audit event; however, a new current-head changes_requested appearing after
  the request marker makes repeat calls return `new_commit_required` rather
  than the stale existing marker. A new source head or newly dismissable old
  request creates a new marker.
- On `.parametron` config PRs, a changes-requested requester needs current
  `policy:admin` as well as `repo:approve` to block; losing `policy:admin`
  ignores their request. Approval counting, approval `ask_again` staleness, and
  config-repo approval rules are unchanged.

## Consequences

- Authors can re-request review after new commits with full review history
  preserved and no approval fabrication.
- Lost-policy-admin config reviewers can no longer deadlock config PRs.
