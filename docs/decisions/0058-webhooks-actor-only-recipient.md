# ADR 0058: Webhook Delivery When the Actor Is the Only Recipient

- Status: Accepted
- Date: 2026-12-30

## Context

ADR 0054 excludes the event actor from all notification recipients, and ADR
0021 queues external deliveries only when at least one allowed non-actor
recipient remains. That is correct for in-app notifications and email, which
target people, but webhooks target a channel. In a project with one user (or
when the actor is the only recipient who may see the event), matching rules
produced no webhook at all.

## Decision

A webhook delivery is queued when a rule matches and at least one of the rule's
resolved recipients, **the actor included**, passes the same visibility/RBAC
check used for notification recipients at dispatch time.

| Recipients of the rule | In-app and email | Webhook | `recipients` in the webhook |
| --- | --- | --- | --- |
| Only the actor, who may see it | none | one | `[]` |
| The actor and others who may see it | the others | one | the others |
| The actor, who may see it, and others who may not | none | one | `[]` |
| Only others who may see it | the others | one | the others |
| Nobody who may see it, the actor included | none | none | - |
| No user at all (for example an empty team) | none | none | - |

- In-app notifications and email still exclude the actor and are unchanged;
  the actor's email address never receives an email for their own action.
- `recipients` in the webhook payload is always a JSON list, never `null`, and
  never contains the actor. The actor remains visible in `actor_username`.
- Still one webhook per event and enabled endpoint, with the same debounce,
  signature, retries, and visibility filtering. A hidden repository or an actor
  who lost repository access before dispatch never produces a webhook.
- No new setting, rule-schema field, API, or database column is introduced.

## Consequences

- Channel integrations receive events when the acting person is the only
  recipient who may see the event, while personal notification behavior stays
  unchanged.
- The sentence in ADR 0021 that no external delivery is queued when no allowed
  non-actor recipient remains is changed for webhooks by this decision, and the
  actor-exclusion rule in ADR 0054 is amended to keep the actor eligible for
  webhook channel delivery without adding the actor to `recipients`.

## Verification

- Service tests cover every row of the table with in-app, email, and webhook
  assertions together (including an actor with an email address in the
  actor-only rows), `recipients: []` in the raw body, actor loss of access,
  hidden repository actor-recipient filtering, and a one-user project opening a
  pull request that sends one webhook with no in-app notification.
- `scripts/run_production_validation.py` and `scripts/run_real_release_gate.py`
  remain green without loosening checks.
