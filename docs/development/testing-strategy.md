# Testing Strategy

PDM tests verify deterministic, storage-backed behavior without requiring a
real CAD runtime, an external database, or network access.

## Test Layers

```text
+-------------------------------------------------------------+
| End-to-end API & Runner flows                               |
| (checkout/checkin, job dispatch, Engine CLI execution)      |
+-------------------------------------------------------------+
| Workspace, lock, and commit orchestration                   |
| (write-ahead check-in, ref CAS, recovery, orphan GC)        |
+-------------------------------------------------------------+
| HTTP API handlers                                           |
| (request validation, auth, status mapping)                  |
+-------------------------------------------------------------+
| Storage and domain packages                                 |
| (SQLite migrations, repositories, ordering, determinism)    |
+-------------------------------------------------------------+
```

## Current Coverage

- `internal/pdm/config`: configuration defaults, YAML/JSON config file, `PDM_*`
  environment and flag precedence, secret token-file loading/validation
  (missing/empty/multiline/size/conflicts), single-node topology rejection,
  timeout/body-limit/rate-limit/CORS validation, and key path defaults.
- `internal/pdm/storage`: embedded SQLite migrations, idempotent re-run,
  foreign-key enforcement, and append-only `audit_events` triggers.
- `internal/pdm/model`: visibility parsing/defaults, visibility-ceiling matrix,
  slug/name/path/checksum validation, visibility/change actions, stable error
  codes.
- `internal/pdm/audit`: append-only event insertion with deterministic metadata
  serialization and database-level UPDATE/DELETE rejection.
- `internal/pdm/gitstore`: bare repository initialization under
  `<data-dir>/git/<repo-id>.git` on branch `main`, no worktree, deterministic
  plumbing commit construction, text/LFS-pointer storage, modify/delete trees,
  ref CAS, ancestry/diff queries, and commit lookup by intent trailer.
- `internal/pdm/objstore`: immutable content-addressed local storage
  (`<aa>/<sha256>`), digest verification, read-only objects, deterministic
  listing, presigned URL signing/verification/expiry, and key file handling;
  S3/MinIO-compatible adapter tests use local `httptest` fakes covering SigV4
  header and presigned query verification, content-addressed key layout,
  immutability, digest/corruption rejection, paginated List, retries/timeouts/
  cancellation/error mapping, path-style/virtual-host URL construction, TLS,
  and deterministic presigned PUT/GET flows.
- Opt-in bounded production validation coverage:
  `TestLoadSoakValidation` (`PARAMETRON_LOAD_SOAK=1`) covers concurrent
  work-item numbering/SQLite queue serialization, concurrent checkout/check-in
  with stale-base disjoint rebase and lock release, notification/webhook retry
  backoff/redaction/terminal delivery, SSE multi-client fanout to distinct
  API-token users, and license-slot bounded runner job concurrency;
  `TestFailureInjectionValidation` (`PARAMETRON_FAILURE_INJECTION=1`) covers
  runner stale/offline crash recovery with token invalidation and audit,
  expired locks/stale intents/orphan GC, corrupt object/database backup
  failures, read-only destination write failure, stale backup staging cleanup,
  and interrupted/corrupt restore failure with untouched target and successful
  retry; `TestUpgradeBackupKeyRotationValidation`
  (`PARAMETRON_UPGRADE_VALIDATION=1`) covers legacy 0001 and pre-final 0018
  migration chains to current schema, un-migrated backup schema-mismatch
  refusal, migrated legacy snapshot backup/verify/restore, legacy/rotated
  keyring continuity, restored DB/Git integrity, and restore audit. The
  wrapper `scripts/run_production_validation.py` runs documented stages in
  `.github/workflows/production-validation.yml`; default suite skips these
  targets and remains hermetic. Any PR that changes check-in, pull request, or
  merge behavior must also run both `scripts/run_production_validation.py` and
  `scripts/run_real_release_gate.py` and report their results.
- Real Engine+FreeCAD release gate coverage:
  `internal/pdm/e2e/release_gate_test.go` skips by default and fails explicitly
  when `PARAMETRON_RELEASE_GATE=1` prerequisites are missing; when enabled it
  runs real Engine CLI + real FreeCAD jobs through Runner/PDM HTTP API and
  asserts checkout/check-in, artifact checksums, runtime manifest parameter
  assignments/target mutations, raw runtime schema-1 success, record-package
  ingestion/query normalized-vs-raw boundaries, notifications/audit JSONL,
  deterministic DSL/relocation-stable checksums and record summaries without
  `.FCStd` byte comparison, and CLI backup/verify/restore persistence.
  `scripts/run_real_release_gate.py` wrapper unit behavior is exercised by
  prerequisite failure checks (missing repo/nix/LFS pointer/FreeCAD smoke) and
  full local gate execution; `.github/workflows/release-gate.yml` wires it into
  release validation while default `test-suite.yml` stays hermetic.
- Project/repository lifecycle coverage: service tests cover project/repository
  name/description/slug/visibility updates, RBAC/validation/uniqueness,
  project visibility ceiling and config-repo visibility sync, config-repo
  slug/name protection, idempotent archive/unarchive read-only refusal matrix,
  default vs `include_archived` listings, confirmed delete
  (`confirmation_required`), active lock/job/open-PR refusals, `force_required`
  for fork/sync provenance and populated projects, config-repo delete
  protection, config-only project delete without force, soft-delete retention
  rows/objects/quota release/slug reuse, fork provenance label/SHA/source-
  deleted marker and sync `fork_source_not_found`, and lifecycle audit actions;
  HTTP tests cover PATCH/archive/unarchive/DELETE routes, query/body delete
  forms, 400/401/403/404/409 mappings, list visibility, active-lock refusal,
  config protection, slug reuse and audit evidence; backup tests verify
  soft-deleted tombstones, fork marker and retained objects survive
  backup/verify/restore; storage tests assert 20 migrations and migration 0020
  upgrade from the legacy 0019 schema.
- Read-only repository browsing coverage: gitstore tests cover commit
  metadata/parents/order/pagination, literal file lookup/LFS binary detection,
  root/commit changed paths and text diffs, commit-id/path confinement;
  service tests cover directory/recursive/path tree listing, deterministic
  pagination/order, historical commit trees, presigned file download content,
  binary flags, newest-first history/pagination, commit get, changed-path
  pagination/filter, commit/root/compare text-binary diff representation,
  invalid path/commit/branch/unborn cases, outsider and hidden in-revision
  visibility, and zero lock/audit/Git mutation; HTTP tests cover all routes,
  query/status mappings (400/401/403/404), presigned download fetch, RBAC and
  hidden-repo enforcement, and no-lock/audit/head mutation.
- WorkItem attachment coverage: service tests cover upload-target quota
  reservation (`owner_kind=attachment`) and release on add, presigned PUT/GET
  object transfer content, immutable metadata creation/duplicate conflict/
  delete-and-reupload replacement, distinct-digest quota accounting and
  rejection audit, deterministic path ordering and path/content_type/sha256/
  has-attachments filters, read vs write RBAC/visibility and outsider denial,
  GC retention of referenced objects and orphan collection after metadata
  deletion, missing object/size conflict/validation limits (path/type/size/
  checksum), and WorkItem attachment hydration; HTTP tests cover the full
  presigned upload/add/list/get/download-target/delete flow, upload alias, work
  item attachment exposure and filters, validation status mappings
  (400/404/409/413), 401/403 RBAC, immutable object retention, and audit
  events; backup tests seed an attachment, assert restored metadata/object
  bytes, and verify missing attachment object reference failure; storage tests
  assert the attachments table/18th migration.
- Audit export and delivery observability coverage: store/service tests cover
  exact action/scope/scope_id filters, limit/offset pagination/totals,
  ascending-id streaming, policy-admin/visibility authorization and callback
  errors; HTTP tests cover JSONL `application/x-ndjson` headers/download
  disposition/no-store/nosniff, one-JSON-object-per-line ascending export,
  export alias and `Accept` negotiation, invalid query/filter 400s, 401/403
  without JSONL headers, plus outbox/delivery filters (status/event/endpoint/
  outbox/recipient), bounded pagination/order, RBAC/visibility, audit link
  ids/actions, recursive payload/URL redaction, safe failure classification,
  endpoint config/secret absence, and alias routes.
- External delivery security/key rotation coverage: local fake HTTP/TLS/SMTP
  servers and generated certs test webhook URL policy (scheme/userinfo/fragment/
  loopback/private/link-local/metadata/CGNAT/unspecified deny + explicit
  overrides), redirect denial/bounds/revalidation, DNS/connection validation,
  timeouts, TLS verification, SMTP STARTTLS requirement/CA bundle trust/
  hostname verification/timeout, insecure-default rejection and delivery
  fail-closed behavior, in-app notification isolation, audit secret/URL
  redaction and `failureCode` classification; keyring tests cover legacy hex
  compatibility, v1/v2 encryption envelopes, local rotation CLI, presigner
  multi-key verification after rotation, service v1/v2 endpoint decrypt/
  re-encrypt after rotation, and backup/restore with rotated key files.
- Runner authentication/lifecycle coverage: store tests for runner state
  reconciliation transitions/audit, per-runner credential issue/resolve/rotate/
  revoke, admin enrollment, job cancel/retry token invalidation/quota cleanup/
  attempt counts, stale/offline/lease recovery policies and audit; service
  tests for legacy-to-credential migration, strict mode rejection, name/scope
  mismatch, rotation/revocation/enrollment, non-admin authorization, stale/
  offline/lease policies (requeue/fail), cancel/retry RBAC/state rules and
  audit secret redaction; HTTP tests for all runner admin/job action endpoints,
  strict-mode shared-token rejection, per-runner heartbeat/pick auth, and
  token redaction; runner worker test verifies adoption of issued per-runner
  credentials; config tests cover runner lifecycle defaults/precedence/
  validation and strict-mode optional legacy token.
- Service S3 integration coverage: direct presigned workspace download URLs,
  presigned upload targets, quota rejection/reservation, and orphan GC through
  S3 List/Delete; backup/restore tests cover S3 source backup, S3 target
  restore, CLI S3 flags/secret-file references, and config tests cover S3
  precedence/validation.
- `internal/pdm/store`: bootstrap identity idempotency, project/repository
  persistence, deterministic slug ordering, duplicate conflicts, transactional
  rollback, atomic global file locks, expired-lock reclamation, write-ahead
  intents, idempotent finalize, and audit co-writing.
- `internal/pdm/service`: project/repository flows, visibility ceiling, checkout
  with tree/lock/writable state and presigned downloads, check-in pipeline
  (Prepare -> Git commit -> Finalize), stale-base disjoint rebase and overlap
  conflict, idempotency, concurrent disjoint check-ins, object upload/download
  presigning, lock release, recovery/orphan GC, runner registration and
  heartbeat, eligibility/license-slot picking, job-scoped tokens, workspace
  presigning, job creation, and validated completion with artifacts.
- `internal/pdm/httpapi` operational hardening coverage: request IDs and
  structured access-log field/secret redaction, configurable body limit 413,
  CORS allowed/preflight/denied-origin 403/wildcard policies, readiness 200/503
  with liveness separation, Prometheus metrics HTTP/queue/lock/storage content
  and secret redaction, rate-limit burst 429 with Retry-After and health
  exemptions; server timeout wiring, graceful in-flight shutdown drain, and
  shutdown-timeout errors in `cmd/parametron-pdm` tests.
- `internal/pdm/httpapi`: `/healthz`, bootstrap/runner/job-token authentication,
  project and repository endpoints, workspace checkout/check-in, presigned
  object upload and download, lock release, job trigger/inspection, runner
  register/heartbeat/pick/complete, strict JSON decoding, error envelope with
  details, and status mapping.
- `internal/pdm/runner`: runner config parsing, PDM protocol client, worker
  register/heartbeat/pick/complete loop, workspace materialization with digest
  verification, Engine CLI one-shot executor with timeout/cancellation and
  process-group cleanup, artifact collection/checksum validation/upload, and
  failure classification.
- `internal/pdm/e2e`: Hello CAD end-to-end proof through PDM HTTP API, Runner,
  and the real Engine CLI with the committed `testdata/hello-cad` fixture and
  controlled external runtime (locks, edit/check-in, stale base, runtime
  failure, deterministic/idempotent identities, audit queries, orphan recovery).
  See [Hello CAD End-to-End Proof](hello-cad-e2e.md).
- `internal/pdm/policy`: `.parametron` config schemas and validation diagnostics
  (unknown fields, duplicate keys, invalid values, cross-file references),
  default embedded template tree, canonical compiled policy determinism.
- `internal/pdm/service` and `internal/pdm/store` policy coverage: project
  bootstrap commits `.parametron` through the existing workspace/audit flow,
  compiled snapshot canonical equality, validate-without-persist, idempotent
  compile no-op, degraded fallback keeping the last working policy, recovery on
  valid config check-in, and policy compile audit metadata.
- `internal/pdm/httpapi` policy coverage: `POST
  /api/v1/projects/{project}/policy/validate` snapshot and current-head
  validation, auth/missing-project/unknown-request-field errors, and config
  repository exposure via repository endpoints.
- `internal/pdm/service` RBAC coverage: permission matrix across owner,
  mechanical, product-team, manager, outsider, internal-visibility baseline,
  and instance-admin actors; team membership bulk assignment/audit/error codes;
  workflow narrowing (`in-revision` hidden team and `done` read-only state with
  lock-release exception); compile protections for `orphaned_binding` and
  `self_lockout` including active-admin acceptance and membership self-lockout
  rejection; repo metadata value storage and audit.
- `internal/pdm/httpapi` RBAC coverage through `TokenAuthenticator`: non-admin
  401/403 enforcement for project/repo/workspace/policy/audit/membership
  surfaces, hidden/read-only states, and bootstrap instance-admin bypass.
- `internal/pdm/store` membership and metadata storage tests: replacement
  added/removed sets, deterministic ordering, user validation, and audit
  metadata.
- `internal/pdm/service` branch coverage: branch name validation, branch
  lifecycle/permissions/audit, unborn default branch listing, default-branch
  protection, prepared-intent deletion safety, branch-aware checkout/check-in
  with independent heads and idempotent replay, request-hash branch identity,
  global lock conflict across branches, disjoint stale-base rebase and overlap
  conflict on a branch, branch-aware recovery finalization, and branch-aware job
  triggering with audit metadata.
- `internal/pdm/httpapi` branch coverage: branch CRUD/list/get, slash-named
  branch routes, branch checkout/check-in, branch job trigger, error codes
  (`branch_exists`, `branch_not_found`, `invalid_branch_name`,
  `invalid_branch_start`, `default_branch_protected`).
- `internal/pdm/service` dependency/lock coverage: graph ingestion
  canonicalization/validation/cycles/permissions/latest lookup; dependency
  checkout transitive expansion with visited-set cycle protection and
  exclude_paths; atomic vs partial conflicts and read-only files; append
  server-side resolution (success, partial conflict, foreign/unknown group);
  compiled lease_hours null/positive and exclude policy updates; heartbeat
  extension and permissions; check-in lease extension; expired lock
  reclaim/recovery audit; transfer permission/target validation/audit; force
  unlock permissions/audit and policy authority change; invalid lock policy
  validation integration. Repository-scope lock coverage: repo vs file, repo
  vs dependencies, and repo vs repo conflict matrix in both directions; repo
  lock coverage of new paths and atomic branch creation/conflict rollback;
  lock_expires_at, heartbeat, transfer, release; new-file check-in under repo
  lock and clean clearing after check-in/release; reader access while locked.
- `internal/pdm/httpapi` dependency/lock coverage: dependency-graph PUT/GET and
  validation errors, dependency checkout, partial conflicts, checkout append,
  heartbeat, transfer, and force-unlock endpoints with audit verification and
  owner/foreign responses; repo-scope checkout without paths and release
  cleanup; active repository lock listing (empty, file/repo locks, expired
  exclusion, deterministic ordering, safe fields, 401/403); pull request diff
  (merge-base comparison, target-branch advance accuracy, binary CAD summary,
  path filter, limit/offset pagination, deterministic ordering, 401/403/404);
  project teams safe deterministic listing and access; approval settings GET
  resolved policy and PUT compiler validation, config PR open/update without
  direct default-branch mutation, repeated needed 0..3 updates, invalid
  team/needed rejection, and 401/403/404 responses; notification dynamic PR
  recipient roles (pr_author/reviewers) validation and resolution, actor
  self-notification exclusion, and review-requested/changes-requested/approved/
  merged PR notification events; build-time httpapi.Version override reflected
  on /healthz, /readyz, and parametron_pdm_build_info with t.Cleanup restore
  and env-gated ldflags contract verification.
- `internal/pdm/service` WorkItem coverage: Issue creation with typed field
  defaults/validation diagnostics, issue type/label checks, deterministic
  per-repo numbering and list filters, patch title/body/checklist/field/labels
  plus close/reopen transitions, RBAC read/write gates and outsider hidden
  repo, relations add/remove with self/duplicate/cycle/target errors, comments
  ordering/validation, linked-path validation/replacement, and audit/domain
  event payloads/counts.
- `internal/pdm/httpapi` WorkItem coverage: create/list/get/patch/close/reopen
  endpoints, validation error details diagnostics, comments, relations and
  removal, linked paths, and RBAC 403/404/409 flows.
- `internal/pdm/service` Pull Request coverage: PR creation/validation/head
  tracking, review permissions/status/commit validation and
  `pr.review_submitted`/`pr.approved` events, close/reopen/release state
  transitions, clean three-way text merge, binary copy and `lfs_objects`
  retention, conflict reporting (text/binary/delete-modify) with
  source/target resolution and untouched refs on conflict, merge commit
  ancestry/CAS, branch cleanup, and `pr.merged` audit metadata; config repo
  direct check-in rejection, PR target gating, policy-admin review/release
  permission and approval requirement, synchronous recompile on release, and
  degraded fallback/`policy_compile_failed` audit for invalid config PRs.
- `internal/pdm/httpapi` Pull Request coverage: dedicated PR create/list/get,
  head tracking, reviews/listing, close/reopen via work-items, conflict 409
  with resolution release, release RBAC/branch cleanup, config repo direct
  check-in 409, PR targeting default branch, approval-required gating, review
  permission, successful config release recompile, and PR event presence.
- `internal/pdm/service` workflow coverage: repo lifecycle first-checkin and
  manual transitions with locks_empty/ci_passed/metadata_required guard
  pass/fail and rule-context errors, read-only done state and in-revision
  hidden visibility narrowing, unmatched transition rejection,
  repo.metadata_changed/workflow audit evidence, PR auto reviewer/card_status
  on open and review submission, issue.opened/field_changed deterministic rule
  ordering and typed field updates, issue.sub_issues_completed on closing last
  child, PR release blocked by open blocking issues/sub-issues then released,
  metadata validation diagnostics, and compile-time rejection of unknown
  actions/guards/fields.
- `internal/pdm/httpapi` workflow coverage: GET/PATCH metadata effective values
  and validation errors, workflow_guard_failed 409 rule/guard context, passed
  CI job transition, unmatched transition 409, metadata audit events, PR open
  auto assignee/card_status and approval/review workflow transitions with
  event evidence.
- `internal/pdm/service` notification coverage: controlled-clock outbox
  debounce (not due before window), coalescing repeated same-actor/target/event
  updates into one row with merged diff-only summary (`coalesced_count`,
  lengths/counts, no body), separate rows for distinct event types, recipient
  resolution/filtering (team members, outsiders excluded, in-revision hidden
  team excluded), newest-first deterministic list ordering/filters/pagination,
  read state (single/all ownership), and bounded retry to terminal failed with
  `notification.failed` audit; hook coverage for issue.* events, pr.* events,
  repo.checkin/lock_acquired/transferred/force_unlocked/expired/metadata_changed/
  created, and `notification.dispatched` audit evidence.
- External notification endpoint coverage: endpoint CRUD/slug/config/target
  validation, duplicate/not-found errors, `notifications:manage` RBAC/outsider
  rejection, AES-GCM encryption at rest and response/audit/log secret redaction,
  config merge/secret rotation/clear/enabled toggles; outbox dispatch creating
  webhook (signed deterministic headers, HMAC verification, diff-only payload,
  recipient filtering) and email per-recipient deliveries for allowed users;
  coalesced diff payloads; hidden `in-revision` visibility resulting in no
  delivery; controlled-clock bounded retry/linear backoff/terminal failure,
  sanitized error/audit metadata, disabled-endpoint non-delivery, and HTTP
  management CRUD/RBAC/redaction flows.
- `internal/pdm/httpapi` notification coverage: authenticated inbox list and
  filters/validation, read single/all marking, recipient isolation, and live
  SSE stream via httptest client receiving an `event: notification` frame after
  dispatch with unauthorized rejected.
- `internal/pdm/recordpkg` and `internal/pdm/service` record-package coverage:
  manifest/family/outcome-scope/raw-evidence path validation, identity and
  duplicate rejection codes, object/size/digest integrity, atomic ingestion with
  job completion, exact payload/provenance/manifest preservation, raw evidence
  separation, artifact linking and download URLs, deterministic query filters
  (`family`, `outcome_key`, `identity_id`, `record_key`, `contract_path`,
  `plan_id`, `plan_hash`, `source_revision_id`, input kind/identity,
  `verification_outcome`, `failure_class`, job/package/commit) and pagination,
  rejection audit/retry behavior, and hidden-repository/outsider visibility
  filtering.
- `internal/pdm/httpapi` record coverage: repository and project record queries
  and filters/validation, record/package/job-package detail endpoints, job
  `record_package_id`, artifact/raw download links, 404/400/401 handling; real
  Engine CLI Hello CAD e2e asserts durable package/record/raw/artifact-file
  ingestion and stored family coverage.
- Project Manager view coverage: repo/work-item Board/Table/Roadmap payloads,
  compiled field projection and defaults, option-ordered board columns and
  unassigned grouping, deterministic table ordering/pagination, roadmap date
  ordering/bounds, live lock/job/PR/review summaries, filters and deterministic
  invalid filter/view/level errors, hidden in-revision/cross-team visibility,
  config-repo exclusion, project RBAC/outsider/401/403 flows, and HTTP query/
  path view routes.
- Production authentication coverage: PBKDF2 password hash/verify and token
  generation unit tests; service login by username/email, session expiry/revoke/
  logout, API token issue/list/use/expiry/revoke/logout, disable/enable token
  revocation, self/last-admin lockout protection, bootstrap credential
  ensure/authenticate/rotate/disable/restore, admin user CRUD/list/get/project-
  user lookup RBAC, and audit metadata/secret-redaction scans; HTTP tests for
  login/logout/me/tokens/users/bootstrap/project-users endpoints, validation
  codes, and 401/403/404/409 flows without leaking password/token material.
- Backup/restore coverage: deterministic repeated backup manifests, full
  Phase 3 state round-trip (record packages/raw links/artifact links, quota,
  fork/sync plans, webhook endpoints/outbox/deliveries, jobs/artifacts/runners,
  keys, encrypted endpoint decrypt after restore), object abstraction injection,
  target safety/non-empty refusal/force swap/idempotence/restartability, audit
  sidecars + restored DB audit, CLI JSON flows, and injected corruption/
  missing/truncated manifest, database, object, Git directory/file, key,
  schema migration, and DB object-reference failures with stable codes and
  untouched targets.
- Generic executor coverage: compiled template validation for valid/invalid
  shell/container definitions (command/script exclusivity, confined working
  directories, reserved/invalid env keys, artifact pattern escape, container
  image requirement, executor mismatch, timeout/capability validation);
  job definition resolution and persisted requirements; runner capability/
  version/adapter/scope/license eligibility; shell worker success with
  confined environment/working directory and checksummed artifact upload,
  nonzero exit/timeout/cancellation process-group kill; container worker with
  injected fake runtime artifact/log/environment boundary and failure/timeout/
  cancel classification; completion quota rejection/retry and executor audit
  metadata; runner config capability/executor flags.
- Hard fork/sync coverage: fork provenance fields/tag, copied Git refs/objects
  and lfs/artifact/record-package dependencies with artifact link remapping,
  source independence after fork, quota/visibility/RBAC/config-fork/duplicate
  slug failures, up-to-date preview/apply, explicit confirmation requirement,
  deterministic preview/apply with snapshot tag/sync branch/PR/idempotent
  replay, copied record context for synced commits, stale-plan marking/audit,
  conflict preview + explicit source resolution + audit, and HTTP fork/preview/
  apply/plan routes.
- Storage quota coverage: upload target reservation/zero/unlimited semantics,
  concurrent single-connection reservations, expiry/recovery cleanup, check-in
  reservation/finalization/atomic rejection before intent, logical digest dedup
  across project repositories, exact-boundary check-in, GC stability, quota
  shrink behavior, runner artifact target/completion plus record-package
  completion rejection and job-token retry, and HTTP quota
  create/read/update/validation/RBAC/audit coverage.

## Production Operations Documentation

Operational deployment, monitoring, backup schedule, upgrade/rollback, and
incident-recovery procedures are owned by the
[Production Operations Runbook](production-operations-runbook.md); verification
commands and test layers remain canonical in this document.

## Future Layers

Phase 1 tasks are complete. Later phases cover WorkItems/PR workflow, RBAC and
policy compilation, notifications, hard forks, Project Manager views, and
Studio. Bare Git tests use temporary directories and never depend on a remote or
network.

## Verification Commands

```bash
nix develop --command go test ./...
nix develop --command go vet ./...
```
