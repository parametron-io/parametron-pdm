# ADR 0029: Deterministic Audit JSONL Export and External Delivery Observability

- Status: Accepted
- Date: 2026-12-27

## Context

Task #51 provides operator-ready audit export and outbox/delivery inspection
without weakening append-only audit immutability or secret redaction.

## Decision

### Audit query filters and deterministic JSONL export

- `GET /api/v1/projects/{project}/audit-events` keeps the existing JSON shape
  (`events`) and adds `total`, `limit`, `offset` pagination metadata. Query
  parameters:
  - `action`: exact action match (bounded printable string);
  - `scope` / `scope_type`: `all` (default), `project`, or `repo`; values must
    not conflict; `system`-scoped events are never exposed through the project
    audit surface;
  - `scope_id`: optional positive integer filter combined with project/repo
    scoping (repo ids remain restricted to repositories of that project);
  - `limit`: optional 1..1000; omitted/0 preserves existing unbounded behavior
    (no silent truncation);
  - `offset`: optional non-negative pagination offset;
  - `format`: `json` (default) or `jsonl`; `Accept: application/x-ndjson` or
    `application/jsonl` also negotiates JSONL. Unknown query parameters and
    invalid values return `400 invalid_request`.
- `GET /api/v1/projects/{project}/audit-events/export` is a JSONL alias
  (`format=jsonl` only).
- JSONL export streams filtered events in deterministic ascending event-id
  order (`ORDER BY id ASC`) without buffering the full result set, one compact
  audit event JSON object per line terminated by `\n`, with response headers:
  - `Content-Type: application/x-ndjson; charset=utf-8`
  - `Content-Disposition: attachment; filename="parametron-pdm-audit-<project>.jsonl"`
    (project slug sanitized for header safety; no timestamp so repeated exports
    are deterministic)
  - `Cache-Control: no-store`
  - `X-Content-Type-Options: nosniff`
  Each line is flushed for streaming/download. Authorization and query
  validation happen before headers are committed, so `400/401/403/404` errors
  still use the JSON error envelope.
- Authorization is unchanged (`policy:admin` on a visible project); append-only
  audit triggers and the absence of audit update/delete APIs remain unchanged.
  Audit metadata is emitted as stored canonical JSON; authentication/token
  secrets are never written to audit events by existing contracts.

### Notification outbox and delivery observability APIs

- Project-scoped bounded read APIs:
  - `GET /api/v1/projects/{project}/notification-outbox` (aliases
    `/notifications/outbox`) with filters `status`
    (`pending|dispatched|failed`), `event_type`, `endpoint_id`, `limit`
    (1..200, default 50), `offset`;
  - `GET /api/v1/projects/{project}/notification-deliveries` (aliases
    `/notifications/deliveries`) with filters `status`
    (`pending|delivered|failed`), `event_type`, `endpoint_id`,
    `endpoint`/`endpoint_slug`, `outbox_id`, `recipient_user_id`, `limit`,
    `offset`.
  Unknown parameters, conflicting endpoint aliases, invalid status/slug/id/
  limit/offset return `400 invalid_request`.
- Authorization requires a visible project and either
  `notifications:manage` or `policy:admin` (owners/policy admins allowed;
  read-only mechanical/outsider/unauthorized requests are forbidden/401).
- Stable ordering is ascending row id for both lists; responses include
  `total`, `limit`, `offset`.
- Outbox observations expose id, project, event type, dedup key, status,
  retry_count, delivery_count, debounce_until, dispatched_at, timestamps,
  redacted payload, safe failure code/error, and linked latest audit event
  (`audit_event_id`, `audit_action` from `notification.dispatched`/
  `notification.failed` metadata `outboxId`).
- Delivery observations expose id, project/outbox/endpoint ids, endpoint slug
  and target type only (no endpoint config/secret columns), recipient user id,
  event type, rule name, status, `terminal` (status != pending), attempt_count,
  max_attempts (3), next_attempt_at retry scheduling, failure_code/safe
  last_error, delivered_at/timestamps, redacted payload, and linked latest
  audit event (`notification.webhook_delivered|failed`,
  `notification.email_delivered|failed`, `notification.delivery_failed`
  metadata `deliveryId`).
- Redaction contract:
  - Payloads are parsed and recursively redacted: keys matching secret/
    password/token/authorization/credential/private key/api key/cookie/config/
    url/endpoint/webhook/smtp/host/email/username/recipient markers become
    `[REDACTED]`; URL-like strings become `[REDACTED_URL]`; bearer/token/password
    query fragments are redacted; nesting depth (6), key count (64), array
    length (50), and string length (512) are bounded; unparseable payloads
    become `{"redacted":true}`. Raw `payload_json` is never returned.
  - Delivery/outbox errors expose only a stable classified `failure_code` and a
    safe `last_error` (classified code prefix or known safe messages; any other
    stored raw error collapses to `delivery_failed`), so endpoint secrets, URLs,
    and arbitrary error text cannot leak. Endpoint config/secret values are
    never selected or returned; tests verify absence of known secret markers.
- Retention behavior (documented, unchanged schema): append-only audit events
  are retained indefinitely with no delete/update path; notification outbox
  rows remain for operational history (pending rows coalesce until dispatch;
  dispatched/failed rows are retained); delivery rows are retained until the
  owning endpoint is deleted (`ON DELETE CASCADE` for deliveries) or operator
  database maintenance via backup/restore. No automatic purge/TTL API is added.

## Tests and documentation

Store tests cover audit filter/pagination/streaming; service tests cover audit
authorization/filter/streaming, outbox/delivery redaction, filters, pagination,
audit links and RBAC; HTTP tests cover JSONL headers/format/ordering/download
alias/Accept negotiation/filters/limits/auth failures, observability query
validation/pagination/RBAC and absence of endpoint/payload secrets. OpenAPI,
architecture invariants, local-development examples, and testing strategy are
synchronized.

## Boundaries

No external log shipping/SIEM integration, audit retention/purge job, audit
update/delete path, or delivery retry/replay mutation API is added; APIs are
read-only bounded views.

## Related architecture

- [ADR 0015: Notification Engine](0015-notification-engine.md)
- [ADR 0021: External Notification Adapters](0021-external-notification-adapters.md)
- [ADR 0028: Delivery Security and Key Rotation](0028-delivery-security-and-key-rotation.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
