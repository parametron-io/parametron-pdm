# ADR 0054: Dynamic PR Notification Recipients and Actor Exclusion

- Status: Accepted
- Date: 2026-12-29

## Context

Notification rules only targeted fixed usernames or project teams, so PR
participants could not be notified generically, and actors could be notified
about their own actions. Step 5 also needs review-requested and
changes-requested PR notifications alongside approved and merged.

## Decision

- **Policy schema:** `policy.NotificationRecipient` keeps `user` and `team`
  and adds `role`. Rules must set exactly one of `user`, `team`, or `role`.
  Allowed dynamic roles are `pr_author` and `reviewers`; any other role is
  rejected by `validateNotificationRules` with an `invalid_value` diagnostic at
  `rules[i].recipients[j].role`, so compilation fails without producing a
  compiled policy. Existing user/team recipient behavior is unchanged.
- **Dynamic role resolution:** Recipient resolution now receives the outbox
  payload context (project/repo/work item/actor). For a PR target:
  - `pr_author` resolves to the PR author user.
  - `reviewers` resolves to the union of the configured effective approval-team
    members (from the resolved `EffectiveApprovalPolicy`; fallback project owner
    when defaulted with no approval team) and all users who have submitted a
    review on the PR (any review status), deduplicated by user id.
  Non-PR targets resolve dynamic roles to no recipients.
- **Actor exclusion:** After resolving all explicit and dynamic recipients,
  the actor is excluded from in-app notification insertion and email
  deliveries. Nobody receives an in-app or email notification for their own
  action. **Changed by [ADR 0058](0058-webhooks-actor-only-recipient.md):**
  webhook channel delivery is still queued when the actor is the only visible
  recipient (or when the actor and other visible recipients exist); the actor
  remains eligible through the same visibility/RBAC check but is never listed
  in the webhook `recipients` array.
- **PR notification events:** Allowed notification events add
  `pr.review_requested` and `pr.changes_requested`. `RequestPullRequestReview`
  enqueues `pr.review_requested` when it creates a new review-request marker
  (idempotent existing-marker returns do not re-emit). `AddPullRequestReview`
  enqueues `pr.changes_requested` for `changes_requested` and keeps
  `pr.approved` for `approved`; merge recovery/new-merge keeps `pr.merged`.
  The default notification template routes PR updates to `role: pr_author` and
  `role: reviewers` for opened/review-requested/changes-requested/approved/
  merged events.
- **Out of scope:** SMTP UI settings, notification digest emails, Studio UI.

## Consequences

- Rules can target PR participants without enumerating users/teams, and actors
  never receive self notifications.
- The four Step 5 PR events produce rule-driven notifications through the same
  outbox/debounce/visibility pipeline.

## Verification

- Policy tests cover default dynamic role template compilation, invalid role
  rejection, mixed recipient rejection, and preserved user/team support.
- Service tests cover `pr_author`/`reviewers` resolution (approval team plus
  participating reviewers), actor exclusion for explicit and dynamic specs, and
  notifications for changes_requested, review_requested (ask again), approved,
  and merged with self-notification checks.
- Project policy validation accepts valid dynamic roles and rejects invalid
  roles through the existing validator/compiler.
