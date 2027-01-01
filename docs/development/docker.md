# Running Parametron PDM with Docker

Parametron PDM ships a small multi-stage container image for single-node
deployments. The image contains the static `parametron-pdm` server binary plus
`git`, `ca-certificates`, and `tzdata`; SQLite data, bare Git repositories,
local objects, and local key files live under the `/data` volume. The server
binary is the entrypoint, so `backup`, `restore`, and `key` subcommands work
directly through the container.

Only **`linux/amd64`** images are published right now. The server image does
not bundle `parametron-runner`, Engine, or FreeCAD; the runner has its own image
with the runner, Engine, FreeCAD 1.1.4, and a dedicated job user (see
[Runner image](#runner-image) below).

## Pulling and running the published image

The reference [`compose.yaml`](../../compose.yaml) pulls
`ghcr.io/parametron-io/parametron-pdm:0.1.0` by default and keeps its data in
the named volume `parametron-pdm-data`. No secret file is required for a new
server.

1. Pull and start:

   ```bash
   docker compose pull
   docker compose up -d
   docker compose ps
   ```

2. Verify liveness, readiness, and the injected build version:

   ```bash
   curl -fsS http://127.0.0.1:8080/healthz
   curl -fsS http://127.0.0.1:8080/readyz
   ```

   `/healthz` and `/readyz` report `"version":"0.1.0"` for this image and keep
   their existing schemas. The default bind is loopback-only
   (`127.0.0.1:8080:8080`); expose it only through your own secure network
   boundary.

3. Finish the first server setup:

   On a server whose database has no completed setup yet, startup prints a
   one-time setup code block to standard output:

   ```bash
   docker compose logs parametron-pdm | grep -A4 "not set up yet"
   ```

   ```text
   ============================================
     This server is not set up yet.
     Setup code: K7QF-2M9X
     Open Parametron Studio and connect to it.
   ============================================
   ```

   Open Parametron Studio and connect to this server, then complete the setup
   with that code (company, time zone, optional logo, first administrator, and
   project approval default). The code lives only in process memory: restarting
   the server invalidates it and prints a new code while setup is still needed.
   Once setup completes, the marker is persisted and later startups do not print
   a code. `GET /api/v1/setup`, `GET /api/v1/setup/logo`,
   `POST /api/v1/setup/verify`, and `POST /api/v1/setup` are the corresponding
   unauthenticated setup endpoints documented in
   [`api/openapi.yaml`](../../api/openapi.yaml).

   **Optional bootstrap token:** Existing servers that use a break-glass
   bootstrap token keep working unchanged. To enable one on a new or existing
   server, uncomment the bootstrap secret lines in `compose.yaml`, create the
   file (never commit secrets; `/secrets/` is ignored by Git and excluded from
   Docker builds), and point `PDM_BOOTSTRAP_TOKEN_FILE` at it:

   ```bash
   mkdir -p secrets
   chmod 700 secrets
   umask 077
   openssl rand -hex 32 > secrets/bootstrap-token
   sudo chown 10001:10001 secrets/bootstrap-token
   sudo chmod 0400 secrets/bootstrap-token
   ```

   The bootstrap token seeds the persisted break-glass credential on first
   startup only; later rotations persist in the database. Without a bootstrap
   token there is no bootstrap sign-in. Either way the username `admin` is
   reserved and cannot be created or used for the first setup administrator.

   **Secret file permissions:** Outside Docker Swarm, file-based Compose secrets
   are read-only bind mounts that preserve the host file's owner and mode;
   Compose ignores service-level `uid`/`gid`/`mode` on file secrets (those
   long-syntax fields apply to Swarm). The container runs as UID/GID `10001`,
   so secret files must be owned/readable by `10001:10001` with restrictive
   mode, for example:

   ```bash
   sudo chown 10001:10001 secrets/bootstrap-token
   sudo chmod 0400 secrets/bootstrap-token
   ```

   The same ownership/mode rule applies to optional S3 `*_FILE` secrets
   (for example `secrets/pdm_s3_secret_access_key` mounted at
   `/run/secrets/pdm_s3_secret_access_key` with
   `PDM_S3_SECRET_ACCESS_KEY_FILE`):
   `sudo chown 10001:10001 <file> && sudo chmod 0400 <file>`. Own the secret
   files as root or the deployment account with mode `0400`/`0440` as
   appropriate so only the PDM container UID and administrators can read them.
   On a host without passwordless `sudo`, use root or a host account that can
   assign ownership to UID/GID `10001`.

## Building locally

Build an image from the repository with an explicit version (the version,
commit, and build time are injected into `/healthz`, `/readyz`,
`/api/v1/admin/server`, and `parametron_pdm_build_info` on `/metrics`):

```bash
docker build \
  --platform linux/amd64 \
  --build-arg PDM_VERSION=0.1.0 \
  --build-arg PDM_COMMIT=28dec77 \
  --build-arg PDM_BUILT_AT=2026-12-30T10:00:00Z \
  -t parametron-pdm:0.1.0 .

docker run --rm --platform linux/amd64 parametron-pdm:0.1.0 --help
```

To use a local build with Compose, uncomment the `build:` block in
`compose.yaml` and set `PDM_VERSION` there.

The image runs as fixed non-root UID/GID `10001:10001`, owns `/data`, exposes
port `8080`, and declares `VOLUME ["/data"]`. Its `HEALTHCHECK` probes
`http://127.0.0.1:8080/healthz`.

## Storage, single-node rule, and upgrades

PDM supports **single-node SQLite** topology only. `/data` contains `pdm.db`,
`git/<repo-id>.git/`, optional `server-config.git/` (server-wide settings; created
at first save), local `objects/`, and local key files
(`presign.key`, `notification.key`; override paths with
`PDM_PRESIGN_KEY_FILE` / `PDM_NOTIFICATION_KEY_FILE` if needed).

- Keep exactly one `parametron-pdm` container owning a given `/data` volume.
- **Never mount the same `/data` volume into two running PDM containers** (or
  share it over NFS/multi-writer storage); this is unsupported and can corrupt
  SQLite/Git state.
- Back up and verify before upgrades; run `backup` with a compatible PDM
  version and stop PDM before `restore`. Stop the container cleanly (Compose
  sends `SIGTERM`, which PDM handles for graceful shutdown) before maintenance.

## Backup and restore through the image

`backup` can run while the server is running; `restore` is an offline
maintenance operation. Mount the data volume and a host backup directory:

The container runs as UID/GID `10001`; the mounted backup directory must be
writable by that UID (for example `mkdir -p backups && chmod 0777 backups` for
a dedicated host directory, or `chown 10001:10001 backups` where you have
root). Protect the backup directory and copies as sensitive data.

```bash
# Create and verify a backup.
docker run --rm --platform linux/amd64 \
  -v parametron-pdm-data:/data \
  -v "$PWD/backups:/backups" \
  ghcr.io/parametron-io/parametron-pdm:0.1.0 \
  backup create --data-dir /data --out /backups/pdm-$(date +%Y%m%d-%H%M%S)
docker run --rm --platform linux/amd64 \
  -v "$PWD/backups:/backups" \
  ghcr.io/parametron-io/parametron-pdm:0.1.0 \
  backup verify --backup /backups/<backup-dir>

# Offline restore into the volume (stop the PDM container first).
docker compose stop parametron-pdm
docker run --rm --platform linux/amd64 \
  -v parametron-pdm-data:/data \
  -v "$PWD/backups:/backups" \
  ghcr.io/parametron-io/parametron-pdm:0.1.0 \
  restore --backup /backups/<backup-dir> --data-dir /data --force
docker compose start parametron-pdm
```

Backup directories contain database/Git/object data plus `keys/`; treat them
as sensitive secrets and copy them offsite. See the
[Hybrid Backup and Restore Runbook](backup-restore-runbook.md) and the
[Production Operations Runbook](production-operations-runbook.md) for full
verification, schema compatibility, and recovery rules.

## Optional S3/MinIO-compatible object storage

By default PDM uses local object storage under `/data/objects`. SQLite (`pdm.db`)
and bare Git (`git/`) remain on `/data` even when S3 is enabled. Set the
existing `PDM_S3_*` environment variables on the service and mount the secret
access key/session token files under `/run/secrets` (see the commented block in
`compose.yaml`):

- `PDM_OBJECT_STORE=s3`
- `PDM_S3_ENDPOINT`, `PDM_S3_BUCKET`, `PDM_S3_REGION`, `PDM_S3_ACCESS_KEY_ID`
- `PDM_S3_SECRET_ACCESS_KEY_FILE`, optional `PDM_S3_SESSION_TOKEN_FILE`
- Optional `PDM_S3_PATH_STYLE`, `PDM_S3_USE_TLS`, `PDM_S3_TIMEOUT`,
  `PDM_S3_RETRIES`, `PDM_S3_PRESIGN_TTL`

Optional server-wide email uses the same pattern (see the commented block in
`compose.yaml` and
[Server Status and Server-Wide Email](server-status-and-server-email.md)):
`PDM_SMTP_HOST`, `PDM_SMTP_PORT`, `PDM_SMTP_FROM`, `PDM_SMTP_USERNAME`, and
`PDM_SMTP_PASSWORD_FILE` mounted under `/run/secrets` (for example
`/run/secrets/pdm_smtp_password`). Without
`PDM_SMTP_HOST`, email remains not set up. Admin-only status and test routes
are `GET /api/v1/admin/server`, `POST /api/v1/admin/server/storage/test`, and
`POST /api/v1/admin/server/email/test`.

The S3 secret/session token files mounted under `/run/secrets` follow the same
non-Swarm Compose permission rule: make them owned/readable by UID/GID `10001`
(for example `sudo chown 10001:10001 secrets/pdm_s3_secret_access_key && sudo
chmod 0400 secrets/pdm_s3_secret_access_key`).

Pass the same `PDM_*` environment/secret files to `backup`/`restore` when S3
is enabled. See [Object Storage Adapter and Migration](object-storage-migration.md)
for adapter behavior and migration steps.

## Secrets and environment notes

- Never put S3 secret keys, session tokens, or SMTP passwords directly in
  `compose.yaml` or the repository. Optional secrets use
  `PDM_BOOTSTRAP_TOKEN_FILE`, `PDM_RUNNER_TOKEN_FILE` (only if legacy runner
  tokens are enabled), `PDM_PRESIGN_KEY_FILE`, `PDM_NOTIFICATION_KEY_FILE`,
  `PDM_S3_SECRET_ACCESS_KEY_FILE` / `PDM_S3_SESSION_TOKEN_FILE`, and
  `PDM_SMTP_PASSWORD_FILE`.
- Configure the image with `PDM_ADDR` (default `:8080`), `PDM_DATA_DIR`
  (default `/data`), optional `PDM_BACKUP_DIR` (must be outside the data
  folder; `/backups` is pre-created with UID/GID 10001), and other existing
  `PDM_*` variables from the
  [Local Development](local-development.md) and
  [Production Operations Runbook](production-operations-runbook.md) references.
- `parametron-runner` runs separately (its own process/container with the
  Engine and CAD runtime it needs); it is not included in this image.
- Container images are built for `linux/amd64` only for now. No reverse proxy,
  VPN, or Tailscale configuration is bundled.

## Runner image

`ghcr.io/parametron-io/parametron-runner` is a single linux/amd64 image with
the runner, the Engine CLI, `parametron-freecad`, and **exactly FreeCAD 1.1.4**.
`docker/runner-pins.env` pins the Engine/FreeCAD commits and all downloaded
checksums; `Dockerfile.runner` verifies them with SHA-256 during the build.
FreeCAD comes from the official FreeCAD 1.1.4 x86_64 AppImage extracted at
build time: the image download is about 983.6 MB (~938 MiB) and unpacked on
disk it needs about 3.2 GiB (plan that much disk for the image plus the
container writable layer). The image
has no `EXPOSE`, publishes
no port, has no Docker socket mount, and runs the runner as root only so it can
drop every job to the dedicated `parametron-job` user (UID/GID 10002). `/data`
is the root-owned runner state volume; `/work` holds ephemeral job workspaces
outside `/data`. Its healthcheck checks the local runner process, not a port.

### Start

```bash
docker run -d --name parametron-runner --restart unless-stopped \
  -v parametron-runner:/data \
  -e PARAMETRON_SERVER=https://pdm.acme.example \
  -e PARAMETRON_JOIN_KEY=join-k7qf2-m9xr4-tz3hw-8bncp \
  ghcr.io/parametron-io/parametron-runner:0.2.0
```

The container joins the server with the one-time key, runs the FreeCAD smoke
check, and becomes `phase=ready` when the check passes. It needs outbound
access only to the PDM server, plus the file storage (S3/MinIO) when the server
uses S3 mode; signed object URLs go directly between the runner and storage,
never through the PDM server. No incoming port is opened or required.
`PARAMETRON_ALLOW_COMMANDS=true` enables repository `shell` commands and
advertises `shell` in `capabilities`; without it the runner advertises only
`engine`. Keep `--restart unless-stopped` so a runner that stops after
`job_process_cleanup_failed` is restarted and its leftover processes are gone
with the old container; the next job can then pass.

The runner image entrypoint always passes `--exit-on-name-not-found`. If the
server's name, or the file storage name in S3 mode, cannot be resolved for two
minutes without a break, the runner logs that the name is unknown and exits
with an error so Docker's restart policy starts it again with the current DNS
settings (Docker copies `/etc/resolv.conf` only when a container starts, which
can stay stale after a computer restart or a VPN DNS change). Only name-not-found
errors trigger this: a refused connection, closed port, server that is off, or
untrusted certificate keeps retrying as before. The exit never happens while a
job is running, and the flag is off outside the image by default. The runner id,
`/data` volume state, and join key are unchanged, so the restarted runner is the
same runner, including one that exited before its first connection.

### Update, restart, and remove

Restart the same container with `docker restart parametron-runner`. To update,
remove the container and start the new image with the same volume and **no join
key** (no server address is needed either; the saved state carries both the
runner identity and server):

```bash
docker rm -f parametron-runner
docker run -d --name parametron-runner --restart unless-stopped \
  -v parametron-runner:/data \
  -e PARAMETRON_ALLOW_COMMANDS=true \
  ghcr.io/parametron-io/parametron-runner:0.2.1
```

The runner id and name stay the same. Pass the same
`PARAMETRON_ALLOW_COMMANDS` value as before — Studio's update command does so
from the runner's `capabilities` — so repository commands keep working after
the update. `docker stop` ends the runner within 30 seconds; before exiting it
ends the running job's processes and removes its job folder without writing a
terminal completion, and the interrupted job is returned to the server's
waiting queue by stale-runner recovery (or picked by another runner). On every
start, only `<work-dir>/jobs` is emptied so stale job files from a kill or
power cut cannot fill the disk or leak to the next job. Logs are available with
`docker logs -f parametron-runner`; remove everything with
`docker rm -f parametron-runner && docker volume rm parametron-runner`.

To build the runner image locally, run
`docker build -f Dockerfile.runner --platform linux/amd64 ...` with version,
PDM commit, and pinned Engine/FreeCAD commit build args from
`docker/runner-pins.env`, or use the workflow as the reference.

## Published tags and CI

On a `v*` tag push (or a manual `workflow_dispatch` with push enabled), the
`Docker images` GitHub Actions workflow builds and tests **both**
`ghcr.io/parametron-io/parametron-pdm` and
`ghcr.io/parametron-io/parametron-runner` for `linux/amd64` in a
`contents: read` job using the built-in `GITHUB_TOKEN`; only after that passes
does a separate `packages: write` job load the saved tested images artifact and
push the same images with the same version:

- `<version>` and `<major>.<minor>` tags plus `latest` for non-prerelease
  semantic versions (the leading `v` from a git tag is stripped before passing
  the version build arg and before tagging);
- neither image is published if either image fails to build or fails its
  container tests.

Pull requests build the server image when server-image inputs change and the
runner image only when runner-image inputs change (`Dockerfile.runner`,
`docker/**`, `go.mod`/`go.sum`, `cmd/parametron-runner`, `internal/pdm/runner`,
`internal/pdm/model`, `LICENSE`, the runner test script, or the workflow). The
runner image test builds the runner and server images plus a pinned test MinIO
image and runs the real server, MinIO, and runner containers through join,
FreeCAD-ready, real Engine+FreeCAD job, token isolation, no listening port,
restart/update without a key, `docker stop` recovery, cleanup-failure restart,
S3 direct transfer, and `storage_unreachable` checks. The server image smoke
check still verifies non-root UID `10001`, `/healthz` version, `/readyz`,
`/data` persistence across container recreation, `backup` create/verify, and
clean `SIGTERM` shutdown.


## Backups volume

The image creates `/backups` owned by UID/GID 10001 (without setting
`PDM_BACKUP_DIR`, so a bare image run keeps backups unavailable).
`compose.yaml` sets `PDM_BACKUP_DIR=/backups` and mounts the second named volume
`parametron-pdm-backups:/backups` so backup folders survive container
recreation and can be copied off the host. A backup on the same disk does not
protect against disk failure; copy the volume/folder to another computer (see
[docs/development/backup-restore-runbook.md]). To disable server backups, unset
`PDM_BACKUP_DIR`; the server keeps working with the backup task
`unavailable: no_backup_folder`. See
[Backup and Restore Runbook](backup-restore-runbook.md).
