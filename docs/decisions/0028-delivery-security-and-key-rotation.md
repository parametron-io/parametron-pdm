# ADR 0028: Webhook/SMTP Delivery Security and Local Key Rotation

- Status: Accepted
- Date: 2026-12-27

## Context

Task #50 closes external-delivery and secret-key security gaps: webhook SSRF/egress
policy, verified SMTP TLS with configurable trust/timeouts, and local rotation
for `notification.key` and `presign.key` while keeping existing encrypted values,
presigned URLs, and backup/restore compatible.

## Decision

### Webhook egress and URL policy

Configuration (`webhook_allow_http` default `false`, `webhook_allow_private_targets`
default `false`, `webhook_max_redirects` default `0`, range `0..5`) via config
file, `PDM_WEBHOOK_*` env, and flags.

- Webhook endpoint config (`url`, optional `timeout_seconds` 1..300) is validated
  on create/update and re-validated at delivery time:
  - absolute URL length <=2048; scheme must be `http`/`https` (`http` only when
    `webhook_allow_http=true`); userinfo and fragments are rejected; invalid ports
    rejected;
  - loopback (`127/8`, `::1`, mapped forms), RFC1918/ULA private, link-local,
    unspecified, multicast, CGNAT (`100.64/10`), benchmark (`198.18/15`), and
    `localhost`/`.localhost` hosts are denied by default; `webhook_allow_private_targets=true`
    explicitly allows loopback/private/link-local for local/dev targets, but
    cloud metadata targets (`169.254.169.254`, `169.254.170.2`, `fd00:ec2::254`,
    `metadata.google.internal`, `metadata.goog`, `metadata.azure.internal`,
    `instance-data`, etc.) and unspecified/multicast addresses remain denied.
- Default HTTP transport disables proxy environment use, resolves the hostname
  with context, filters resolved IPs against the policy, dials an allowed IP
  directly (pinning resolution at connect time to prevent DNS rebinding),
  enforces TLS >=1.2 with normal certificate verification, applies request
  timeout and response-header timeout, bounds response body reads, and closes
  idle connections.
- Redirects are denied by default. When `webhook_max_redirects>0`, the redirect
  chain is bounded and every redirect target is re-validated against the policy
  (scheme/host/metadata/private rules) before following; redirect errors map to
  `webhook_redirect_denied`/`webhook_redirect_limit`.
- Deterministic failure classification (`NotificationDeliveryError` codes):
  `webhook_url_invalid`, `webhook_scheme_not_allowed`, `webhook_target_denied`,
  `webhook_dns_failed`, `webhook_redirect_denied`, `webhook_redirect_limit`,
  `webhook_tls_failed`, `webhook_timeout`, `webhook_connection_failed`.
  Policy/security/redirect/DNS failures are terminal for that delivery; timeout
  and connection errors retain existing retry behavior. Audit failure metadata
  includes `failureCode` (when classified) and sanitized `error`; secrets, URLs,
  and hostnames are redacted/absent. Delivery failures never block in-app
  notification creation or other endpoints.
- Injected `WebhookTransport` implementations (tests/fakes) remain supported;
  service-level URL policy validation still runs before transport invocation.

### SMTP TLS policy

Configuration: `smtp_allow_insecure` default `false`, `smtp_ca_file` optional PEM
CA bundle (validated at startup), `smtp_timeout` default 20s; email endpoint
config allows `host`, `port`, `from`, `username`, `use_tls` (default `true`),
and optional `timeout_seconds` (1..300).

- `use_tls=true` is the default and is normalized into stored config.
  `use_tls=false` is rejected at endpoint validation unless
  `smtp_allow_insecure=true` (explicit development override); stored insecure
  endpoints also fail closed at delivery (`smtp_insecure_transport_denied`) if
  the policy is later tightened.
- Transport enforces verified TLS: port 465 uses implicit TLS handshake; other
  ports require the server to advertise `STARTTLS` (`smtp_tls_required` otherwise)
  and fail TLS handshake/verification deterministically (`smtp_tls_failed`).
  TLS config always sets `ServerName` to the SMTP host, `MinVersion` TLS 1.2,
  and never sets `InsecureSkipVerify`; trust uses system roots plus optional
  `smtp_ca_file` bundle. Timeouts bound dial, handshake, and full send
  (`smtp_timeout`, overridden by endpoint `timeout_seconds`).
- Error classification includes `smtp_config_invalid`, `smtp_connection_failed`,
  `smtp_tls_required`, `smtp_tls_failed`, `smtp_timeout`, `smtp_auth_failed`,
  `smtp_handshake_failed`, `smtp_sender_rejected`, `smtp_recipient_rejected`,
  `smtp_data_failed`, `smtp_insecure_transport_denied`. Audit metadata records
  `failureCode` where classified; credentials, host, sender, username, recipient,
  and body are never leaked in error/audit metadata.

### Local keyring and rotation

- `notification.key` and `presign.key` accept the existing 32-byte hex files and
  a new versioned JSON keyring format:
  `{"version":1,"current":"<key-id>","keys":[{"id":"...","key":"<hex>","created_at":"...","retired_at":"..."}]}`
  with key IDs `kid-<16 hex>` (SHA-256 fingerprint prefix) and legacy hex files
  loaded as ID `legacy`. Files remain mode 0600; writes are atomic
  (temp+fsync+rename).
- Notification encryption: legacy/`legacy`-only keyrings keep the existing
  `v1:<nonce|ciphertext>` envelope so existing data/tests remain valid; rotated
  keyrings write `v2:<keyID>:<nonce|ciphertext>`. Decryption of `v1` tries the
  active key and all retained previous keys; `v2` decrypts with its embedded key
  ID. Rotation retains all previous keys so existing endpoint config/secrets
  remain decryptable; updating config re-encrypts it with the new active key.
- Presigned URLs keep the existing `expires`/`signature` format: new URLs are
  signed with the active key, verification accepts any retained key, so URLs
  issued before rotation remain valid during overlap.
- Rotation CLI (no network, no key material in output):
  `parametron-pdm key rotate --notification-key-file PATH`,
  `parametron-pdm key rotate --presign-key-file PATH`, or
  `parametron-pdm key rotate --kind notification|presign --key-file PATH`.
  Output JSON reports kind, path, previous/current key IDs, key count, and
  timestamp.
- Backup/restore copies key files byte-for-byte; restored services load the
  same keyrings and decrypt both legacy v1 and rotated v2 endpoint values.
  Existing legacy hex files rotate in place to JSON keyrings retaining the
  legacy key entry.

## Configuration summary

Added config fields/env/flags: `webhook_allow_http`,
`webhook_allow_private_targets`, `webhook_max_redirects`,
`smtp_allow_insecure`, `smtp_ca_file`, `smtp_timeout` (with
`PDM_WEBHOOK_ALLOW_HTTP`, `PDM_WEBHOOK_ALLOW_PRIVATE_TARGETS`,
`PDM_WEBHOOK_MAX_REDIRECTS`, `PDM_SMTP_ALLOW_INSECURE`, `PDM_SMTP_CA_FILE`,
`PDM_SMTP_TIMEOUT`). Validation rejects redirect bounds outside 0..5 and
non-positive SMTP timeout.

## Tests and documentation

Local fake HTTP/HTTPS/SMTP servers and cert generation test URL policy,
SSRF/private/metadata rejection and overrides, redirect deny/allow/revalidation,
DNS failure, timeout, TLS verification, SMTP STARTTLS requirement/CA trust/
hostname verification/timeout, endpoint validation/insecure-default rejection
and delivery fail-closed behavior, in-app isolation and audit redaction. Keyring
tests cover legacy hex compatibility, v1/v2 envelopes, rotation, CLI validation,
presigner rotation verification, and service/backup/restore rotation
compatibility. OpenAPI/doc updates record policy fields and rotation commands.

## Consequences

Production deployments reject unsafe webhook targets/redirects and insecure
SMTP defaults by default, expose deterministic failure classifications without
leaking secrets, and can rotate local keys without losing encrypted endpoints,
in-flight presigned URLs, or backups.

## Boundaries

No provider-specific webhook/email adapters, hosted email services, external
KMS/HSM integration, automatic pruning of retained old keys, or background key
rotation schedulers are added. `smtp_allow_insecure` and private-target webhook
overrides are explicit local-development escape hatches and should not be
enabled in production.

## Related architecture

- [ADR 0021: External Notification Adapters](0021-external-notification-adapters.md)
- [ADR 0023: Hybrid Backup and Restore](0023-hybrid-backup-restore.md)
- [ADR 0025: Production Server Configuration and Observability](0025-production-server-configuration-and-observability.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
