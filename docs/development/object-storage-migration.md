# Object Storage Adapter and Local/Remote Migration

PDM supports two object storage backends behind the same `objstore.Store`
contract:

- **`local` (default):** content-addressed files under
  `<data-dir>/objects/<aa>/<sha256>`; PDM presigned URLs point at the PDM API
  `/api/v1/objects/{sha256}` endpoints.
- **`s3`:** S3/MinIO-compatible object storage with content-addressed keys
  `<aa>/<sha256>` in a configured bucket; PDM returns direct SigV4 presigned
  PUT/GET URLs in `upload_url` / `download_url` fields while API shapes stay
  unchanged.

See [ADR 0026](../decisions/0026-s3-object-storage-adapter.md) for design and
limitations.

## Configuration

Configuration precedence remains defaults -> config file -> `PDM_*` env ->
explicit flags. Keep credentials in secret files (recommended) or env; never
commit them to config files or command histories.

```yaml
object_store: "s3"
s3_endpoint: "https://minio.example.internal:9000"   # or "minio.example.internal:9000" with s3_use_tls
s3_bucket: "parametron-pdm-objects"
s3_region: "us-east-1"
s3_access_key_id: "pdm-access-key"
s3_secret_access_key_file: "/run/secrets/pdm-s3-secret"
# optional STS/session credentials:
# s3_session_token_file: "/run/secrets/pdm-s3-session-token"
s3_path_style: true       # MinIO/local fake typically path-style; false uses virtual-hosted style
s3_use_tls: true          # used when s3_endpoint has no scheme
s3_timeout: "30s"
s3_retries: 3
s3_presign_ttl: "15m"     # max 7 days
```

Equivalent environment variables: `PDM_OBJECT_STORE`, `PDM_S3_ENDPOINT`,
`PDM_S3_BUCKET`, `PDM_S3_REGION`, `PDM_S3_ACCESS_KEY_ID`,
`PDM_S3_SECRET_ACCESS_KEY` / `PDM_S3_SECRET_ACCESS_KEY_FILE`,
`PDM_S3_SESSION_TOKEN` / `PDM_S3_SESSION_TOKEN_FILE`, `PDM_S3_PATH_STYLE`,
`PDM_S3_USE_TLS`, `PDM_S3_TIMEOUT`, `PDM_S3_RETRIES`, `PDM_S3_PRESIGN_TTL`.
Flags use the same names prefixed with `--` (for example
`--object-store s3 --s3-endpoint ... --s3-bucket ... --s3-secret-access-key-file ...`).

Secret rules:

- Secret files must be regular files containing a single non-empty token
  (8 KiB max; surrounding whitespace trimmed).
- Do not set both a direct secret and its secret-file in the same source
  (config file, environment, or CLI); higher-precedence sources replace lower
  ones.
- Config/CLI errors, logs, metrics, and audit metadata never include secret
  values. Endpoint URL userinfo, paths, queries, and fragments are rejected.

Readiness: with `object_store: s3`, PDM creates the local data/git directories
only (no local `objects/` directory required) and `/readyz` checks the S3
bucket with a signed HEAD request; `/metrics` database/storage metrics continue
to come from SQLite references.

## Limitations

- Supported server topology is single-node; SQLite and bare Git stay local to
  the data directory. S3 stores only immutable content-addressed objects.
- Each object upload is staged to a temporary local file for digest/size
  verification before a single PUT request. Multipart upload for very large
  objects, bucket lifecycle policies, CDN, and managed KMS are out of scope.
- `Open` streams bytes without re-hashing the stream; `Put`, `Read`, backup,
  and restore verification enforce SHA-256 integrity. Client retries are
  expected for mid-stream network failures.
- PDM `/api/v1/objects/{sha256}` endpoints are the local-mode presigned URL
  flow. In S3 mode, clients must use the direct presigned URLs returned by PDM
  (the `upload_url`/`download_url` fields remain strings with the same shape).

## Operator migration (no automatic object movement)

Migration is operator-driven using the hybrid backup CLI. The backup directory
contains a portable copy of every object at `objects/<aa>/<sha256>`, plus
SQLite, bare Git, and local key files. Backup/restore CLI accepts the same
`--object-store` / `--s3-*` flags and `PDM_*` env defaults/secret files.

### Local -> S3

1. Quiesce PDM writes (stop the server or enter maintenance) so DB, Git, and
   objects are consistent.
2. Create a portable backup from the local data directory:

   ```bash
   parametron-pdm backup create \
     --data-dir /var/lib/parametron-pdm \
     --out /var/backups/parametron-pdm/pre-s3
   ```

3. Prepare an empty target data directory and restore objects into the S3
   bucket while keeping SQLite/Git/keys local:

   ```bash
   parametron-pdm restore \
     --backup /var/backups/parametron-pdm/pre-s3 \
     --data-dir /var/lib/parametron-pdm-s3 \
     --object-store s3 \
     --s3-endpoint https://minio.example.internal:9000 \
     --s3-bucket parametron-pdm-objects \
     --s3-region us-east-1 \
     --s3-path-style=true \
     --s3-access-key-id "$PDM_S3_ACCESS_KEY_ID" \
     --s3-secret-access-key-file /run/secrets/pdm-s3-secret
   ```

   Restore verifies every uploaded object in S3 by size and SHA-256 before
   promoting the restored data directory and appending `restore.completed` to
   the restored SQLite database.
4. Verify all repository/object references are present and run
   `backup verify` on the backup directory.
5. Start PDM against the restored data directory with matching `object_store:
   s3` configuration. `/readyz` must report ready and `/metrics` must report
   objects/DB counts as expected.
6. Keep the previous local data directory and backup until acceptance; do not
   run both PDM instances against the same data directory.

### S3 -> Local

1. Quiesce PDM writes.
2. Back up from the S3-backed deployment (the data directory still contains
   SQLite/Git/keys; objects are read from S3 through the adapter):

   ```bash
   parametron-pdm backup create \
     --data-dir /var/lib/parametron-pdm-s3 \
     --out /var/backups/parametron-pdm/pre-local \
     --object-store s3 \
     --s3-endpoint https://minio.example.internal:9000 \
     --s3-bucket parametron-pdm-objects \
     --s3-access-key-id "$PDM_S3_ACCESS_KEY_ID" \
     --s3-secret-access-key-file /run/secrets/pdm-s3-secret
   ```

3. Restore to a fresh local data directory without S3 flags (default local
   adapter writes `objects/<aa>/<sha256>`):

   ```bash
   parametron-pdm restore \
     --backup /var/backups/parametron-pdm/pre-local \
     --data-dir /var/lib/parametron-pdm-local
   ```

4. Start PDM with `object_store: local` (or defaults) against the restored
   directory and verify `/readyz`, object downloads, and representative history/
   audit endpoints before switching clients.

### S3 -> S3 (bucket/endpoint migration)

Use the same procedure as S3 -> Local with a temporary local data directory,
then Local -> S3 into the new bucket/endpoint, or run `backup create` against
the source S3 and `restore` with `--object-store s3` pointing at the
destination bucket.

## Backup/restore notes

- `backup create` with `--object-store s3` reads objects through S3 List/Open
  and validates digest/size against the SQLite snapshot references.
- `backup restore` with `--object-store s3` uploads manifest objects into the
  configured bucket and verifies them through the same adapter before promoting
  the restored target directory.
- Key files (`presign.key`, `notification.key`) remain in the local data
  directory and are backed up/restored there; keep them within `<data-dir>` (or
  copy custom paths separately) as described in the
  [Backup and Restore Runbook](backup-restore-runbook.md).
