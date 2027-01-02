# ADR 0073: Server-Wide Admin Webhooks

- Status: Accepted
- Date: 2027-01-02

## Context

A third-party program needs to hear about activity in any project without
configuring a webhook per project or depending on `.parametron` notification
rules. Instance admins configure server-wide webhooks that receive a small fixed
event set, signed and transported with the same security rules as project
webhooks.

## Decision

### Data model and secrets

Migration `0031_server_webhooks.sql` adds:

- `server_webhooks` (`id`, `name`, encrypted `url_encrypted` and
  `secret_encrypted`, `events_json`, `is_enabled`, timestamps).
- `server_webhook_events` (`id`, `event_type`, unique `dedup_key`,
  `payload_json`, `created_at`) for exactly-once event occurrence rows.
- `server_webhook_deliveries` (`id`, `webhook_id`, nullable `event_id`,
  `event_type`, `payload_json`, status `pending|delivered|failed|canceled`,
  attempt count, next attempt, last error, delivered timestamp, unique
  `(webhook_id,event_id)` for real events) for durable per-webhook delivery.

URL and secret use the existing notification keyring envelope
(`encryptNotificationValue`), so backup/restore of the database plus
`notification.key` brings server webhooks back decryptable. Responses return
decrypted `url`, `name`, `events`, `enabled`, `has_secret` and
`last_delivery`, never secret material. Audit metadata, logs and error texts
never contain URL or secret values (errors are redacted with
`sanitizeNotificationError` and length-bounded).

### Admin API contract

Admin-only (`403 forbidden` otherwise):

- `GET /api/v1/admin/webhooks`: `{"webhooks":[ServerWebhook...]}` in ascending
  id order, no query parameters.
- `POST /api/v1/admin/webhooks`: `201` created webhook. Fields `name` (1..80
  characters), `url`, `events`, optional `secret`, optional `enabled` (default
  true).
- `PATCH /api/v1/admin/webhooks/{id}`: at least one field; `secret` omitted
  keeps existing secret, `null` removes it, string rotates it; disabling
  removes the webhook's waiting deliveries so they are never sent later.
- `DELETE /api/v1/admin/webhooks/{id}`: removes webhook and cascades delivery
  rows.
- `POST /api/v1/admin/webhooks/{id}/test`: sends one synchronous message with
  event `test`, waits up to 20 seconds, returns `200 {"ok":true}` or
  `{"ok":false,"error":{"code","message"}}` (safe message); disabled webhook
  returns `409 webhook_disabled`. Test delivery updates `last_delivery` but is
  excluded from the background queue; it is stored as `pending` while running
  (list shows waiting) and leftover pending tests become `failed`/`interrupted`
  at service/task startup.

`events` must contain at least one of `pr.opened`, `pr.merged`,
`issue.opened`, `job.failed`; otherwise `400 invalid_events`. URL validation
reuses `validateWebhookURLPolicy` at create/update and delivery, so https is
required unless `webhook_allow_http`, private targets follow
`webhook_allow_private_targets`, metadata targets stay denied, and redirects
revalidate every hop (`webhook_max_redirects`). Unknown/malformed fields fail
`400 invalid_request`; URL policy failures use `invalid_webhook_endpoint`; not
found uses `404 not_found`.

`ServerWebhook` fields are exactly `id`, `name`, `url`, `events`, `enabled`,
`has_secret`, `last_delivery` (`at`, `status` `delivered|failed|waiting`,
nullable `error`), derived from the latest delivery row.

### Event production and payload

Events come from every project, including private ones, and are independent of
`.parametron` notification rules. The internal configuration repository
(`.parametron`) itself sends nothing. Handlers enqueue best-effort durable
events without network I/O:

- `pr.opened` (dedup `pr.opened:<workItemID>`), `issue.opened`
  (`issue.opened:<workItemID>`) after creation workflow processing.
- `pr.merged` (`pr.merged:<repoID>:<number>`) in merge finalization step 6
  before the notification stage marker; merge recovery repeats it idempotently,
  so an interrupted merge yields one event/delivery per webhook.
- `job.failed` (`job.failed:<jobID>:<finishedAt>`) on runner-reported failed job
  completion and on stale-job fail recovery; job title uses the workflow name.
  Canceled jobs are not `job.failed`.

Payload uses the existing webhook envelope fields plus top-level `title`:
`event_type`, `project_id`, `project_slug`, `repo_id`, `repo_slug`, `actor_id`,
`actor_username`, `target_type`, `target_id`, `work_item_number`, `title`,
`summary`, `diff` (diff-only, no bodies/file names/file contents),
`coalesced_count: 1`, `first_event_at`, `latest_event_at`. Private visibility
or missing `.parametron` rules do not suppress events; project logins are not
needed.

Event insertion (`InsertServerWebhookEvent`) runs in one transaction: insert
event with unique dedup key using `INSERT OR IGNORE`; if new, create one pending
delivery for every currently enabled matching webhook. Deleting the unique event
prevents duplicates after merges/recovery; unique `(webhook_id,event_id)`
prevents duplicate deliveries.

### Delivery, repeats, per-webhook queues, and shutdown

`DispatchNotifications` creates in-app notifications first, schedules due
server webhook deliveries without waiting for any HTTP send, and starts project
webhook/email messages in their own background run (one run at a time; a pass
skips project messages while the previous run is still going, keeping project
order, attempts and limits unchanged). Server webhooks and in-app notifications
never wait for project webhook/email sends, and project webhooks never wait for
server webhooks; each pass returns promptly.

Each server webhook has its own in-memory queue and its own small concurrency
limit (4 sending workers). Due rows are read per webhook (excluding
already-claimed ids) only while that webhook's queue has fewer than 200 claimed
rows, filling up to the 200 cap; a hanging destination fills only its own slots,
never delays another webhook, and cannot grow its in-memory queue without
bound. A message is claimed from scheduling until its attempt finishes so
overlapping passes never start the same delivery twice. Directly before each
send the worker takes a fresh UTC time for `X-Parametron-Timestamp` and the HMAC
signature (queued messages never carry their enqueue time), and after the
answer takes the completion time for `next_attempt_at`, `delivered_at` and
`updated_at`. Directly before sending (and when dequeued) the dispatcher
re-checks that the delivery row still exists and is still `pending`; a row
removed by disabling/deleting is skipped silently with no error log, and a
completion update that finds the row gone is also a silent skip.

Each attempt uses the same headers (`Content-Type`, `User-Agent`,
`X-Parametron-Event`, `X-Parametron-Delivery`, `X-Parametron-Timestamp`) and HMAC
signature `X-Parametron-Signature: sha256=...` over `timestamp.body` when a
secret is set. Same retry policy as project webhooks: max 3 attempts, linear
30s*attempt backoff up to 5m, terminal classifications (`webhook_tls_failed`,
`webhook_target_denied`, `webhook_redirect_*`, etc.) stop retries early; audit
records safe `server.webhook_delivered`/`server.webhook_failed` metadata
(including webhook `name`) without URL/secret. Pending rows survive restart and
are resumed; turning a webhook off deletes pending rows so stopped messages are
never sent later. Test deliveries are stored as `pending` while running (the
list shows `waiting`), updated to `delivered`/`failed` with safe error, and at
service/task startup leftover `pending` tests become `failed` with error
`interrupted`.

## Audits

`server.webhook_created`, `server.webhook_updated` and `server.webhook_deleted`
are audited in group `server` with the acting admin, safe fields
(`webhookId`, `name`, `events`, `changedFields`, `enabled`, `hasSecret`), never
URL/secret. Delivery/test attempts record `server.webhook_delivered` /
`server.webhook_failed` with delivery id, webhook id, webhook `name` (so Studio
can identify a deleted webhook), event type, attempts, safe status/code and
sanitized error only.

## Consequences

- One admin-managed webhook can observe all projects without editing
  `.parametron` rules or project endpoints; project webhooks remain unchanged.
- Secrets and URLs stay encrypted at rest and redacted from all outputs.
- Backup/restore includes server webhooks via the database and keyring.
- A slow/dead endpoint cannot delay check-ins, merges, or other server webhooks;
  failures are bounded, retried, and visible in `last_delivery`.

## Related

- [ADR 0021: External Notification Adapters](0021-external-notification-adapters.md)
- [ADR 0028: Delivery Security and Key Rotation](0028-delivery-security-and-key-rotation.md)
- [Server-Wide Webhooks](https://github.com/parametron-io/parametron-pdm/blob/main/docs/development/server-webhooks.md)
