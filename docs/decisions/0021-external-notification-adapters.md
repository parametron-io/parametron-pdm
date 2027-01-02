# ADR 0021: Optional External Notification Adapters (Webhook and Email)

- Status: Accepted
- Date: 2026-12-26

## Context

Task #35 extends the native notification engine with optional project-scoped
webhook/email delivery adapters while keeping in-app notifications the default,
without external network/SMTP requirements in the default test suite.

## Decision

- **Schema (migration `0014`):**
  - `webhook_endpoints`: `{id, project_id, slug, target_type
    (webhook|email), url_or_config_encrypted, secret_encrypted, is_enabled,
    created_at, updated_at}` with unique `(project_id, slug)`.
  - `notification_deliveries`: durable external delivery rows per outbox event
    and endpoint/recipient (`project_id`, `outbox_id`, `endpoint_id`,
    nullable `recipient_user_id`, `event_type`, `rule_name`, `payload_json`,
    status `pending|delivered|failed`, `attempt_count`, `next_attempt_at`,
    `last_error`, `delivered_at`, timestamps) with due/project/outbox indexes;
    endpoint deletion cascades delivery rows.
- **Secret/config protection:** endpoint config JSON and secret are encrypted
  at rest with AES-256-GCM into `v1:<base64(nonce|ciphertext)>` columns using
  a 256-bit notification key (`notification.key` loaded/created beside the
  presign key in production; `NewWithNotificationKey`; `New` uses an ephemeral
  key for tests). API responses return decrypted non-secret config plus
  `has_secret` and never return secret material; secrets/config values are
  never written to audit metadata, logs, or delivery errors (error strings are
  redacted for configured secret/URL/config values and truncated).
- **Management API:** project-scoped endpoints requiring visible project +
  `notifications:manage`:
  `POST /api/v1/projects/{project}/webhooks` (create slug/target_type/config/
  optional secret/enabled default true), `GET .../webhooks` (bounded limit 1..200
  default 50/offset, deterministic id order), `GET .../webhooks/{slug}`,
  `PATCH .../webhooks/{slug}` (config key merge with null deletion + validation,
  secret rotation/clear or keep when omitted, enabled toggle; at least one field),
  `DELETE .../webhooks/{slug}`. Config validation allows webhook
  `url` (http/https required) + `timeout_seconds` (1..300), and email `host`
  (required), `from` (required address), `port` (1..65535), `username`,
  `use_tls`. Errors: `invalid_webhook_endpoint` 400,
  `webhook_endpoint_exists` 409, `webhook_endpoint_not_found` 404.
- **Outbox/delivery integration:** existing rule-driven outbox debounce/
  coalescing remains unchanged. When a due outbox row is dispatched, in-app
  notifications and external delivery rows are inserted in the same SQLite
  transaction (`DispatchNotificationOutbox`). Deterministic endpoint matching:
  enabled project endpoints sorted by id; visibility/RBAC-filtered allowed
  recipients are computed first; if no allowed recipients no external delivery
  is queued (hidden `in-revision` repos and unauthorized users are never
  forwarded). **Changed by [ADR 0058](0058-webhooks-actor-only-recipient.md):**
  the webhook eligibility rule now also counts the event actor when the actor
  is a rule recipient who may see the event, so a webhook is still queued with
  `recipients: []` when the actor is the only visible recipient; in-app and
  email still exclude the actor. Webhook endpoints get one delivery per event
  with a diff-only payload (summary/diff/project/repo/target/recipients
  usernames); email endpoints get one delivery per allowed recipient with
  non-empty email and a diff-only payload (no full bodies).
  `notification.dispatched` audit includes `deliveryCount`; no secret/config
  values.
- **Delivery dispatch and retries:** `DispatchNotifications` processes due
  delivery rows after outbox dispatch in ascending id order using the same
  controlled clock. Webhook delivery sends POST with deterministic headers
  (`Content-Type: application/json`, `User-Agent: parametron-pdm`,
  `X-Parametron-Event`, `X-Parametron-Delivery`, `X-Parametron-Timestamp`) and,
  when a secret exists, `X-Parametron-Signature: sha256=<hex>` where the HMAC
  covers `"<unix-timestamp>." + raw-body`; default transport is HTTP with
  configured timeout. Email delivery uses configured SMTP host/port/from/
  username/secret/use_tls defaults (port 587, TLS true); webhook and email
  transports are injectable (`SetNotificationWebhookTransport`,
  `SetNotificationEmailTransport`). Success is webhook 2xx or email send
  success: row marked `delivered` with `delivered_at`, attempt count, and audit
  `notification.webhook_delivered`/`notification.email_delivered`. Failures
  increment attempts, store sanitized `last_error`, and retry with linear
  backoff `30s * attempt` capped at 5m up to 3 attempts, then transition to
  terminal `failed` with `notification.webhook_failed`/`notification.email_failed`
  metadata (`terminal` true/false, attempt count, sanitized error, endpoint/
  event/rule/recipient user id; never secret/URL/email address). Disabled
  endpoints/decrypt failures/missing recipient emails fail deterministically
  without sending; applied terminal states are not retried; in-app behavior
  is unchanged when no endpoints exist.

## Consequences

- External delivery is opt-in per project, durable, debounced/coalesced with
  in-app semantics, visibility-filtered, retry-bounded, auditable, and tested
  without real SMTP/external network.
- Secret material is encrypted at rest and excluded from API/audit/error
  surfaces.

## Boundaries

This decision does not implement Studio in-app notification UI,
provider-specific chat SDK catalogs, email template designers, hosted
delivery/queue services, mobile push, or changes to native in-app notification
delivery behavior.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
- [ADR 0015: Notification Engine](0015-notification-engine.md)
- [ADR 0009: Declarative RBAC](0009-declarative-rbac-and-effective-permissions.md)


## Follow-up: per-message send and retry times

Project webhook (and email) deliveries take a fresh UTC time directly before
each send for `X-Parametron-Timestamp` and the HMAC signature, and take the
time after the answer for `next_attempt_at`, `delivered_at` and `updated_at`.
Messages processed sequentially in one delivery pass behind a slow address
therefore never reuse the pass start time or an obsolete retry delay.
