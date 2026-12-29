# ADR 0015: Native In-App Notification Engine with Outbox, Debounce, and SSE

- Status: Accepted
- Date: 2026-12-25

## Context

Phase 2 task #19 delivers the native in-app Notification Engine: rule-driven
recipients from compiled `.parametron/notifications/rules.yaml`, asynchronous
outbox processing with debounce/coalescing, diff-only payloads, visibility/RBAC
filtering, read state, and a live stream for Studio clients.

## Decision

- **Schema (migration `0010`):**
  - `notifications`: `{id, project_id, repo_id (nullable), recipient_user_id,
    event_type, actor_id (nullable), target_type, target_id,
    summary_payload_json, is_read, read_at, created_at}` with indexes for
    recipient/id and project/recipient/read filters. `target_id` is a string
    (`work_item` = number, `repository` = repo id, `lock_group` = lock group id,
    `job` = job id).
  - `notification_outbox`: `{id, project_id, event_type, dedup_key,
    payload_json, debounce_until, status (pending|dispatched|failed),
    retry_count, last_error, created_at, updated_at, dispatched_at}` with due
    index `(status, debounce_until, id)`, dedup index, and a partial unique
    index on pending `dedup_key`.
- **Rules and recipients:** `EnqueueNotificationEvent` loads the project's
  compiled policy and iterates rules in declared order for matching event
  types. Recipient specs (user or team) are stored in the outbox payload and
  resolved at dispatch time: user specs resolve by username, team specs through
  `project_team_members`; missing users are skipped, recipients are deduplicated
  and sorted by user id. Rule-level `debounce_seconds` overrides the policy
  default (default template 45 s). Notification templates are rendered with
  `text/template` using `.EventType`, `.Rule`, `.RepositorySlug`,
  `.ProjectSlug`, `.WorkItemNumber`, `.TargetType`, `.TargetID`,
  `.ActorUsername`, `.Summary`, `.Diff`, `.CoalescedCount`; template errors
  fall back to the diff-only summary.
- **Outbox, debounce, and coalescing:** Each rule/event enqueue writes a pending
  outbox row with dedup key `project:<p>:repo:<r>:rule:<name>:event:<type>:actor:<id>:target:<type>:<id>`
  (repo 0 for repository-less events; migration 0022 rewrites legacy pending keys from payload repo_id)
  and `debounce_until = now + debounce_seconds` fixed from the first event in
  the window. Repeated matching events by the same actor/target/rule/event
  within the pending window merge into the same row: `coalesced_count`
  increments, the latest diff-only summary/diff is merged (fields maps merged
  latest-per-key, paths union sorted, toggled counts summed, old values/lengths
  retained from the first event, `update_count` tracked), and `latest_event_at`
  updates. The production API path calls enqueue best-effort so notification
  failures do not block primary operations; delivery is asynchronous.
- **Dispatcher and bounded retries:** `DispatchNotifications(ctx, now, limit)`
  is controllable in tests; the server runs a background loop every 5 s in
  `cmd/parametron-pdm`. Due pending rows are processed in ascending id order;
  per-row failures increment `retry_count`, set `last_error`, and re-schedule
  with a 30 s delay; after 3 attempts the row transitions to `failed` with a
  `notification.failed` audit event. Successful dispatch inserts notifications
  ordered by recipient id, records `notification.dispatched` audit evidence,
  marks the outbox row dispatched with `dispatched_at`, and publishes created
  notifications to the in-process recipient hub.
- **Diff-only summaries:** Event hooks provide only identifiers and changed
  data, never full bodies: `issue.body_edited` carries old/new lengths;
  `issue.checklist_toggled` carries toggled/checked counts;
  `issue.field_changed`/`repo.metadata_changed` carry changed field maps;
  title changes carry old/new titles; check-in/lock events carry paths/counts.
  `summary_payload_json` includes `event_type`, `rule`, project/repo slugs,
  actor, target, work item number, rendered diff-only `summary`, `diff`,
  `coalesced_count`, and first/latest timestamps.
- **Events and hooks:** `issue.opened`, `issue.closed`,
  `issue.title_changed`, `issue.body_edited`, `issue.checklist_toggled`,
  `issue.field_changed` (including workflow field changes),
  `pr.opened`, `pr.review_requested`, `pr.changes_requested`, `pr.approved`,
  `pr.merged` (ADR 0054: dynamic `pr_author`/`reviewers` recipients and actor
  exclusion), `repo.created`, `repo.checkin`,
  `repo.lock_acquired`, `repo.lock_expired` (via recovery detailed expiry),
  `repo.lock_transferred`, `repo.lock_force_unlocked`,
  `repo.metadata_changed` (service metadata/workflow updates), and
  `ci.passed`/`ci.failed` (runner job completion). `repo.deleted` remains
  accepted by policy validation but no repository delete operation exists yet.
- **Visibility/RBAC filtering:** At dispatch (and again on list) each recipient
  is checked against current visibility and RBAC: repo-scoped events require
  the repository to be visible and readable (`decision.Visible &&
  decision.ReadAllowed`) with `notifications:read`; project-scoped events
  require project visibility and `notifications:read`. Hidden `in-revision`
  repositories (e.g. product-team), outsiders, and unauthorized custom roles
  never receive or list notifications. Admin bypass and existing narrowing
  rules remain authoritative.
- **APIs and stream:** `GET /api/v1/notifications` lists the actor's own
  notifications deterministically newest-first (`id DESC`) with filters
  `project_id`, `event_type`, `read=true|false`, and limit/offset pagination
  (limit 1..200 default 50). `POST /api/v1/notifications/read` marks selected
  ids or all unread notifications read for the actor (returns `updated`).
  `GET /api/v1/notifications/stream` uses **Server-Sent Events** over
  `text/event-stream` with a `: connected` handshake, `event: notification`
  frames containing JSON `Notification` data delivered only to the subscribed
  recipient, and periodic keepalive comments; push is in-process through the
  service hub so the same notification is delivered live after outbox dispatch.

## Consequences

- Events are decoupled from delivery through a durable outbox with coalescing,
  retries, and audit evidence; notification production does not block primary
  API mutations.
- Studio clients have deterministic inbox APIs, read state, and live SSE
  delivery without external adapters.

## Boundaries and follow-ups

- External `webhook`/`email` adapters and endpoint configuration remain Phase 3;
  email/SMTP and Studio UI remain out of scope.
- SSE is per-process (in-process hub); multi-instance horizontal streaming would
  require a shared pub/sub transport in a later task.
- `repo.deleted` remains a validated event vocabulary item with no current
  repository-delete API producer.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [ADR 0008: Config Repository and Policy Compiler](0008-config-repository-and-policy-compiler.md)
- [ADR 0009: Declarative RBAC](0009-declarative-rbac-and-effective-permissions.md)
- [ADR 0012: WorkItem Core](0012-workitem-core-issues.md)
- [ADR 0013: Pull Request Lifecycle](0013-pull-request-lifecycle-and-hybrid-merge.md)
- [ADR 0014: Workflow Engine](0014-workflow-engine.md)
