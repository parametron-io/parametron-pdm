# PDM Production Operations Runbook

This runbook is the single operator entry point for deploying, configuring,
securing, monitoring, backing up, restoring, upgrading, and recovering
Parametron PDM in production. It describes only implemented surfaces. Deep
contract details stay with their canonical owners as listed in
[Canonical document ownership](#canonical-document-ownership).

## Supported topology and reference layout

PDM supports **single-node** deployment only:

- exactly one `parametron-pdm` process owns one local data directory containing
  SQLite (`pdm.db`), bare Git (`git/`), local object storage (`objects/` by
  default), and local key files (`presign.key`, `notification.key`);
- object storage may instead use the optional S3/MinIO-compatible adapter
  (SQLite and bare Git stay local);
- multi-instance, active/active, shared-data-directory, network filesystem, or
  multi-writer deployments are rejected (`deployment-mode must be single-node`);
- PDM does not terminate TLS and has no certificate/TLS configuration. Bind it
  to loopback or a private interface behind a TLS-terminating reverse proxy and
  protect `/metrics` at the proxy if it must not be public;
- backup/restore is the offline maintenance/rollback boundary.

Reference single-node layout (root `/` or equivalent package layout):

```text
/usr/local/bin/parametron-pdm          PDM HTTP server + backup/restore/key CLI
/usr/local/bin/parametron-runner       persistent Runner worker
/etc/parametron/pdm.yaml               strict YAML config (mode 0440)
/etc/parametron/secrets/
  bootstrap-token                      optional break-glass token (0440, single line)
  runner-token                         legacy shared token only during migration
/var/lib/parametron-pdm/               owned by service user, mode 0750
  pdm.db                               SQLite database (WAL)
  git/<repo-id>.git/                   bare Git repositories
  objects/<aa>/<sha256>                local object storage (local mode)
  presign.key                          local presign keyring (0600, auto-created)
  notification.key                     notification encryption keyring (0600, auto-created)
/var/backups/parametron-pdm/           verified backup directories + *.audit.jsonl
/var/log/parametron-pdm/               optional service-manager log destination (JSON logs go to stderr)
```

Reference reverse-proxy expectations (TLS proxy to loopback PDM):

```nginx
server {
    listen 443 ssl;
    server_name pdm.example.internal;
    ssl_certificate     /etc/ssl/parametron/pdm.crt;
    ssl_certificate_key /etc/ssl/parametron/pdm.key;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        proxy_read_timeout 300s;
    }

    # Object uploads/downloads in local storage mode: disable body-size cap and
    # request buffering so large CAD files stream directly to PDM.
    location /api/v1/objects/ {
        proxy_pass http://127.0.0.1:8080;
        proxy_set_header Host $host;
        client_max_body_size 0;
        proxy_request_buffering off;
        proxy_read_timeout 300s;
    }

    # SSE notification stream: disable proxy buffering/caching and allow idle reading.
    location = /api/v1/notifications/stream {
        proxy_pass http://127.0.0.1:8080;
        proxy_buffering off;
        proxy_cache off;
        proxy_read_timeout 1h;
        proxy_set_header Connection "";
    }
}
```

PDM per-IP rate limiting keys on the direct socket peer and does **not** trust
`X-Forwarded-For`; behind a reverse proxy all clients share the proxy address.
Prefer proxy-level client-IP rate limiting in that topology, or enable PDM rate
limiting only when clients connect directly.

## Configuration and secrets

Precedence is: **defaults -> strict YAML/JSON config file -> `PDM_*`
environment -> explicit CLI flags**. Config files reject unknown fields and
empty files. Relative key-file paths default to `<data-dir>/presign.key` and
`<data-dir>/notification.key`.

Reference `pdm.yaml` (strict production single-node baseline; S3 and delivery
policy keys are documented in [Object Storage Adapter and Migration](object-storage-migration.md)
and [ADR 0028](../decisions/0028-delivery-security-and-key-rotation.md)):

```yaml
addr: "127.0.0.1:8080"
data_dir: "/var/lib/parametron-pdm"
deployment_mode: "single-node"

# Optional break-glass bootstrap credential seeded on first start only.
# Omit it to configure a fresh server through the printed setup code.
# bootstrap_token_file: "/etc/parametron/secrets/bootstrap-token"
# runner_token_file: "/etc/parametron/secrets/runner-token"  # only when legacy runner mode is enabled
presign_key_file: "/var/lib/parametron-pdm/presign.key"
notification_key_file: "/var/lib/parametron-pdm/notification.key"

# Bounded HTTP server behavior.
read_header_timeout: "10s"
read_timeout: "30s"
write_timeout: "0s"              # 0 preserves SSE streaming
idle_timeout: "120s"
shutdown_timeout: "15s"
max_request_body_bytes: 1048576  # default 1 MiB; max 64 MiB; does not limit PUT /api/v1/objects/{sha256}
rate_limit_per_minute: 0         # 0 disables; >0 requires positive burst
rate_limit_burst: 60
cors_allowed_origins: ["https://studio.example.internal"]

# Local object storage by default; see object storage guide for S3.
object_store: "local"

# Runner lifecycle/recovery.
runner_legacy_token_enabled: false  # strict per-runner credentials for new deployments
runner_stale_after: "90s"
runner_offline_after: "5m"          # must be >= runner_stale_after
job_lease_duration: "30m"
stale_job_policy: "requeue"         # requeue | fail

# External delivery hardening (secure defaults).
webhook_allow_http: false
webhook_allow_private_targets: false
webhook_max_redirects: 0            # 0..5
smtp_allow_insecure: false
# smtp_ca_file: "/etc/ssl/certs/corporate-ca.pem"  # optional custom SMTP CA bundle
smtp_timeout: "20s"

# Optional server-wide email (omit smtp_host to keep email not set up):
# smtp_host: "smtp.acme.example"
# smtp_port: 587
# smtp_from: "parametron@acme.example"
# smtp_username: "parametron"
# smtp_password_file: "/run/secrets/pdm_smtp_password"
```

Environment variables use the `PDM_*` names for config keys, including:
`PDM_CONFIG`, `PDM_ADDR`, `PDM_DATA_DIR`, `PDM_BACKUP_DIR`, `PDM_DEPLOYMENT_MODE`,
`PDM_BOOTSTRAP_TOKEN` / `PDM_BOOTSTRAP_TOKEN_FILE`,
`PDM_RUNNER_TOKEN` / `PDM_RUNNER_TOKEN_FILE`,
`PDM_PRESIGN_KEY_FILE`, `PDM_NOTIFICATION_KEY_FILE`,
`PDM_READ_HEADER_TIMEOUT`, `PDM_READ_TIMEOUT`, `PDM_WRITE_TIMEOUT`,
`PDM_IDLE_TIMEOUT`, `PDM_SHUTDOWN_TIMEOUT`, `PDM_MAX_REQUEST_BODY_BYTES`,
`PDM_RATE_LIMIT_PER_MINUTE`, `PDM_RATE_LIMIT_BURST`,
`PDM_CORS_ALLOWED_ORIGINS`, `PDM_OBJECT_STORE`, `PDM_S3_*`,
`PDM_RUNNER_LEGACY_TOKEN_ENABLED`, `PDM_RUNNER_STALE_AFTER`,
`PDM_RUNNER_OFFLINE_AFTER`, `PDM_JOB_LEASE_DURATION`,
`PDM_STALE_JOB_POLICY`, `PDM_WEBHOOK_ALLOW_HTTP`,
`PDM_WEBHOOK_ALLOW_PRIVATE_TARGETS`, `PDM_WEBHOOK_MAX_REDIRECTS`,
`PDM_SMTP_ALLOW_INSECURE`, `PDM_SMTP_CA_FILE`, `PDM_SMTP_TIMEOUT`,
`PDM_SMTP_HOST`, `PDM_SMTP_PORT`, `PDM_SMTP_FROM`, `PDM_SMTP_USERNAME`,
`PDM_SMTP_PASSWORD_FILE`.
CLI flags use the matching kebab-case names (`--config`, `--addr`,
`--data-dir`, `--bootstrap-token-file`, `--presign-key-file`,
`--notification-key-file`, `--runner-legacy-token-enabled`, `--s3-endpoint`,
`--webhook-allow-http`, `--smtp-ca-file`, ...). Run
`parametron-pdm --help` and `parametron-runner --help` for the complete flag
list.

Secret rules:

- Long-lived tokens and S3 secret/session values support secret files
  (`*_file` config fields, env `*_FILE`, flags `--*-file`) besides direct values.
  Secret files must be regular files containing one non-empty token (max 8 KiB,
  surrounding whitespace trimmed).
- Do not set a direct secret and its secret file in the same source; a
  higher-precedence source replaces lower-precedence values.
- `bootstrap_token_file`/`--bootstrap-token-file` is optional and seeds the
  persisted hashed break-glass credential only when no persisted state exists.
  Later rotations and disables persist across restarts; the startup flag/env
  value is ignored once initialized. Without a bootstrap token there is no
  bootstrap sign-in; a fresh server prints a one-time setup code and is configured
  through `/api/v1/setup*`. The username `admin` is reserved everywhere.
- `runner_token_file` is required only when `runner_legacy_token_enabled: true`.
  Set the legacy flag to `false` after migrating existing runners (new
  deployments can start strict and enroll runners through the admin API).
- When `object_store: s3`, `s3_endpoint`, `s3_bucket`, `s3_access_key_id`, and a
  secret/secret-file are required; see [Object Storage Adapter and Migration](object-storage-migration.md).
- Delivery policy fields are server-level: `webhook_allow_http` and
  `webhook_allow_private_targets` are explicit local-development escape hatches
  and should stay `false` in production; metadata targets remain denied;
  server-wide SMTP (`smtp_host`, `smtp_port`, `smtp_from`, `smtp_username`,
  `smtp_password_file`) is optional and uses `smtp_allow_insecure: false` by
  default. See [Server Status and Server-Wide Email](server-status-and-server-email.md).
  `smtp_allow_insecure` must stay `false`; `smtp_ca_file` must point to a
  readable PEM bundle.

## Initial production deployment

1. **Create the service user, directories, and secrets** (run as root):

   ```bash
   useradd --system --home-dir /var/lib/parametron-pdm --shell /usr/sbin/nologin parametron
   install -d -o parametron -g parametron -m 0750 /var/lib/parametron-pdm /var/lib/parametron-runner
   install -d -o parametron -g parametron -m 0750 /var/backups/parametron-pdm
   install -d -o root -g parametron -m 0750 /etc/parametron /etc/parametron/secrets

   umask 077
   openssl rand -hex 32 > /etc/parametron/secrets/bootstrap-token
   chown root:parametron /etc/parametron/secrets/bootstrap-token
   chmod 0440 /etc/parametron/secrets/bootstrap-token
   ```

   Protect `/etc/parametron/pdm.yaml` as `0440` (for example
   `chown root:parametron`). Key files under the data directory are generated
   by PDM with mode `0600`; back them up as secrets. Ensure the bootstrap token
   file exists across restarts (PDM reads it at every startup even after the
   persisted credential is initialized/disabled; the persisted state wins over
   the startup value).

2. **Build or install the binaries** (from a tagged, release-gated commit):

   ```bash
   cd /path/to/parametron-pdm
   nix develop --command go build -ldflags "-X parametron/internal/pdm/httpapi.Version=<version>" -o ./bin/parametron-pdm ./cmd/parametron-pdm
   nix develop --command go build -o ./bin/parametron-runner ./cmd/parametron-runner
   install -m 0755 ./bin/parametron-pdm /usr/local/bin/parametron-pdm
   install -m 0755 ./bin/parametron-runner /usr/local/bin/parametron-runner
   ```

   Before release, run the real Engine+FreeCAD release gate and bounded
   production validation stages in [Release validation](#release-validation).

3. **Reference PDM service unit** (`/etc/systemd/system/parametron-pdm.service`):

   ```ini
   [Unit]
   Description=Parametron PDM
   After=network-online.target
   Wants=network-online.target

   [Service]
   User=parametron
   Group=parametron
   ExecStart=/usr/local/bin/parametron-pdm --config /etc/parametron/pdm.yaml
   Restart=on-failure
   RestartSec=5s
   TimeoutStopSec=30s
   LimitNOFILE=65536
   NoNewPrivileges=true
   ProtectSystem=strict
   ProtectHome=true
   PrivateTmp=true
   ReadWritePaths=/var/lib/parametron-pdm /var/backups/parametron-pdm

   [Install]
   WantedBy=multi-user.target
   ```

   Start and verify:

   ```bash
   systemctl daemon-reload
   systemctl enable --now parametron-pdm
   curl -fsS http://127.0.0.1:8080/healthz
   curl -fsS http://127.0.0.1:8080/readyz
   journalctl -u parametron-pdm -f
   ```

   `GET /healthz` is process liveness; `GET /readyz` checks the database and
   storage directories (and S3 bucket health in S3 mode) and returns `503`
   when a dependency is unavailable. PDM applies embedded SQLite migrations on
   startup, creates the initial bootstrap user only when a bootstrap token is
   configured, and creates key files. Without a bootstrap token, startup prints
   a one-time setup code block to standard output; complete first setup from
   Studio or the `/api/v1/setup*` endpoints to create the first real instance
   administrator (a migrated or API-created real administrator also sets the
   persistent setup-completed marker).

4. **Create a real instance admin, log in, and disable bootstrap** (or finish
   `/api/v1/setup` with the printed setup code instead; after a real instance
   administrator exists the persistent setup marker prevents setup from
   restarting):

   ```bash
   PDM=http://127.0.0.1:8080
   BOOTSTRAP=$(cat /etc/parametron/secrets/bootstrap-token)

   curl -fsS -X POST -H "Authorization: Bearer $BOOTSTRAP" -H 'Content-Type: application/json' \
     -d '{"username":"pdm-admin","email":"pdm-admin@example.internal","password":"REPLACE_WITH_STRONG_PASSWORD","is_instance_admin":true}' \
     "$PDM/api/v1/users"

   SESSION=$(curl -fsS -X POST -H 'Content-Type: application/json' \
     -d '{"username":"pdm-admin","password":"REPLACE_WITH_STRONG_PASSWORD"}' \
     "$PDM/api/v1/auth/login" | python3 -c 'import json,sys; print(json.load(sys.stdin)["token"])')

   # Issue an API token for automation/Studio; raw token is returned once.
   curl -fsS -X POST -H "Authorization: Bearer $SESSION" -H 'Content-Type: application/json' \
     -d '{"name":"operations"}' "$PDM/api/v1/auth/tokens"
   ```

   Create at least one second normal instance-admin account for recovery before
   disabling the break-glass bootstrap credential:

   ```bash
   curl -fsS -X POST -H "Authorization: Bearer $SESSION" -H 'Content-Type: application/json' \
     -d '{"username":"pdm-admin-2","email":"pdm-admin-2@example.internal","password":"REPLACE_WITH_ANOTHER_STRONG_PASSWORD","is_instance_admin":true}' \
     "$PDM/api/v1/users"

   # Rotate returns a new one-time pdp_boot_ token; storing it replaces the old value.
   curl -fsS -X POST -H "Authorization: Bearer $SESSION" "$PDM/api/v1/auth/bootstrap/rotate"
   # After verifying normal admin login/API token access, disable bootstrap:
   curl -fsS -X POST -H "Authorization: Bearer $SESSION" "$PDM/api/v1/auth/bootstrap/disable"
   ```

   Keep the rotated bootstrap token disabled and stored offline if your policy
   requires break-glass access; do not leave the first-start token active.

5. **Enroll and start the Runner** (strict per-runner credential):

   ```bash
   # Admin enrollment returns {"runner":{...},"credential":{...},"token":"pdp_runner_...","token_type":"Bearer"}.
   curl -fsS -X POST -H "Authorization: Bearer $SESSION" -H 'Content-Type: application/json' \
     -d '{"name":"pdm-runner-1","os":"linux","engine_version":"<installed-engine-version>","adapters":["freecad"],"capabilities":["engine"],"license_slots":1,"scope":"global","label":"prod"}' \
     "$PDM/api/v1/runners"
   ```

   Store the returned token in a root/service-owned environment file, mode
   `0440` (for example `/etc/parametron/secrets/runner.env` containing
   `RUNNER_TOKEN=pdp_runner_...`), and reference it from the service manager
   without putting it in shell history:

   ```ini
   # /etc/systemd/system/parametron-runner.service
   [Unit]
   Description=Parametron PDM Runner
   After=network-online.target parametron-pdm.service
   Wants=parametron-pdm.service

   [Service]
   User=parametron
   Group=parametron
   EnvironmentFile=/etc/parametron/secrets/runner.env
   ExecStart=/usr/local/bin/parametron-runner \
     --pdm-url http://127.0.0.1:8080 \
     --token ${RUNNER_TOKEN} \
     --name pdm-runner-1 \
     --engine-version <installed-engine-version> \
     --adapters freecad \
     --capabilities engine \
     --license-slots 1 \
     --scope global \
     --engine-bin /usr/local/bin/parametron \
     --work-dir /var/lib/parametron-runner
   Restart=on-failure
   RestartSec=5s
   NoNewPrivileges=true
   ProtectSystem=strict
   ProtectHome=true
   PrivateTmp=true
   ReadWritePaths=/var/lib/parametron-runner

   [Install]
   WantedBy=multi-user.target
   ```

   Two runners on one computer without Docker need a separate `--work-dir`
   each, because a runner empties `<work-dir>/jobs` when it starts. Runner
   accepts its bearer token through `--token`; there is no
   `--token-file`/runner env-file parser in `parametron-runner` itself, so the
   service manager must expand the protected environment variable as shown.
   For join-key onboarding (ADR 0059), start `parametron-runner` with
   `PARAMETRON_SERVER` and `PARAMETRON_JOIN_KEY` (plus optional
   `PARAMETRON_ALLOW_COMMANDS=true` to enable `shell` jobs and
   `PARAMETRON_RUNNER_DATA` to override `./runner-data`). The runner stores its
   generated token and state with mode `0600` inside the `0700` data directory,
   checks `storage_origin` (when set) and `parametron-freecad smoke`, and runs
   Engine and shell jobs with a restricted environment. When started as root,
   pass `--job-user <user>` so jobs execute as a non-root user that cannot read
   the data directory or runner environment. In `--job-user` mode the runner
   makes itself the Linux child subreaper and, after each finished job
   (including `setsid`, double-fork, and `env -i` descendants), kills every
   subtree descendant with the job user's UID until none remain, reaping ended
   children with `wait4` on their exact PID before reading results or starting
   the next job; a process of the same user outside the runner's process tree
   is untouched, and cleanup that cannot finish fails the job; in join mode
   with a job user the runner reports that failure and exits with an error so a
   container restart policy restarts it. Without
   `--job-user`, process handling stays process-group kill only and no
   subreaper/tree cleanup is enabled. Job-written files are opened
   non-blockingly through `os.OpenRoot` and must be regular files, so a named
   pipe cannot hang the runner. Legacy `--token` mode remains available with
   unchanged defaults. See
   [ADR 0060](../decisions/0060-runner-job-files-and-process-cleanup.md).

   `--once` runs one register/heartbeat/pick cycle and exits. Engine is invoked
   as `<engine-bin> --project <workspace>/prm.project.json --out <output-dir>`
   inside the job workspace; Runner owns timeouts, process-group cancellation,
   artifact checksums, and upload. See
   [Generic Shell / Container Job Definitions](local-development.md#generic-shell--container-job-definitions)
   for `shell`/`container` capabilities.

6. **Verify the product path** before accepting traffic:
   - `GET /readyz` returns `ready`; `GET /metrics` exposes gauges;
   - create a project/repository and run a small job through the Runner using a
     known fixture; verify `GET /api/v1/jobs/{id}` reports `passed` with
     artifacts and a record package (`GET /api/v1/jobs/{id}/record-package`);
   - create/check out/check in a test file and export the project audit JSONL
     (`GET /api/v1/projects/{project}/audit-events/export`) showing expected
     actions;
   - run a backup + verify into `/var/backups/parametron-pdm/` and configure the
     backup schedule in [Backup scheduling and restore drills](#backup-scheduling-offsite-copies-and-restore-drills).

## Security boundaries and hardening checklist

- **Authentication and sessions:** local accounts use PBKDF2-HMAC-SHA256
  passwords; login returns a 12-hour opaque session token (`pdp_sess_`) and
  self-service API tokens (`pdp_api_`, default 90 days, maximum 366 days).
  Raw tokens are stored only as SHA-256 hashes and returned once; never put
  tokens in URLs, logs, or tickets. `POST /api/v1/auth/logout` revokes the
  current bearer token; `POST /api/v1/users/{id}/disable` revokes all active
  tokens and rejects self/last-admin lockout (`409 self_lockout`).
- **Sign-in waits:** repeated wrong passwords for one account trigger an
  in-memory wait (mapped by user account across username, email and
  `/api/v1/auth/password`; unknown names by lower-cased typed text). The fifth
  counted failure starts a 30 s wait (`429 too_many_sign_ins` with
  `details.retry_after_seconds` and `Retry-After`); each further wrong attempt
  after a wait doubles 60 s / 120 s / 240 s up to 300 s. A correct password or
  15 minutes without an attempt resets it. During the wait the password is not
  checked and the wait does not grow; existing/unknown/deactivated names answer
  the same. The counter is bounded to 4096 in-memory entries and a restart
  clears it. Sessions, API tokens and runners are unaffected; a user who knows
  a name can keep that account waiting at most 5 minutes, and one password
  tried across many names is not covered (use proxy-aware `rate_limit_*` for
  that). See [ADR 0074](../decisions/0074-sign-in-attempt-wait.md).
- **Bootstrap credential:** persisted hashed; rotates (`pdp_boot_`) or
  disables through `/api/v1/auth/bootstrap/rotate|disable` (instance admin
  only). Keep at least two normal instance admins and verify their login before
  disabling bootstrap.
- **Authorization:** every `/api/v1/...` route requires bearer auth. RBAC is
  evaluated in the service layer from the project's compiled `.parametron`
  policy plus workflow narrowing; config repository `.parametron` slug/name/
  archive/delete changes are protected (`409 config_repo_protected`), and
  direct default-branch config check-ins require a config PR
  (`config_repo_pr_required`). See [ADR 0008](../decisions/0008-config-repository-and-policy-compiler.md),
  [ADR 0009](../decisions/0009-declarative-rbac-and-effective-permissions.md),
  [ADR 0013](../decisions/0013-pull-request-lifecycle-and-hybrid-merge.md).
- **Network and HTTP hardening:** bind `addr` to loopback/private interface,
  terminate TLS at the reverse proxy, set exact `cors_allowed_origins` (default
  denies requests with an unlisted `Origin`: `403 cors_origin_not_allowed`),
  bound request bodies (`413 request_too_large`), keep server timeouts and
  `write_timeout: 0` for SSE; enable rate limiting only with proxy awareness
  (`429 rate_limited`; health/readiness/metrics GETs exempt). Protect `/metrics`
  and `/healthz`/`/readyz` at the proxy if required by policy; they are public
  by default. See [ADR 0025](../decisions/0025-production-server-configuration-and-observability.md).
- **External delivery:** webhook destinations default to HTTPS, deny redirects,
  validate DNS/IP at connect time, and deny loopback/private/link-local/
  metadata targets. SMTP defaults to verified TLS (`STARTTLS` required or
  implicit TLS on 465, TLS >= 1.2, hostname verification, optional CA bundle);
  `smtp_allow_insecure` and private-target webhook overrides are development
  escape hatches. Endpoint secrets/config are encrypted with
  `notification.key` and never returned; use
  `GET /api/v1/projects/{project}/notification-outbox` and
  `/notification-deliveries` (project `notifications:manage` or `policy:admin`)
  for redacted failure inspection. See
  [ADR 0021](../decisions/0021-external-notification-adapters.md) and
  [ADR 0028](../decisions/0028-delivery-security-and-key-rotation.md).
- **Keys and backups:** `notification.key` and `presign.key` are local secrets
  (no KMS/HSM integration); rotate atomically with the CLI
  (`parametron-pdm key rotate --notification-key-file ...` /
  `--presign-key-file ...` or `--kind notification|presign --key-file ...`),
  restart PDM, and keep previous keys retained in the keyring. Backups contain
  the key files: treat backup directories and offsite copies as sensitive
  encrypted material and protect them. See
  [ADR 0028](../decisions/0028-delivery-security-and-key-rotation.md).
- **Runner isolation:** run Runner under a dedicated service user; job
  workspaces and shell/container executors run without PDM/runner credentials or
  bare-Git access, with confined paths, process-group timeout/cancellation, and
  allowlisted environment.
- **Audit and redaction:** `audit_events` is append-only at the database layer;
  access logs are structured JSON on stderr without query strings, headers,
  bodies, tokens, or passwords; errors/audit/observability metadata redact
  secrets and URLs. Export project audit evidence with
  `GET /api/v1/projects/{project}/audit-events/export` (`application/x-ndjson`,
  ascending id, `no-store`). See [ADR 0029](../decisions/0029-audit-export-and-delivery-observability.md).
- **Data protection:** protect `/var/lib/parametron-pdm`,
  `/etc/parametron/secrets`, `/etc/parametron/*.yaml`, and backup directories with service-user ownership
  and restrictive modes; never expose the data directory or bare Git over a
  network filesystem.

## Routine operator tasks

### Users, sessions, tokens, and bootstrap

```bash
# List/get/disable/enable users (instance admin).
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/users?limit=50&offset=0"
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/users/2"
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/users/2/disable"
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/users/2/enable"

# Current identity; logout; personal API token issue/list/revoke.
curl -fsS -H "Authorization: Bearer $SESSION" "$PDM/api/v1/auth/me"
curl -fsS -X POST -H "Authorization: Bearer $SESSION" "$PDM/api/v1/auth/logout"
curl -fsS -X POST -H "Authorization: Bearer $SESSION" -H 'Content-Type: application/json' \
  -d '{"name":"studio","expires_at":"2027-03-01T00:00:00Z"}' "$PDM/api/v1/auth/tokens"
curl -fsS -H "Authorization: Bearer $SESSION" "$PDM/api/v1/auth/tokens"
curl -fsS -X DELETE -H "Authorization: Bearer $SESSION" "$PDM/api/v1/auth/tokens/1"

# Project user discovery (owner + concrete team members under visibility/RBAC).
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/users"
```

`expires_at` is optional RFC3339; omit for the 90-day default. Disable a user
immediately when access must be revoked.

### Runner enrollment, credential migration, rotation, and revocation

```bash
# Pre-enroll strict runner (instance admin): response includes one-time "token".
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"pdm-runner-2","os":"linux","engine_version":"<version>","adapters":["freecad"],"capabilities":["engine"],"license_slots":1,"scope":"global"}' \
  "$PDM/api/v1/runners"
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/runners"
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/runners/1"
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/runners/1/credentials"

# Rotate (revokes old active credentials; raw new token returned once).
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"label":"rotated"}' "$PDM/api/v1/runners/1/credentials/rotate"
# Create a runner waiting for a one-time join key (instance admin).
# project_id: null means all projects. Key works for 1 hour and 1 runner.
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"office-runner","project_id":null}' "$PDM/api/v1/runners/join-keys"
# Replace the join key for an existing runner (invalidates old key/credentials and recovers running jobs).
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/runners/1/join-key"
# Request a new runner self-check (heartbeat returns check_requested: true until reported).
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/runners/1/check"

# Revoke all credentials for a runner, or revoke the runner itself.
curl -fsS -X DELETE -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/runners/1/credentials"
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/runners/1/revoke"
```

Credential migration from legacy shared-token mode:

1. Keep `runner_legacy_token_enabled: true` (default) and `runner_token_file`
   configured. On registration each legacy runner receives a one-time
   `runner_token` (`pdp_runner_...`); the bundled worker automatically adopts
   it for heartbeat/pick calls.
2. Optionally rotate credentials through the admin API and move each runner's
   `--token` to its per-runner credential secret.
3. Verify heartbeat/pick with per-runner tokens.
4. Set `runner_legacy_token_enabled: false`, remove `runner_token_file` if
   desired, restart PDM, and confirm the shared token is rejected
   (`invalid_runner_token`).

### Jobs: cancel, retry/requeue, recovery policy

```bash
# Inspect a job (state, attempts, failure, artifacts, normalized record reference).
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/jobs/1"
# Cancel queued/running job; retry failed/canceled job (requeue alias identical).
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"reason":"operator request"}' "$PDM/api/v1/jobs/1/cancel"
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"reason":"retry after fix"}' "$PDM/api/v1/jobs/1/retry"
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"reason":"requeue"}' "$PDM/api/v1/jobs/1/requeue"
```

- Cancel/retry require repository write permission and valid state; terminal
  state violations return `409 invalid_job_state`; both invalidate job tokens,
  clear job artifacts/artifact quota reservations, and audit
  `job.canceled`/`job.requeued`.
- Runner heartbeats age past `runner_stale_after`/`runner_offline_after` into
  `stale`/`offline` (`runner.stale`/`runner.offline` audit); a heartbeat restores
  `online`. The server recovery loop runs every minute: stale/offline/revoked/
  missing-runner running jobs or expired job leases/tokens follow
  `stale_job_policy` (`requeue` increments attempts; `fail` sets deterministic
  failure code) and old tokens immediately fail `401 invalid_job_token`.
  Recovery also releases expired locks, resolves stale prepared check-in intents
  (older than 5 minutes), and runs orphan object GC after 24 hours.
- Record package and normalized records: `GET /api/v1/jobs/{id}/record-package`,
  `GET /api/v1/repos/{repo}/record-packages`, `GET /api/v1/repos/{repo}/records`,
  and `GET /api/v1/projects/{project}/records` (filters include `job_id`,
  `package_id`, `family`, `limit`). See [ADR 0017](../decisions/0017-record-package-ingestion-and-query.md).

### Projects, repositories, archive, delete/retention

```bash
# Update display metadata/visibility (optional fields, at least one required).
curl -fsS -X PATCH -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"name":"Customer A","description":"Production project"}' \
  "$PDM/api/v1/projects/customer-a"
# Archive/unarchive project or repository (read-only freeze).
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/archive"
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/unarchive"
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/repos/part-x/archive"
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/repos/part-x/unarchive"
# Confirmed soft delete (active locks/jobs/open PRs always block; force acknowledges provenance).
curl -fsS -X DELETE -H "Authorization: Bearer $TOKEN" \
  "$PDM/api/v1/projects/customer-a/repos/part-x?confirm=true&force=true"
curl -fsS -X DELETE -H "Authorization: Bearer $TOKEN" \
  "$PDM/api/v1/projects/customer-a?confirm=true&force=true"
```

For visibility ceiling rules, config-repo protection, refusal codes/details,
tombstone slug release, quota accounting, fork/sync provenance, and audit
events, use the canonical
[Project/Repository Lifecycle Operator Runbook](project-repository-lifecycle-runbook.md).
Archive is not deletion: active locks/jobs/PRs remain and normal writes are
blocked until unarchive or explicit deletion. No undelete/purge API or automatic
retention scheduler exists; restore backups for recovery.

### Notifications, webhooks, SMTP, and audit evidence

```bash
# Project webhook/email endpoints (JSON config/secret encrypted at rest; response omits secrets).
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/webhooks"
curl -fsS -X POST -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"slug":"ops-webhook","target_type":"webhook","secret":"REPLACE_WITH_SECRET","config":{"url":"https://hooks.example.internal/pdm","timeout_seconds":15}}' \
  "$PDM/api/v1/projects/customer-a/webhooks"
curl -fsS -X PATCH -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"enabled":false}' "$PDM/api/v1/projects/customer-a/webhooks/ops-webhook"
curl -fsS -X DELETE -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/webhooks/ops-webhook"

# In-app notifications and SSE stream for a user token.
curl -fsS -H "Authorization: Bearer $SESSION" "$PDM/api/v1/notifications?limit=50&offset=0"
curl -fsS -N -H "Authorization: Bearer $SESSION" "$PDM/api/v1/notifications/stream"
curl -fsS -X POST -H "Authorization: Bearer $SESSION" -H 'Content-Type: application/json' \
  -d '{"ids":[1]}' "$PDM/api/v1/notifications/read"

# Redacted delivery observability (project policy:admin or notifications:manage).
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/notification-outbox?limit=50&offset=0"
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/notification-deliveries?limit=50&offset=0"

# Audit query and streaming JSONL export.
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/audit-events?limit=100&offset=0"
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/audit-events/export" -o customer-a-audit.jsonl
```

Email endpoints use `target_type: "email"` with `host`, `port`, `from`,
`username`, `use_tls` (default `true`), optional `timeout_seconds`, and secret
as password. Failed deliveries retry with bounded backoff and become terminal
after 3 attempts; fixing an endpoint does not replay terminal deliveries —
generate a new event/notification after repair. In-app notifications are created
even when external delivery fails. See
[ADR 0021](../decisions/0021-external-notification-adapters.md),
[ADR 0028](../decisions/0028-delivery-security-and-key-rotation.md), and
[ADR 0029](../decisions/0029-audit-export-and-delivery-observability.md).

### Local key rotation

```bash
# Rotate one target at a time; atomic 0600 JSON keyring writes; no key material in output.
parametron-pdm key rotate --notification-key-file /var/lib/parametron-pdm/notification.key
parametron-pdm key rotate --presign-key-file /var/lib/parametron-pdm/presign.key
# Equivalent with explicit kind/path:
parametron-pdm key rotate --kind notification --key-file /var/lib/parametron-pdm/notification.key

# Restart PDM after rotation so the new active key is loaded; old keys are retained.
systemctl restart parametron-pdm
```

Rotation retains previous keys so existing encrypted endpoint values (`v1:`
and prior `v2:<key-id>:`), in-flight presigned URLs, and backups remain usable;
new encryptions/signatures use the new active key. There is no automatic key
pruning, external KMS, or rotation scheduler. Back up the key files (backup
includes them) and verify restore decryption as part of the post-rotation
drill.

### Policy/configuration repository degradation

If a `.parametron` policy commit fails validation/compilation, PDM keeps the
last working compiled policy, records `policy_compile_failed`, and exposes
validation diagnostics with `POST /api/v1/projects/{project}/policy/validate`.
Fix policy changes through the config repository PR flow (direct default-branch
check-in is rejected with `config_repo_pr_required`), inspect audit
`policy_compile_failed`/workflow events, and confirm the degraded state is
cleared after a valid policy release. See
[ADR 0008](../decisions/0008-config-repository-and-policy-compiler.md).

### Storage quota operations

```bash
curl -fsS -H "Authorization: Bearer $TOKEN" "$PDM/api/v1/projects/customer-a/storage-quota"
# Set limit in bytes; null removes the limit.
curl -fsS -X PATCH -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"storage_quota_bytes":10737418240}' "$PDM/api/v1/projects/customer-a/storage-quota"
```

Quota counts distinct digests referenced by non-config repositories (LFS
objects, artifacts, accepted record packages) plus active reservations; config
repos are exempt. The PATCH endpoint requires the server `admin` role; project
owners can read the quota but cannot change it. Over-quota uploads/check-ins/jobs fail deterministically with
`quota_exceeded` and `project.quota_rejected` audit. Soft-deleting repositories
releases quota accounting but does not delete retained bytes; orphan GC only
removes unreferenced objects older than the 24-hour grace. See
[ADR 0018](../decisions/0018-storage-quota-enforcement.md) and
[ADR 0064](../decisions/0064-server-roles-and-limits.md).

## Monitoring, logging, and alerting

PDM writes structured JSON `slog` logs to **stderr** (JSON handler): startup
configuration summary, `http request` access logs (`request_id`, `method`,
matched `route`, `status`, `duration_ms`, `bytes`, `remote_ip`, `user_id` when
authenticated; never query strings, headers, cookies, bodies, tokens, or
passwords), panic recovery, `recovery pass` summaries, and `notification
dispatch pass` summaries. Preserve `X-Request-ID` correlation through the proxy
and collect journald/Docker logs centrally without granting log readers secret
access.

Health and metrics:

- `GET /healthz` — liveness (process); use for restart decisions only.
- `GET /readyz` — readiness (DB ping, data/git directories, S3 bucket in S3
  mode); remove instance from proxy rotation on `503`.
- `GET /metrics` — Prometheus text 0.0.4, public by default; scrape internally
  or restrict at the proxy. Bounded labels (`method`, `route`, `status`) only,
  no secrets/user identities/unbounded paths. Key series:
  - HTTP: `parametron_pdm_build_info`,
    `parametron_pdm_http_in_flight`, `parametron_pdm_http_requests_total`,
    `parametron_pdm_http_request_duration_seconds_sum`,
    `parametron_pdm_http_request_duration_seconds_count`;
  - storage/DB: `parametron_pdm_storage_database_ready`,
    `parametron_pdm_storage_projects`, `parametron_pdm_storage_repositories`,
    `parametron_pdm_storage_checkin_intents_prepared`,
    `parametron_pdm_storage_quota_reservations`,
    `parametron_pdm_backup_last_restore_timestamp_seconds`;
  - locks/jobs: `parametron_pdm_locks_active`, `parametron_pdm_locks_expired`,
    `parametron_pdm_jobs_queued`, `parametron_pdm_jobs_running`,
    `parametron_pdm_jobs_passed`, `parametron_pdm_jobs_failed`,
    `parametron_pdm_jobs_canceled`;
  - notifications: `parametron_pdm_notification_outbox_pending`,
    `parametron_pdm_notification_outbox_dispatched`,
    `parametron_pdm_notification_outbox_failed`,
    `parametron_pdm_notification_deliveries_pending`,
    `parametron_pdm_notification_deliveries_delivered`,
    `parametron_pdm_notification_deliveries_failed`.

Recommended alert signals (thresholds are operational policy):

| Signal | Suggested action |
| --- | --- |
| `/readyz` fails or `parametron_pdm_storage_database_ready == 0` | Page; inspect service logs, disk/permissions, DB integrity; follow service-down recovery. |
| HTTP 5xx ratio / latency increase in `http_requests_total` or duration sum/count | Inspect logs by `request_id`, DB/S3 health, recent changes. |
| `parametron_pdm_jobs_queued` sustained > 0 or oldest queued job age increasing (inspect via API) | Check Runner liveness/heartbeat, capabilities/engine version/adapters/slots, credentials, worker logs. |
| `parametron_pdm_jobs_running` high or `jobs_failed` increasing | Check Runner crashes/leases and failure codes on `GET /api/v1/jobs/{id}`. |
| `parametron_pdm_locks_expired > 0` or `checkin_intents_prepared` sustained > 0 | Confirm recovery loop logs/errors; investigate stuck actors/check-in recovery. |
| `notification_outbox_pending`/`failed` or `deliveries_pending`/`failed` growing | Inspect redacted outbox/delivery APIs; fix webhook/SMTP endpoint or delivery policy; test endpoint. |
| `backup_last_restore_timestamp_seconds` older than drill policy (or 0 on an established install) | Run a restore drill; check backup job/report and audit sidecar. |
| Scheduled backup job failed or `backup verify` fails | Inspect `<backup-dir>.audit.jsonl` stable error code; do not delete old verified backups. |
| `parametron_pdm_storage_quota_reservations` high | Check stale uploads/clients; recovery deletes expired reservations; review quota usage. |

## Backup scheduling, offsite copies, and restore drills

Canonical backup format, verification checks, target safety, `--force` swap
semantics, error codes, S3 flags, and key-file inclusion are owned by the
[Hybrid Backup and Restore Runbook](backup-restore-runbook.md). Operational
requirements:

- **Consistency:** for a strict cross-component snapshot (SQLite + objects +
  Git), quiesce writes (maintenance window) or stop `parametron-pdm` before
  `backup create`. The SQLite snapshot uses `VACUUM INTO`; object/Git reads
  still touch the live data directory. Do not run backup/restore against a
  shared/multi-writer directory.
- **Compatibility:** `backup create` requires the exact current embedded
  migration list (`schema_migrations` equality). Verify/restore accept a backup
  whose migrations are an exact beginning (prefix) of the current list; the next
  normal startup applies the remaining migrations (for example 0.1.0 backups).
  Any other schema difference, including a newer version, is refused
  (`backup_integrity_failed`).
- **Schedule (recommended baseline):** automated daily backup + offsite copy,
  verify every backup immediately after creation, retain at least 14 daily + 4
  weekly verified copies (adjust to RPO/RTO policy), and run a full restore
  drill into a fresh directory at least quarterly and after every upgrade,
  key rotation, or restore incident. Keep one verified copy outside the host.
- **Security:** backup directories and offsite copies contain `keys/` key files
  and full database/audit/objects. Encrypt offsite copies at rest, restrict
  access to the backup service account, and never place backups inside the data
  directory.

Reference scheduled backup wrapper (`/usr/local/sbin/pdm-backup.sh`):

```bash
#!/usr/bin/env bash
set -euo pipefail
DATA_DIR=/var/lib/parametron-pdm
BACKUP_ROOT=/var/backups/parametron-pdm
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
OUT="${BACKUP_ROOT}/${STAMP}"

# Optional strict snapshot: stop service before create, restart after verify.
# systemctl stop parametron-pdm

umask 077
parametron-pdm backup create --data-dir "${DATA_DIR}" --out "${OUT}"
parametron-pdm backup verify --backup "${OUT}"

# Sync the verified directory and its audit sidecar to encrypted offsite storage
# using the site's backup transport (restic/rclone/encrypted rsync target), e.g.:
# restic backup --repo "$OFFSITE_REPO" "${OUT}" "${OUT}.audit.jsonl"

# Apply local retention only after offsite confirmation; never delete the only
# verified copy. Example: keep newest N verified backups.
```

Install it under a systemd timer (or cron) owned by the backup/service account,
and monitor exit status plus `<out>.audit.jsonl` (`backup.created` vs
`backup.failed`) and offsite sync status. If S3 object storage is used, pass the
same `--object-store s3`/`--s3-*` flags or `PDM_*` env/secret files to backup
and restore; see [Object Storage Adapter and Migration](object-storage-migration.md).

### Restore drill procedure

1. Select the latest verified backup; run
   `parametron-pdm backup verify --backup <dir>` and confirm
   `{"valid":true,...}`.
2. Restore into a **fresh** directory on separate disk/port or a maintenance
   host:

   ```bash
   DRILL=/var/lib/parametron-pdm-restore-drill
   parametron-pdm restore --backup <backup-dir> --data-dir "$DRILL"
   ```

   Restore verifies the backup completely, builds/verifies staging state, leaves
   failed targets untouched, and appends `restore.completed` to the restored DB
   audit. Do not target a non-empty directory without explicit `--force` (it
   swaps the previous directory aside and removes it on success).
3. Start a drill PDM on a different loopback port with the restored data
   directory and config (change `addr`, data dir, and secrets/keys as needed);
   check `/readyz`, `/healthz`, `/metrics`, repository tree/history reads,
   artifact/record queries, webhook endpoint management, fork/sync state, and
   `GET /api/v1/projects/{project}/audit-events/export`.
4. Record the drill result (backup timestamp/inventory hash, restore duration,
   checks, operator). Tear down the drill instance afterward; never run two PDM
   instances against the same data directory.

## Upgrades, migrations, and rollback

PDM applies embedded SQLite migrations automatically at startup
(`db.Migrate(ctx)`); migrations are forward-only (no down migrations).
Upgrade/backup/key-rotation validation is covered by the opt-in stage
`PARAMETRON_UPGRADE_VALIDATION=1` in [Production Validation Targets](production-validation.md)
(legacy 0001 and pre-final 0018 snapshots migrate to current schema, schema
mismatch backup refusal, upgraded snapshot backup/verify/restore, legacy/rotated
keyring continuity).

Pre-upgrade checklist:

1. Read release notes/commit range; confirm the target release passed the real
   Engine+FreeCAD release gate and production validation stages.
2. Take a **verified** pre-upgrade backup with the current binary:
   `parametron-pdm backup create --data-dir ... --out ...` then
   `parametron-pdm backup verify --backup ...`, and copy it offsite.
3. Preserve the previous binary/package, config file, and secrets; decide the
   maintenance window (single-node; no mixed-version processes; clients and
   Runner will be unavailable while stopped).
4. Stop clients/jobs writers; drain or accept active jobs/locks and confirm no
   active work you cannot lose. Stop `parametron-pdm` cleanly
   (`systemctl stop parametron-pdm`) and verify the process exited (graceful
   shutdown timeout 15s).

Upgrade procedure:

1. Install the new `parametron-pdm` binary (and Runner binary when upgraded).
2. Start PDM against the existing data directory; startup runs migrations and
   opens keys (`systemctl start parametron-pdm`). If startup fails, **do not keep
   writing**; go to rollback.
3. Verify `GET /healthz`, `GET /readyz` (must be `ready`), `GET /metrics`, logs
   for migration/startup errors, and API smoke checks (auth/me, list projects,
   read a repository tree, query a record package, audit export).
4. Update/restart Runner if the Runner binary changed; verify heartbeat/pick
   and a test job with real Engine/FreeCAD where applicable.
5. Take a post-upgrade verified backup with the new version and copy offsite.
   Rotate keys (`parametron-pdm key rotate ...`), restart, and re-run a restore
   drill when keys or migrations changed.

Rollback / failure path:

- **New binary fails before accepting writes or before startup migration
  succeeds:** stop the new process, restore the pre-upgrade verified backup to
  a fresh directory (or stop target and use explicit `--force` swap), start the
  previous binary against the restored data directory, verify `/readyz` and
  smoke checks, then investigate the failed upgrade with logs/harness evidence.
- **Failure discovered after the new version has served writes:** do not run
  the old binary against a database migrated by the new version (schema
  compatibility is not supported). Stop the new process, restore the **latest
  verified backup** (pre-upgrade or a post-upgrade backup made by the new
  version if you accept new state), and start a compatible binary. Cross-version
  backup restore is refused by design (`backup_integrity_failed` migration
  mismatch); keep the matching binary/version alongside each backup retention
  window.
- If a restore fails/corrupt backup: the target remains untouched and staging
  is cleaned; inspect `<parent>/.<target>.restore-audit.jsonl` for
  `restore.failed` stable code, choose another verified backup, and retry.
  Never patch `audit_events` or hand-edit `schema_migrations`.

## Release validation

Before publishing a PDM release, run in the repository Nix environment:

```bash
# Hermetic unit/integration suite.
nix develop --command go vet ./...
nix develop --command go test ./...

# Real Engine CLI + parametron-freecad/FreeCAD 1.1.4 release gate.
nix develop --command python3 scripts/run_real_release_gate.py \
  --engine-repo ../parametron-engine \
  --freecad-repo ../parametron-freecad \
  --workspace /tmp/parametron-pdm-release-gate \
  --report /tmp/parametron-pdm-release-gate/release-gate-report.json

# Bounded load/soak, failure-injection, and upgrade/backup/key-rotation stages.
nix develop --command python3 scripts/run_production_validation.py \
  --stage all \
  --workspace /tmp/parametron-pdm-production-validation \
  --report /tmp/parametron-pdm-production-validation/production-validation-report.json
```

The release gate is opt-in and fails explicitly when prerequisites are absent;
see the [Release Gate Guide](release-gate.md) for required sibling checkouts,
FreeCAD 1.1.4 smoke validation, canonical fixture/LFS checks, report schema, and
non-claims. The validation stages are documented with bounded
`PARAMETRON_LOAD_*` knobs, failure-injection coverage, migration/key-ring
coverage, and CI wiring in [Production Validation Targets](production-validation.md).
CI workflows: `.github/workflows/test-suite.yml` (hermetic default),
`.github/workflows/release-gate.yml` (dispatch, `v*` tags, `release-gate`
label), and `.github/workflows/production-validation.yml` (dispatch, weekly
schedule, `production-validation` label).

## Incident recovery playbooks

### Service down / not ready / startup errors

1. Check `systemctl status parametron-pdm` and JSON logs on stderr for the
   startup error (config validation, missing secret file, DB open/migrate, key
   file, port bind, data directory permissions).
2. Check `GET /healthz` vs `GET /readyz`: liveness passing but readiness `503`
   indicates database/storage dependency failure (or S3 bucket in S3 mode).
3. Check disk space (`df -h` on data/object/backup filesystems), file
   ownership/modes, and that no second PDM process or shared filesystem writer
   is running (single-node only).
4. Fix the cause and restart. If `pdm.db` is corrupted, do not keep restarting
   against it: follow **Corrupted database/object** below.

### Disk space exhaustion / full filesystem / write failures

Symptoms: `413`/`500` uploads, `backup_write_failed`, log/SQLite errors,
`no space left on device`, failed artifact uploads. Actions:

1. Stop clients or put PDM in maintenance; stop `parametron-pdm` if writes
   cannot be paused safely.
2. Free space safely: remove only disposable logs/temp files, **never** delete
   `git/`, `objects/`, `pdm.db`, key files, or retained tombstone rows; orphan
   GC is automatic only for unreferenced objects older than 24 hours after
   recovery passes. Soft-deleted projects/repositories retain data by contract.
3. Verify existing backups are on another filesystem and verified; if a backup
   failed (`backup.failed` sidecar with `backup_write_failed` /
   `backup_object_missing`), fix space/permissions, remove only the empty/partial
   backup destination if creation refused it, and re-run `backup create` +
   `backup verify`.
4. If the data filesystem was damaged, restore the latest verified backup to a
   fresh directory on healthy storage and switch the service (see **Restore**
   below).

### Corrupted database or object / failed or interrupted restore

- `backup verify` catches manifest/inventory/database (`integrity_check`,
  foreign keys, exact-prefix migrations/row counts), object digest/size, Git
  inventory/fsck/refs, key corruption, and reference failures with stable
  `backup_*` codes. Treat any failed verify as **no backup**: use an older
  verified copy and offsite copy.
- `backup create` on a corrupt source object/database fails explicitly
  (`backup_object_corrupt`, `backup_database_corrupt`/`snapshot_failed`) without
  mutating source or promoting a partial backup; fix/replace the source from
  verified backup, or migrate to new storage and restore fresh.
- Failed restores leave the target untouched, clean staging, and write
  `restore.failed` to `<parent>/.<target>.restore-audit.jsonl`. Retry with a
  known-good verified backup; never start PDM on a half-restored or corrupted
  directory. If the backup object/manifest is corrupt, select another verified
  backup and check offsite integrity.

### Runner crashed / offline / jobs stuck or stale

1. Inspect `GET /api/v1/runners` / `GET /api/v1/runners/{id}` and `GET
   /api/v1/jobs/{id}`; check Runner service logs and host resources (work-dir
   space/permissions, Engine/FreeCAD availability).
2. Restart Runner; heartbeat returns it to `online` (`runner.online` audit).
   If credentials are lost/rotated, rotate with
   `POST /api/v1/runners/{id}/credentials/rotate` and update the Runner secret;
   if compromised, revoke credentials/runner and enroll replacement.
3. For stuck `running` jobs, recovery runs every minute based on
   `runner_stale_after`/`runner_offline_after`/`job_lease_duration` and
   `stale_job_policy`: requeue creates a new attempt (old job token invalid);
   fail marks deterministic failure and requires operator retry. You can
   proactively `POST /api/v1/jobs/{id}/cancel` then
   `POST /api/v1/jobs/{id}/retry` after fixing the cause. Inspect failure codes
   and artifacts; never reuse old job tokens.

### Locks expired / check-in intents stuck / quota reservations

The background recovery loop runs every minute: releases expired locks
(`repo.lock_expired`), resolves prepared check-in intents older than 5 minutes
(commits when the Git commit exists, marks failed otherwise), deletes expired
quota reservations, and removes unreferenced objects older than 24 hours. Check
`recovery pass` logs and `parametron_pdm_locks_expired` /
`checkin_intents_prepared` / `storage_quota_reservations`. Persistent prepared
intents or expired locks indicate a recovery loop/SQLite issue; inspect logs and
DB health. Do not manually mutate `audit_events`; lock/intent state should be
resolved through recovery/API operations, and orphan GC grace protects active
uploads.

### Authentication lockout / bootstrap disabled

- Sessions expire after 12 hours; API tokens have explicit/default expiry and
  can be revoked by user/instance admin. Disabling a user revokes active tokens
  immediately; enable restores login (new login required).
- If a sign-in is paused, wait for the `Retry-After` seconds or use an
  existing session/API token; restarting the server clears the in-memory
  counter if an operator confirms the pause is stale. Do not create password
  reset loops for locked accounts.
- Keep two normal instance admins and verify login before disabling bootstrap.
  If bootstrap was disabled and all admin credentials are lost, use the
  documented backup/restore path: restore a verified backup from a state with a
  usable admin account into a fresh data directory (or coordinate controlled
  maintenance per your policy) — do not edit password hashes/tokens or
  `bootstrap_credentials` in place. If bootstrap is still enabled/rotated,
  retrieve the stored one-time `pdp_boot_` token from your secret store and use
  it with `POST /api/v1/users` / auth flows.

### Webhook/SMTP delivery backlog or security policy failures

1. Query redacted observability endpoints
   `GET /api/v1/projects/{project}/notification-outbox` and
   `/notification-deliveries` (filter by status/event/endpoint; links point to
   audit events) and `/metrics` outbox/delivery gauges.
2. Failure codes identify the class: `webhook_target_denied` /
   `webhook_redirect_*` / `webhook_scheme_not_allowed` (egress policy or URL
   fix), `webhook_dns_failed`/`webhook_timeout`/`webhook_connection_failed`/
   `webhook_tls_failed` (network/DNS/TLS), `smtp_tls_required`/`smtp_tls_failed`/
   `smtp_config_invalid`/`smtp_*` (TLS/credentials/connectivity). Endpoint
   config/secrets are encrypted and never exposed; update them via
   `PATCH /api/v1/projects/{project}/webhooks/{slug}` (re-encrypts with active
   key) and test with a harmless event.
3. In-app notifications are unaffected; failed external deliveries retry with
   backoff and become terminal after 3 attempts. After fixing endpoint/policy,
   generate a new event to verify delivery. Keep production webhook overrides
   disabled; metadata targets remain denied. See
   [ADR 0028](../decisions/0028-delivery-security-and-key-rotation.md).

### Key rotation or lost key risk

Rotate with `parametron-pdm key rotate ...`, restart PDM, and confirm new
endpoint writes encrypt with `v2:<new-key-id>:` while old values/URLs still work
(retained previous keys). If a key file is lost or corrupted, restore the key
file from backup (backups include `keys/`); without a retained key, encrypted
endpoint configs/secrets cannot be decrypted and must be recreated, and
presigned URLs signed only by a lost key become invalid. Never rotate by
deleting the key file: always use the CLI so previous keys are retained.

### Policy compile degraded / config repository protection

Use `POST /api/v1/projects/{project}/policy/validate` and audit/search logs for
`policy_compile_failed`; the last working compiled policy remains active. Fix
the `.parametron` policy through the config PR flow (config default-branch
direct check-in is refused `config_repo_pr_required`). Config repository
rename/archive/delete/force deletion are protected; use normal project
lifecycle with confirmation and provenance rules.

### Soft-delete recovery / accidental deletion

Deleted projects/repositories are retained tombstones (rows, Git, objects,
records, audit) with slugs renamed `deleted-<id>` and no undelete/purge API.
Recover by restoring a verified backup into a fresh data directory and switching
the service; retained tombstones in backups preserve provenance/fork markers.
Quota is released for deleted repos immediately, but reclaiming disk requires an
explicit operator retention/purge decision outside the API — never hand-delete
objects referenced by tombstones.

## Routine operations checklist

| Cadence | Checks |
| --- | --- |
| Continuous | Scrape `/metrics`; alert on `/readyz` failure, 5xx/latency, job/outbox/delivery growth, backup/restore staleness; monitor service stderr logs. |
| Daily | Review failed jobs/queued backlog, expired locks/prepared intents, notification delivery failures; confirm scheduled backup + offsite copy succeeded and verified. |
| Weekly | Run `parametron-pdm backup verify` on newest copies; review admin/users/tokens/runner credentials; review audit export anomalies and config-repo policy health. |
| Monthly | Rotate personal/automation tokens and runner credentials per policy; review CORS/rate-limit/proxy/TLS settings, secrets permissions, and disk capacity; test webhook/SMTP endpoints. |
| Quarterly / after upgrade, key rotation, or restore incident | Full restore drill into a fresh dir; verify `restore.completed`, Git fsck/head, object digest, keyring decryption, and smoke API checks; record evidence. |
| Before every release/upgrade | Hermetic suite, real Engine+FreeCAD release gate, bounded production validation stages; verified pre-upgrade backup/offsite copy. |

## Canonical document ownership

| Fact/subsystem | Canonical owner |
| --- | --- |
| Product system flow, repository boundaries, PDM design manifest | `parametron-docs`: [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md), [System Overview](https://github.com/parametron-io/parametron-docs/blob/main/docs/architecture/system-overview.md), [Repository Boundaries](https://github.com/parametron-io/parametron-docs/blob/main/docs/architecture/repo-boundaries.md) |
| Repository-local invariants and security boundaries | [Architecture and Invariants](architecture.md) |
| Local build/run, complete config examples, endpoint workflows | [Local Development](local-development.md) |
| Test layers, default/opt-in verification commands | [Testing Strategy](testing-strategy.md) |
| Hybrid backup format, verification, target safety, error codes, S3 backup/restore | [Hybrid Backup and Restore Runbook](backup-restore-runbook.md) |
| S3/MinIO configuration and local/remote object migration | [Object Storage Adapter and Migration](object-storage-migration.md) |
| Project/repository rename, archive, delete/retention details | [Project/Repository Lifecycle Operator Runbook](project-repository-lifecycle-runbook.md) |
| Real Engine+FreeCAD release gate prerequisites, report schema, non-claims | [Release Gate Guide](release-gate.md) |
| Opt-in load/soak, failure-injection, upgrade validation stages and CI | [Production Validation Targets](production-validation.md) |
| Production server config, topology, middleware, observability | [ADR 0025](../decisions/0025-production-server-configuration-and-observability.md) |
| User auth, sessions, API tokens, bootstrap lifecycle | [ADR 0024](../decisions/0024-production-user-authentication.md) |
| Runner credentials, lifecycle, cancel/retry/stale recovery | [ADR 0027](../decisions/0027-runner-credentials-and-job-lifecycle.md) |
| Webhook/SMTP security and key rotation | [ADR 0028](../decisions/0028-delivery-security-and-key-rotation.md) |
| Audit JSONL export and delivery observability | [ADR 0029](../decisions/0029-audit-export-and-delivery-observability.md) |
| S3 object storage adapter | [ADR 0026](../decisions/0026-s3-object-storage-adapter.md) |
| WorkItem attachments, read-only browsing, lifecycle, release gate, validation decisions | [ADR 0030](../decisions/0030-workitem-attachments.md), [ADR 0031](../decisions/0031-read-only-repository-browsing.md), [ADR 0032](../decisions/0032-project-repository-lifecycle.md), [ADR 0033](../decisions/0033-real-engine-freecad-release-gate.md), [ADR 0034](../decisions/0034-bounded-opt-in-production-validation-stages.md) |
| Full documentation index | [Documentation Map](docs-map.md) |
