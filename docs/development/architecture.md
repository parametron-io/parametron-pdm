# PDM Repository Architecture and Invariants

This page collects repository-local implementation invariants that apply across
`parametron-pdm` subsystems. Product-level architecture and ownership live in
`parametron-docs` ([PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md),
[System Overview](https://github.com/parametron-io/parametron-docs/blob/main/docs/architecture/system-overview.md),
[Repository Boundaries](https://github.com/parametron-io/parametron-docs/blob/main/docs/architecture/repo-boundaries.md));
detailed decisions are recorded in [docs/decisions](../decisions/) and
[ADR 0001](../decisions/0001-sqlite-storage.md)–[ADR 0016](../decisions/0016-record-package-ingestion-boundary.md).

## Storage and consistency invariants

- **SQLite first:** SQLite (pure-Go `modernc.org/sqlite`) with embedded SQL
  migrations is the Phase 1 persistence layer. Keep SQL behind repository
  packages so a PostgreSQL deployment can be added later without rewriting
  domain logic. Do not add a second database driver casually. See
  [ADR 0001](../decisions/0001-sqlite-storage.md).
- **Bare Git on local disk:** bare `.git` repositories live on local disk under
  the PDM data directory. Never place bare Git repositories in object storage.
  See [ADR 0002](../decisions/0002-bare-git-and-object-storage.md).
- **Object storage is immutable:** large CAD binaries and artifacts are
  content-addressed by SHA-256 and never mutated in place. Storage sits behind
  `objstore.Store`/`HealthChecker`/`URLSigner`; local filesystem is the default
  and an S3/MinIO-compatible adapter uses content-addressed keys
  `<aa>/<sha256>`, SigV4 signed requests/presigned PUT/GET URLs, bounded
  retries/timeouts, digest verification, and deterministic error mapping.
  Local mode keeps `/api/v1/objects/{sha256}` relative presigned URLs; S3 mode
  emits direct presigned URLs in the same `upload_url`/`download_url` fields.
  Quota/GC/backup/restore work through the adapter abstraction; operator
  migration moves objects only via documented portable backup/restore steps.
  See [ADR 0002](../decisions/0002-bare-git-and-object-storage.md) and
  [ADR 0026](../decisions/0026-s3-object-storage-adapter.md).
- **Locks live in the database:** lock records are global across the repository
  (no `branch` column) and stored in `file_locks`, never in Git. File,
  dependencies, and repo scopes share one lock-group lifecycle; a repo-scope
  lock is a single wildcard row covering all current and future paths. See
  [ADR 0050](../decisions/0050-repo-scope-checkout-locks.md).
- **Check-in is write-ahead:** follow Prepare (DB) -> Git commit -> Finalize
  (DB) -> Recovery; `checkin_intents` is the source of truth for recovery and
  idempotency. Never silently overwrite a stale base; return `409 Conflict`. See
  [ADR 0003](../decisions/0003-checkin-commit-serialization.md).
- **Append-only audit:** `audit_events` rejects UPDATE and DELETE at the
  database layer. Never bypass the triggers or add mutation paths.
- **Serialized branch updates:** protect `(repo_id, branch)` commit updates
  with an in-process mutex plus `git update-ref <ref> <new> <expected>` CAS;
  retry derivation only when lock sets are disjoint. See
  [ADR 0003](../decisions/0003-checkin-commit-serialization.md) and
  [ADR 0010](../decisions/0010-branch-model-and-branch-aware-flows.md).
- **Studio is not a dependency resolver:** `checkout --append` requests are
  resolved by PDM from the stored repository dependency graph; Studio only
  reports paths or asks PDM for additional locks. See
  [ADR 0011](../decisions/0011-dependency-locks-and-lock-policy.md).
- **Hard fork and sync boundary:** hard forks create an independent repository
  identity with copied bare Git refs/objects, a provenance tag
  `forked-from/<sourceProject>/<sourceSlug>`, persisted forked-from
  id/label/SHA, and copied durable lfs/artifact/record-package context; config
  repos cannot be forked and internal/public forks cannot come from private
  repos. Sync is never automatic: stage-1 preview stores deterministic
  commit/file/conflict/record-package plans; stage-2 requires explicit
  `confirm=true`, detects stale source/target heads, requires explicit
  source|target conflict resolution, preserves pre-sync state as a snapshot
  tag, creates a sync branch and PR (never mutates the target branch directly),
  and copies durable record/artifact context with quota reservation and
  `repo.forked`/`repo.synced`/`repo.sync_stale`/`repo.sync_conflict` audit.
  See [ADR 0019](../decisions/0019-hard-fork-and-sync.md).
- **Project Manager view boundary:** read-only project views
  (`/api/v1/projects/{project}/views/{repo|work-items}` plus path-selected
  `{board|table|roadmap}`) project compiled metadata fields, group Board
  columns in option order, paginate Table rows by repo slug/WorkItem number,
  place Roadmap items by validated date fields with optional date bounds, and
  filter every item under project visibility, RBAC ceiling, and workflow
  narrowing (config repos excluded). Unknown/invalid filters fail
  deterministically (`invalid_view`/`invalid_view_filter`); live summaries
  report active locks, latest job id/status, open PRs, and review counts/PR
  head; responses omit server timestamps for determinism. See
  [ADR 0020](../decisions/0020-project-manager-views.md).
- **First-server setup boundary:** a persistent `server_setup` marker (never
  cleared; migration-backfilled for active real administrators and set by
  existing admin creation/enable and every startup when one exists) gates the
  unauthenticated `/api/v1/setup*` endpoints. While setup is needed, startup
  prints an in-memory cryptographic setup code banner to stdout only; five wrong
  codes lock both code requests for 60 seconds server-wide. Finishing checks the
  marker first, validates fields/conflicts, writes the `server.yaml` commit,
  then atomically creates the first instance administrator, session, audit
  events, and marker in one transaction. Bootstrap tokens are optional; without
  one the fixed `admin` user is not created and `admin` stays reserved
  case-insensitively. Backup verify/restore accept an exact migration prefix so
  0.1.0 backups restore and migrate on next start. See
  [ADR 0057](../decisions/0057-first-server-setup.md).
- **Server-wide settings boundary:** server-wide company identity and project
  defaults live in the bare Git repository `<data-dir>/server-config.git`
  (branch `main`, `server.yaml` plus optional `logo.png`/`logo.jpg`), with no
  `repositories` row. Saves are validated before Git, serialized, and create one
  commit authored by the saving user; startup falls back to built-in values on
  missing/invalid `server.yaml` or drops only an invalid logo. New projects
  copy `defaults.project.approvals`, `ask_again`, `storage_limit_gb` (default
  20, `none` for no limit), `max_repositories` (default 50, `none` for no
  limit), and omitted visibility from `defaults.project.visibility` (default
  private); new users copy `defaults.user.role` (default member), use
  `defaults.user.max_projects` (default 5, `none` for no limit), and new
  passwords/sign-ins use `min_password_length` (8–64, default 8) and
  `session_hours` (12/168/720, default 12). New non-config repositories copy
  `defaults.repository.visibility` (`project` default or `private`),
  `main_branch` (default `main`), `max_file_mb` (default 500, `none` for no
  limit, 1024^2 bytes), and `delete_merged_branch` (default true); `.parametron`
  always uses `main`, has no file limit, and is not affected. Existing
  projects/users/sessions/repositories never change on later default updates;
  existing repositories have no file limit, delete merged branches, and follow
  project visibility only if non-private visibility already matched the project
  (migration 0026; private repositories stay private). Admin-only repository
  PATCH settings `visibility_follows_project`, `max_file_bytes`, and
  `delete_merged_branch` are exposed on repository objects; check-ins/upload
  targets above `max_file_bytes` return `413 file_too_large` with `path`,
  `size_bytes`, `limit_bytes` while existing files and merges keep working.
  Code paths use each repository's `default_branch` rather than assuming
  `main`. Number settings require whole numbers
  in YAML and JSON; empty limit values and YAML `null` are rejected (`none` in
  YAML, `null` in JSON APIs). Admin-only `GET/PUT /api/v1/admin/settings` and
  `PUT/DELETE /api/v1/admin/settings/logo` use optimistic revision checks
  (`409 settings_changed`), `400 invalid_settings` with field/reason (including
  `is required` for any missing settings key in PUT, while `server.yaml` keys
  stay optional), same commit/no-op/logo/audit change rules, and a 5-second
  total settings wait covering in-process serialization plus the data-directory
  lock (`409 settings_busy`) while `backup create` holds the lock for the whole
  backup; once a commit starts, commit/snapshot update/audit finish under a
  bounded request-detached context even if the client disconnects. An invalid
  `server.yaml` is always rewritten by the next save even when desired values
  equal the built-in fallback. Hybrid backups include it through an optional `server_config`
  manifest field while `format_version` stays `"1"`. See
  [ADR 0056](../decisions/0056-server-settings-server-yaml.md),
  [ADR 0064](../decisions/0064-server-roles-and-limits.md),
  [ADR 0065](../decisions/0065-server-settings-http.md),
  [ADR 0066](../decisions/0066-repository-defaults-and-settings.md) and
  [Server-Wide Settings](server-settings.md).
- Migration 0029 adds jobs/audit activity pagination indexes. Admin-only
  `/api/v1/admin/jobs` exposes newest-first all-project jobs with cursor
  pagination, status filter/counts, project/repository/runner refs, failure
  code/message, and cancel/retry affordances. Admin-only
  `/api/v1/admin/activity` exposes immutable audit events with fixed group
  mapping, per-action detail allowlists, literal search, group filters, cursor
  pagination, technical-event exclusion, and retained deleted-scope identities.
  See [Admin Jobs and Activity](admin-jobs-activity.md).
- Migration 0028 adds stored Git disk usage (`git_size_bytes`), a pending
  measurement mark counter (`size_measure_mark`), and `last_change_at` on
  projects and repositories. Admin-only `/api/v1/admin/projects` endpoints
  provide name-sorted project inventory with owner/limits/storage/blocked-
  repository counts (page-scoped SQL file usage), per-repository details with
  SQL file storage + stored Git disk usage and checked-out users (user_id,
  user, since, disabled), transactional PATCH of name/visibility/owner/limits
  with active-owner checks, and per-repository release of a user's locks. A
  background worker measures marked repositories with `git rev-list
  --disk-usage --objects --all`; mutations only mark in existing transactions
  and failures retry later. See [Admin Projects](admin-projects.md).
- Migration 0027 adds `users.last_sign_in_at` and
  `users.must_change_password`; admin-only `/api/v1/admin/users` routes expose
  account summaries/details, create with optional temporary-password email,
  rename username/email, temporary password reset (all sessions/tokens revoked),
  and sign-out counts. `must_change_password` restricts authenticated users to
  `auth/me`, `auth/password`, `auth/logout`, and public routes
  (`403 password_change_required`), while `POST /api/v1/auth/password` changes a
  password with `wrong_password`/`password_unchanged`/`invalid_password` guards.
  Disabling with `release_locks` deletes locks in the same transaction as user
  disable/session revocation. The built-in passwordless server account rejects
  every change with `409 server_account`. See [User Management and Password
  Change](user-management.md).
- **Server role and creation limit boundary:** migration 0025 adds `users.role`
  (`admin`/`manager`/`member`, existing admins -> admin, other existing users
  -> manager), per-user own `project_limit`, and `projects.max_repositories`.
  Roles govern only project creation (`admin` unlimited, `manager` bounded,
  `member` forbidden -> `403 project_create_forbidden`); team RBAC inside
  projects is unchanged. Project/repository limits are checked and created in
  one store transaction (`409 project_limit_reached` with `limit`/`owned`,
  `409 repository_limit_reached` with `limit`); project counts include archived
  and admin-assigned projects but not deleted ones, and repository counts
  include forks/archived but not `.parametron`/deleted. `PATCH
  /api/v1/admin/users/{id}` is admin-only for role/own-limit updates with
  `self_lockout`/`user_disabled`/`server_account` guards; the passwordless
  built-in bootstrap account is excluded from last-admin protection. Project
  quota creation fields and `PATCH /api/v1/projects/{project}/storage-quota` are
  admin-only while `GET` stays reader-visible. See
  [ADR 0064](../decisions/0064-server-roles-and-limits.md).
- **Storage quota boundary:** project `storage_quota_bytes` (`NULL` unlimited,
  `0` zero bytes, positive limit) bounds distinct content digests referenced by
  non-config repositories across lfs objects, artifacts, and accepted record
  packages; config repos are exempt. Pending uploads/check-ins hold expiring
  `storage_quota_reservations`; quota is enforced at presigned upload target
  creation, check-in intent/finalization, and job/record-package completion
  with deterministic `quota_exceeded` details and `project.quota_rejected` /
  `project.quota_updated` audit. Usage is derived from durable references plus
  active reservations (never a mutable counter) so failures/GC do not corrupt
  accounting. See [ADR 0018](../decisions/0018-storage-quota-enforcement.md).

## Policy, authorization, and collaboration boundaries

- **Config repository ownership:** `.parametron` is a reserved per-project
  repository bootstrapped on project creation. Policy schemas, diagnostics,
  canonical compilation, and degraded fallback are PDM-owned
  (`internal/pdm/policy`); consumers read `compiled_policies`, never re-parse
  YAML. Client repository creation cannot claim the `.parametron` slug. See
  [ADR 0008](../decisions/0008-config-repository-and-policy-compiler.md).
- **RBAC boundary:** Authorization is evaluated in the service layer from
  `compiled_policies`: effective permission = RBAC ceiling (owner/team roles) ∩
  workflow-state narrowing (hidden teams/read-only states from compiled
  repository lifecycle rules). Instance admins retain full access; non-admin
  authorization must never bypass the compiled policy. Compile protections must
  reject orphaned bindings and self-lockout with stable diagnostics while
  keeping the last working policy active. See
  [ADR 0009](../decisions/0009-declarative-rbac-and-effective-permissions.md).
- **Non-blocking compile failure:** Once a config commit is finalized, policy
  compilation failure must not lose the commit or the last working compiled
  policy: set `degradedPolicy`, keep the previous snapshot, and record
  `policy_compile_failed` with structured diagnostics.
- **Branch boundary:** Branch refs live only in bare Git and are validated with
  deterministic git-safe names. The default branch is protected from deletion;
  non-default deletion uses ref CAS and refuses branches with prepared check-in
  intents. Locks stay repository-global across branches. Check-in request
  hashes, intents, recovery, and audit metadata include the branch. Config
  policy recompiles synchronously after bootstrap config commits and on
  `.parametron` PR release; direct default-branch check-ins after bootstrap are
  rejected (`config_repo_pr_required`). See
  [ADR 0010](../decisions/0010-branch-model-and-branch-aware-flows.md).
- **Lock policy boundary:** Dependency expansion always comes from the cached
  `repo_dependency_graph` with a visited set and compiled `exclude_paths`;
  clients never compute dependencies themselves. Lock leases, heartbeat,
  transfer, and force-unlock authority come from compiled `policies/lock.yaml`
  permission atoms; expiry, transfer, and force-unlock append audit events
  (`repo.lock_expired`, `repo.lock_transferred`, `repo.lock_force_unlocked`).
  See [ADR 0011](../decisions/0011-dependency-locks-and-lock-policy.md).
- **WorkItem boundary:** Issues are validated against compiled
  `metadata/issues-pr.yaml` (issue type, allowed typed fields, defaults,
  required checks, labels), with WorkItem read/write permission atoms plus
  project-scope user/team reference checks. Relations (`sub_issue`, `blocks`)
  must be acyclic and same-repo; numbering is deterministic per repo; every
  mutation emits durable `issue.*` audit/domain events in the same transaction
  for downstream workflow/notification integration. See
  [ADR 0012](../decisions/0012-workitem-core-issues.md).
- **Production validation boundary:** opt-in bounded tests keep the default
  suite hermetic via explicit gate variables: `PARAMETRON_LOAD_SOAK=1` and
  `PARAMETRON_FAILURE_INJECTION=1` in `internal/pdm/e2e` exercise bounded
  concurrency (checkout/check-in, SQLite numbering/queue, SSE multi-client,
  notification/webhook retries, runner/license-slot job concurrency) and
  deterministic failure injection (runner crash/stale/offline recovery,
  expired locks/stale intents/orphan GC, corrupt object/database, interrupted
  backup/restore and write failures); `PARAMETRON_UPGRADE_VALIDATION=1` in
  `internal/pdm/backup` validates legacy 0001/pre-final migration chains,
  upgraded-snapshot backup/verify/restore, keyring rotation continuity, and
  current backup schema-mismatch refusal. `scripts/run_production_validation.py`
  runs the documented stages as CI matrix jobs in
  `.github/workflows/production-validation.yml` (manual dispatch, weekly
  schedule, `production-validation` labeled PRs), validating pass markers and
  writing explicit reports; default `test-suite.yml` remains hermetic. See
  [ADR 0034](../decisions/0034-bounded-opt-in-production-validation-stages.md)
  and [Production Validation Targets](production-validation.md).
- **Real Engine+FreeCAD release gate boundary:**
  `internal/pdm/e2e/release_gate_test.go` is an opt-in (`PARAMETRON_RELEASE_GATE=1`)
  hermetic-by-default gate exercising the real product path through PDM HTTP
  API + Runner + real Engine CLI + real `parametron-freecad`/FreeCAD 1.1.4.
  `scripts/run_real_release_gate.py` resolves/builds sibling Engine/FreeCAD
  runtimes and PDM CLI via Nix conventions, validates real FreeCAD 1.1.4 smoke
  and canonical fixture integrity (rejects LFS pointers/fingerprint mismatch),
  runs the Go gate, validates its harness report, and writes a provenance
  report; missing prerequisites fail explicitly. The gate covers checkout/
  check-in, two real jobs with uploaded artifact checksums, runtime manifest
  parameters/target mutations, normalized/raw record-package boundaries and
  query APIs, notifications/audit JSONL, deterministic DSL/relocation-stable
  evidence (not `.FCStd` bytes), and CLI backup/verify/restore validation.
  `.github/workflows/release-gate.yml` wires it to manual dispatch, `v*` tags,
  and `release-gate`-labeled PRs while default CI remains hermetic. See
  [ADR 0033](../decisions/0033-real-engine-freecad-release-gate.md) and the
  [Release Gate Guide](release-gate.md).
- **Project/repository lifecycle boundary:** migration 0019 adds project/
  repository `description`/`name` metadata, `archived_at`, `deleted_at` and
  fork `forked_from_source_deleted_at`. PATCH updates require visible entity +
  `repo:admin` ceiling, validate slug/name/description/visibility uniqueness and
  project visibility ceiling (non-config repos must not exceed; `.parametron`
  visibility syncs), protect config repo slug/name/archive/delete
  (`config_repo_protected`), audit `project.updated`/`repo.updated`, and emit
  best-effort lifecycle notification events. Archive/unarchive is idempotent,
  audited, makes project/repositories effectively read-only (`409
  project_archived`/`repository_archived` for mutations while reads/browse/audit
  remain), and hides archived entities from default project/repository lists and
  Project Manager views unless `include_archived=true`. Delete is confirmed
  soft-delete retention: active locks/jobs/open PRs always refuse
  (`repository_has_active_*`/`project_has_active_*`), fork/sync references or
  non-config project repositories require explicit `force=true`
  (`force_required`), config repos are never directly deletable, and deletion
  tombstone renames slugs (`deleted-<id>`) to free names while retaining rows,
  Git, objects, records, sync plans, fork provenance and append-only audit;
  quota accounting excludes deleted repository rows, GC/backup/restore retain
  tombstones/objects, and fork sync against a soft-deleted source returns
  `fork_source_not_found`. See
  [ADR 0032](../decisions/0032-project-repository-lifecycle.md) and the
  [Lifecycle Runbook](project-repository-lifecycle-runbook.md).
- **Read-only repository browsing boundary:** `/api/v1/repos/{repo}/tree`,
  `/files/{path...}`, `/file-download`, `/commits`, `/commits/{sha}`,
  `/commits/{sha}/changes`, `/commits/{sha}/diff`, and `/diff?base=&head=`
  provide UTF-8/JSON read models from bare Git and object storage under
  visible-repo `repo:read` (hidden in-revision teams/outsiders/config-repo
  policy-admin rules unchanged). Revision selection accepts a validated branch
  or full commit id (mutually exclusive); paths use validated repository-
  relative confinement and literal Git pathspecs (`:(literal)`); tree listings
  are path-ascending with reconstructed directories or recursive flat files;
  history is newest-first `--topo-order`; commit metadata includes parents and
  author/committer UTC timestamps; changed paths report added/modified/deleted
  with old/new checksums/sizes and binary flags; diffs return bounded unified
  text patches (64 KiB truncation) or binary summaries without binary bytes.
  File downloads use fresh presigned object GET URLs; browsing never creates
  locks, mutates refs/Git, or emits audit events. See
  [ADR 0031](../decisions/0031-read-only-repository-browsing.md).
- **WorkItem attachment boundary:** `work_item_attachments` metadata links
  WorkItems to repository/project and immutable content-addressed object
  digests with unique `(work_item_id, path)` and no update path; upload targets
  reuse presigned PUT patterns with attachment-scoped quota reservations
  (`owner_kind=attachment`, `attachment-upload:<workItemID>:<sha256>`), add
  checks quota transactionally and releases reservations, delete removes
  metadata only and emits audit while orphan GC retains referenced objects via
  `ListReferencedObjectSHAs`; backup database object-reference inventory
  includes attachments and verify/restore checks rows/objects. Limits: path
  <=255 safe POSIX/denied executable extensions, canonical content-type
  allowlist, size >0 <=25 MiB, lowercase SHA-256 checksum; RBAC requires
  visible repo + `work-items:read` (list/get/download target) or
  `work-items:write` (upload target/add/delete) with config-repo policy-admin
  rule preserved. WorkItem responses include path/id ordered attachments and
  list filters support `has_attachments`, `attachment_path`,
  `attachment_content_type`; attachment list filters `path`, `content_type`,
  `sha256`; mutations audit `issue.attachment_added`/`issue.attachment_deleted`.
  See [ADR 0030](../decisions/0030-workitem-attachments.md).
- **Pull Request boundary:** PRs are WorkItems with live source-branch head
  tracking; reviews require `repo:approve` and emit `pr.review_submitted`/
  `pr.approved`; releases use hybrid three-way text merge + binary content copy,
  return `409 merge_conflict` with explicit `source|target` resolution, update
  the target via CAS, delete the source branch, mark the PR `released`, and
  emit `pr.merged`. `.parametron` direct default-branch check-in is rejected
  (`config_repo_pr_required`); config PRs must target the default branch and
  require `policy:admin` review/approval on release, then recompile with
  degraded fallback/audit on invalid policy or protection diagnostics. See
  [ADR 0013](../decisions/0013-pull-request-lifecycle-and-hybrid-merge.md).
- **Workflow boundary:** Compiled repo-lifecycle and issues-pr rules evaluate in
  declared order against evolving working metadata/fields; guard failures return
  `409 workflow_guard_failed` with workflow/event/rule/guard context, invalid
  metadata returns `400 invalid_repo_metadata`, and unmatched status transitions
  return `409 workflow_transition_not_allowed`. Actions set repo
  metadata/read-only/visibility narrowing, set Issue/PR typed fields, and assign
  reviewers; workflow updates emit `workflow.rule_applied`/
  `workflow.guard_failed` plus standard domain events (`*.field_changed` with
  `source:"workflow"`, `*.reviewer_assigned`). Workflow evaluation must never
  widen RBAC or visibility ceilings; PR events re-check config repo policy admin
  permissions. See [ADR 0014](../decisions/0014-workflow-engine.md).
- **Production server boundary:** the only supported topology is single-node
  (`deployment_mode: single-node`) with one PDM process owning one local data
  directory (SQLite + bare Git + objects + keys); multi-writer/HA/shared-FS
  deployment is rejected. Configuration precedence is defaults -> strict
  YAML/JSON config file -> `PDM_*` env -> explicit flags; long-lived tokens
  support secret files, and key file paths are configurable. HTTP middleware
  enforces request IDs/structured redacted access logs, panic recovery, explicit
  CORS origin allowlist (deny unlisted Origins, 403), optional per-IP token
  bucket rate limiting (429), request body limits (413), server
  read/write/idle timeouts, and graceful shutdown. `/healthz` is liveness,
  `/readyz` is dependency readiness, and `/metrics` exposes bounded Prometheus
  HTTP/lock/job/outbox/delivery/storage/restore metrics without secrets, query
  strings, or user identities. See
  [ADR 0025](../decisions/0025-production-server-configuration-and-observability.md).
- **Authentication boundary:** production user accounts use PBKDF2-HMAC-SHA256
  passwords and short-lived (12h) hashed session tokens or revocable hashed
  API tokens; raw tokens are returned once and never stored/logged/audited.
  Instance-admin user APIs create/list/get/disable/enable accounts, revoke all
  active tokens on disable, and reject self/last-admin lockout; project-user
  lookup returns owner + concrete team members under visibility/RBAC. The
  break-glass bootstrap credential is persisted hashed in
  `bootstrap_credentials`, seeded from `--bootstrap-token` only when absent,
  and rotatable/disable-able by an instance admin; the handler uses persisted
  state when present with legacy static fallback only before initialization.
  Bootstrapped admin users migrate to normal password/session/API-token
  accounts. See [ADR 0024](../decisions/0024-production-user-authentication.md).
- **External delivery and keyring boundary:** webhook endpoints are validated
  against an explicit egress policy (https-only and loopback/private/link-local/
  metadata denied by default; explicit config overrides for HTTP/private local
  targets while metadata stays denied; redirects denied by default and
  revalidated per hop when bounded; dial-time DNS/IP validation; deterministic
  `webhook_*` failure codes) and SMTP defaults to verified TLS (`STARTTLS`
  required or implicit 465, TLS>=1.2, no `InsecureSkipVerify`, configurable CA
  file/timeouts; `use_tls=false` rejected unless `smtp_allow_insecure=true` and
  stored insecure endpoints fail closed at delivery). Delivery failures are
  isolated from in-app notifications and audit/log/error metadata remains
  secret/URL-redacted with `failureCode` classification. `notification.key` and
  `presign.key` support JSON versioned keyrings with legacy hex compatibility,
  `v1:`/`v2:<key-id>:` AES-256-GCM envelopes, multi-key presign verification,
  atomic `key rotate` CLI rotation retaining previous keys, and backup/restore
  compatibility. See
  [ADR 0028](../decisions/0028-delivery-security-and-key-rotation.md).
- **Audit export and delivery observability boundary:** project audit queries
  support exact action and scope filters (`all|project|repo`, optional
  `scope_id`), optional 1..1000 limit/offset pagination (omitted preserves
  unbounded compatibility), and deterministic streaming JSONL export
  (`format=jsonl` or `/audit-events/export`) in ascending id order with
  `application/x-ndjson`, deterministic attachment filename, `no-store`/
  `nosniff` headers; JSON responses add `total`/`limit`/`offset`; authorization
  remains project-visible `policy:admin` and append-only audit triggers/update-
  delete prohibition are unchanged. Project outbox/delivery observability
  endpoints (`/notification-outbox`, `/notification-deliveries` plus
  `/notifications/...` aliases) provide bounded id-ascending pages with
  status/event/endpoint/outbox/recipient filters under visible project +
  `notifications:manage|policy:admin`; payloads are recursively redacted
  (`[REDACTED]`/`[REDACTED_URL]`, bounded depth/size) and errors collapse to
  safe `failure_code`/`last_error`; delivery views expose attempt/terminal/
  retry metadata, endpoint slug/type only (no config/secret columns), and
  linked latest audit event ids/actions. See
  [ADR 0029](../decisions/0029-audit-export-and-delivery-observability.md).
- **Server tasks boundary:** one coordinator owns the five fixed tasks (`backup`, `recovery`, `notifications`, `check_files`, `clear_notifications`); mutable schedules live in `server.yaml` tasks keys and are saved in one commit, three mutable tasks keep the last 30 runs in `task_runs` while fixed tasks keep only in-memory last runs, `backup`/`check_files` serialize on one storage worker, and graceful stop records `interrupted` with staging cleanup. `PDM_BACKUP_DIR` must be outside the data folder (startup error otherwise); missing/unwritable leaves the server working with backup `no_backup_folder`. See [ADR 0072](../decisions/0072-server-tasks-and-self-managed-backups.md) and [Tasks and Self-Managed Backups](tasks.md).
- **Backup/restore boundary:** operator `backup`/`restore` CLI (and
  `internal/pdm/backup` service with injectable `objstore.Store`) snapshots the
  whole SQLite database via deterministic `VACUUM INTO`, copies objects through
  the ObjectStorage abstraction, bare Git repositories with exact dir/file/ref
  inventories, and optional local key files into a deterministic manifest with
  `inventory_hash`. Verification checks DB integrity/migrations/tables/foreign
  keys/reference links, SQLite snapshot hash, object digest/size, Git file/ref
  inventories + `git fsck`, and keys. Restore verifies the backup fully, builds
  and re-verifies a staging data directory, refuses unsafe/non-empty targets
  without explicit `--force` (atomic swap aside), leaves targets untouched on
  failure with restartable staging cleanup, and records audit evidence
  (`restore.completed` in restored DB plus JSONL sidecars; backup receipts
  beside the backup) without mutating the source during backup. The online
  backup path (`CreateOnline`, [ADR
  0071](../decisions/0071-online-consistent-hybrid-backups.md),
  [Online Backup](online-backup.md)) pins a SQLite read snapshot and captures
  Git refs under a short barrier whose shared side covers only branch/tag
  `update-ref` (never database waiters, repository create/clone/fetch or
  lifecycle deletion), disables Git auto-GC for every PDM command, copies only
  needed top-level Git metadata plus finished objects and the snapshot object
  closure (skipping `*.lock`/vanished files, batched `cat-file --batch` tree
  reads), keeps the settings lock only for the settings copy, marks/promotes
  its 0700 staging folder, and checks free space on the nearest existing ancestor
  up front with every full-disk error mapped to `not_enough_space` — allowing
  normal writes/check-ins/merges/uploads during backups. See
  [ADR 0023](../decisions/0023-hybrid-backup-restore.md) and the
  [Backup/Restore Runbook](backup-restore-runbook.md).
- **Generic executor boundary:** compiled `templates/ci.yaml` may declare
  `engine`, `shell`, or `container` job definitions with deterministic
  requirements (executor capability always required plus explicit
  `required_capabilities`, engine version, adapters, project scope, license
  slots). Runner registration carries explicit capabilities; workers dispatch
  engine/shell/container executors. Shell workspaces materialize through
  job-scoped tokens, resolve confined relative working directories, build an
  allowlisted environment (never PDM/runner credentials or bare-Git access),
  run in process groups with timeout/cancellation, capture bounded logs, and
  upload declared checksummed artifacts through quota-enforced targets.
  Container jobs use an injectable runtime adapter (default command runtime
  `docker run --rm --network=none ...` with no host env/secrets); default tests
  use fake runtimes, Engine CLI behavior is unchanged. See
  [ADR 0022](../decisions/0022-generic-runner-executors.md).
- **Server-wide admin webhook boundary:** instance admins manage encrypted global webhooks (`server_webhooks`, `server_webhook_events`, `server_webhook_deliveries`) receiving four fixed events (`pr.opened`, `pr.merged`, `issue.opened`, `job.failed`) from every project independent of `.parametron` notification rules; durable dedup event rows + per-webhook unique deliveries survive restart/interrupted-merge recovery, dispatch and project messages run asynchronously (per-webhook queues capped at 200 in memory with 4 senders each; one project-delivery background run at a time), send with fresh per-send timestamps and pre-send row recheck, use the same headers/HMAC/retries/egress URL+redirect policy as project webhooks, disabling removes waiting messages, and secrets/URLs never appear in responses/audit/logs/errors. See [ADR 0073](../decisions/0073-server-wide-admin-webhooks.md) and [Server-Wide Webhooks](server-webhooks.md).
- **External notification endpoint boundary:** optional project-scoped
  `webhook_endpoints` (webhook/email) store AES-256-GCM-encrypted config and
  secret columns; management APIs require `notifications:manage`, never return
  secrets, and audit only field names/safe metadata. Outbox dispatch queues
  visibility/RBAC-filtered diff-only deliveries atomically with in-app
  notifications; due deliveries retry with bounded linear backoff (3 attempts)
  and terminal failure, audit sanitized delivered/failed metadata, sign
  webhooks with `X-Parametron-Signature` HMAC over timestamp+body, and expose
  injectable webhook/email transports for deterministic tests. See
  [ADR 0021](../decisions/0021-external-notification-adapters.md).
- **Notification boundary:** Notification rules come from compiled
  `notifications/rules.yaml`; recipients resolve to users/teams via
  `project_team_members`. Event producers enqueue best-effort diff-only outbox
  events (never full issue bodies) with fixed-window debounce/coalescing by
  rule/event/actor/target, bounded retries, and `notification.dispatched`/
  `notification.failed` audit. Dispatch and list re-check visibility and RBAC so
  hidden `in-revision` repositories, outsiders, and unauthorized roles never
  receive or list notifications. In-app APIs are `GET /api/v1/notifications`
  (newest-first, filters/pagination), `POST /api/v1/notifications/read`, and
  `GET /api/v1/notifications/stream` (Server-Sent Events). See
  [ADR 0015](../decisions/0015-notification-engine.md).
- **Runner protocol boundary:** Runners authenticate with per-runner hashed
  credentials (`pdp_runner_`, rotatable/revocable by instance admins) or, only
  while explicitly enabled for migration, the shared legacy runner token;
  runner registration in legacy mode issues a per-runner credential or admin
  enrollment creates an offline runner + credential for strict mode. Runners
  never receive bootstrap credentials or direct bare-Git access. Heartbeat age
  deterministically transitions runner state
  `online`/`stale`/`offline`/`revoked` with audit; only online runners pick
  jobs. Job-scoped tokens/leases are short-lived, hashed at rest, and
  invalidated on terminal completion, cancel, retry/requeue, and stale/lease
  recovery; recovery passes recover running jobs of stale/offline/revoked
  runners or expired leases under explicit `requeue`/`fail` policy with
  attempt counters and audit. Manual job cancel/retry require `repo:write` and
  enforce deterministic queued/running vs failed/canceled state rules. Engine
  receives no PDM credentials or job state. See
  [ADR 0007](../decisions/0007-runner-protocol-and-job-lifecycle.md) and
  [ADR 0027](../decisions/0027-runner-credentials-and-job-lifecycle.md).
- **Engine record-package ingestion boundary:** PDM accepts Engine normalized
  record packages only as job-scoped Engine CLI outputs collected by Runner
  through job completion; raw evidence stays separate from normalized records,
  and PDM stores/indexes accepted normalized families without re-normalizing,
  re-verifying, or inspecting CAD. The canonical boundary lives in
  [PDM Engine Record-Package Ingestion Boundary](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/record-package-ingestion.md)
  and is recorded locally in
  [ADR 0016](../decisions/0016-record-package-ingestion-boundary.md). Job
  completion carries uploaded package descriptors; PDM validates the manifest
  and package files deterministically (`internal/pdm/recordpkg`), atomically
  accepts package rows/records/raw evidence/artifact links with job completion,
  audits `record_package.ingested`/`record_package.rejected`, and serves
  filtered deterministic record/package query APIs; concrete storage/API
  decisions are recorded in [ADR 0017](../decisions/0017-record-package-ingestion-and-query.md).

## Determinism and ordering

Canonical ordering and serialization are product properties. Keep audit event
ordering, lock-group ordering, JSON payload serialization, presigned URL
parameter ordering, job/runner assignment, workflow rule/action evaluation, and
notification outbox/recipient/list ordering deterministic where defined. Avoid
dependence on map iteration order or filesystem discovery order.

When changing identities, manifests, records, packages, cache keys, or
normalization behavior: inspect canonical ordering rules, preserve deterministic
serialization, consider repeated equivalent runs, verify stable identity
surfaces, and avoid incidental runtime ordering. Raw runtime evidence may
intentionally preserve operational timestamps, paths, or other run-specific
material; do not confuse raw-evidence byte equality with PDM-owned normalized
determinism.

## Language and documentation conventions

All code, comments, documentation, commit messages, issue bodies, and pull
request text in this repository are written in English. Use lowercase
hyphenated names for multi-word documentation files and established Parametron
terminology; do not invent parallel formats or synonyms casually.

## Related documentation

- [Documentation Map](docs-map.md)
- [Local Development](local-development.md)
- [Testing Strategy](testing-strategy.md)
- [Hello CAD End-to-End Proof](hello-cad-e2e.md)
