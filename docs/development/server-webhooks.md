# Server-Wide Webhooks

Instance admins can configure webhooks that hear about events in every project
without a project-scoped endpoint or `.parametron` notification rule. See
[ADR 0073](../decisions/0073-server-wide-admin-webhooks.md).

## Admin API (admin only)

All routes require an instance admin (`403 forbidden` otherwise).

- `GET /api/v1/admin/webhooks` — `{"webhooks":[...]}` ordered by id. Each entry
  has exactly `id`, `name`, `url`, `events`, `enabled`, `has_secret` and
  `last_delivery` (`at`, `status`: `delivered`, `failed` or `waiting`,
  nullable `error`). Query parameters are rejected (`400 invalid_request`).
- `POST /api/v1/admin/webhooks` — `name` (1..80 characters), `url`, `events`,
  optional `secret`, optional `enabled` (default true). Returns `201` with the
  created webhook.
- `PATCH /api/v1/admin/webhooks/{id}` — update `name`, `url`, `events`,
  `enabled` and/or `secret`. `secret` omitted keeps it; `secret: null` removes
  it; a string rotates it. At least one field is required. Disabling deletes
  waiting deliveries so they are never sent later.
- `DELETE /api/v1/admin/webhooks/{id}` — deletes the webhook and its delivery
  rows.
- `POST /api/v1/admin/webhooks/{id}/test` — sends one message with event `test`
  and waits up to 20 seconds. Returns `200 {"ok": true}` or
  `{"ok": false, "error": {"code", "message"}}`; a disabled webhook returns
  `409 webhook_disabled`.

Events: `pr.opened`, `pr.merged`, `issue.opened`, `job.failed` — at least one
is required, otherwise `400 invalid_events`.

```bash
curl -X POST -H "Authorization: Bearer $ADMIN_TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"Ops hook","url":"https://hooks.example.test/pdm","events":["pr.merged","job.failed"],"secret":"shared-secret"}' \
  http://127.0.0.1:8080/api/v1/admin/webhooks
curl -H "Authorization: Bearer $ADMIN_TOKEN" http://127.0.0.1:8080/api/v1/admin/webhooks
curl -X POST -H "Authorization: Bearer $ADMIN_TOKEN" http://127.0.0.1:8080/api/v1/admin/webhooks/1/test
```

URLs and secrets are encrypted at rest with `notification.key` (the same
keyring as project webhooks), responses never return the secret, and URL/secret
values never appear in logs, audit events or errors. URL/egress rules are the
same as project webhooks: https unless `webhook_allow_http`, private target
rules follow `webhook_allow_private_targets` (metadata targets always denied),
and redirects follow `webhook_max_redirects` with every hop revalidated.

## Events and payload

Events come from every project (private included) and do not depend on
`.parametron` notification rules; `.parametron` itself sends nothing. Payloads
use the existing webhook envelope plus top-level `title`:

```json
{
  "event_type": "pr.merged",
  "project_id": 1,
  "project_slug": "work",
  "repo_id": 2,
  "repo_slug": "part-x",
  "actor_id": 7,
  "actor_username": "owner",
  "target_type": "work_item",
  "target_id": "4",
  "work_item_number": 4,
  "title": "Add bracket",
  "summary": "merged PR #4 into main",
  "diff": {"state": "released", "merge_type": "fast_forward", "source_branch": "feature", "target_branch": "main"},
  "coalesced_count": 1,
  "first_event_at": "...",
  "latest_event_at": "..."
}
```

No bodies, file names or file contents are included (`job.failed` uses workflow
name as title and includes job id, workflow, commit, status and failure code,
never logs/artifacts).

Requests use the same headers and signing as project webhooks:

- `Content-Type: application/json`, `User-Agent: parametron-pdm`
- `X-Parametron-Event`, `X-Parametron-Delivery`, `X-Parametron-Timestamp`
- `X-Parametron-Signature: sha256=<hex>` over `<unix-timestamp>.<raw-body>` when
  a secret is configured.

Each event writes one durable event row (unique dedup key) and one delivery per
enabled matching webhook in a single transaction. Interrupted-merge recovery
and restarts therefore deliver once per webhook; a second dispatch sends
nothing new. Delivery repeats match project webhooks (3 attempts, 30s*attempt
backoff capped at 5m, security failures terminal). Server webhook dispatch is asynchronous per webhook: each webhook has its own
queue and small concurrency limit (4 workers), due rows are read per webhook
only while its queue has fewer than 200 claimed rows (filling up to that cap),
and a dispatch pass returns after scheduling without waiting for HTTP sends.
Project webhook/email messages run in their own background run, one run at a
time; a pass skips them while that run is going (same order, attempts and
limits), so server webhooks and in-app notifications never wait for a hanging
project address, and project webhooks never wait for server webhooks. Each send
takes a fresh timestamp for `X-Parametron-Timestamp` and the signature; after
the answer, `next_attempt_at`, `delivered_at` and `updated_at` use the
completion time. A claimed message is never started twice by overlapping
passes; before sending, the dispatcher re-checks that its row still exists and
is still `pending`, silently skipping messages removed by disabling/deleting
(no `not_found` log). Pending rows survive restart, and disabling removes
waiting messages. Test deliveries are `pending` while running (list shows
`waiting`) and leftover pending tests become `failed`/`interrupted` at startup.
Delivery/test audit metadata is safe and includes the webhook `name`
(`server.webhook_delivered`/`server.webhook_failed`).

Backup and restore bring server webhooks back through the database snapshot
and `notification.key`; restored services can decrypt and deliver them.
