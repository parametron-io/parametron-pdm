# ADR 0037: Pull Request Self-Approval Rule and Sole Policy-Admin Exception

- Status: Accepted
- Date: 2026-12-28

## Context

PR reviews previously allowed authors to approve their own PR and accepted any
single `.parametron` approval without checking the current source head or
active policy-admin authority. Pull requests need an auditable self-approval
ban while preserving a single-person project's ability to apply `.parametron`
changes.

## Decision

- **Self-approval:** `AddPullRequestReview` rejects `approved` reviews from the
  PR author with `self_review_not_allowed` (HTTP 400), including project owners
  and instance admins; no review row or `pr.approved` event is written. Author
  non-approval reviews remain allowed.
- **Config-repository approvals:** `.parametron` approvals must reference the
  current source head (stale commit SHAs are rejected and never counted). At
  release, approvals are evaluated from each reviewer's latest non-`commented`
  decision; `commented` never overrides an approval or changes-requested
  decision. A normal approval requires a different active policy admin on the
  current source head.
- **Sole policy-admin exception:** active policy admins are counted at review
  and again at merge time as the project owner (when `project_owner` grants
  `policy:admin`) plus members of teams whose role grants `policy:admin`,
  deduplicating the same user once. Disabled accounts and users who hold only
  instance-admin status are not counted. If exactly one active policy admin
  remains and that user is the PR author, their own current-head approval is
  permitted on `.parametron` PRs only and is recorded in
  `pr.review_submitted`/`pr.approved`/`pr.merged` audit metadata as
  `solePolicyAdminException: true`. If a second active policy admin exists at
  merge time, the exception is invalid and another active admin's current-head
  approval is required.
- Exception never applies to normal repositories.

## Consequences

- Self-approval cannot bypass review, including by owners and instance admins.
- `.parametron` changes still work for a single active policy admin and remain
  impossible when another active policy admin exists without that admin's
  current-head approval.
- Merge-time re-evaluation makes post-approval membership or account changes
  authoritative.
