# Documentation Map

Documentation follows one ownership rule:

> one fact -> one canonical documentation owner -> references elsewhere

## Canonical product documentation (`parametron-docs`)

Product-level architecture, ownership boundaries, and the PDM design manifest
are maintained in `parametron-docs`:

| Topic | Canonical location |
| --- | --- |
| Product system flow and component ownership | [System Overview](https://github.com/parametron-io/parametron-docs/blob/main/docs/architecture/system-overview.md) |
| Repository ownership boundaries | [Repository Boundaries](https://github.com/parametron-io/parametron-docs/blob/main/docs/architecture/repo-boundaries.md) |
| PDM architecture, data model, API surface, phased roadmap, and adopted engineering lessons | [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md) |
| Engine CLI, adapter, and record contracts | [Engine Documentation](https://github.com/parametron-io/parametron-docs/blob/main/docs/engine/README.md) |
| Engine record-package ingestion and ownership boundary | [PDM Engine Record-Package Ingestion Boundary](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/record-package-ingestion.md) |

## Repository-local documentation (`parametron-pdm`)

| Topic | File |
| --- | --- |
| Production deployment, configuration, security, monitoring, backup scheduling, upgrades, and incident recovery | [Production Operations Runbook](production-operations-runbook.md) |
| Phase 1 Hello CAD end-to-end proof and exit evidence | [Hello CAD End-to-End Proof](hello-cad-e2e.md) |
| Repository architecture and subsystem invariants | [Architecture and Invariants](architecture.md) |
| Local build, run, and storage layout | [Local Development](local-development.md) |
| Container image, Compose usage, and GHCR publishing | [Running with Docker](docker.md) |
| Server-wide settings in `server-config.git` / `server.yaml` | [Server-Wide Settings](server-settings.md) |
| Legacy compiled-policy migration via `.parametron` config PR and stuck read-only repository recovery | [Legacy Policy Migration Guide](legacy-policy-migration.md) |
| Test layers and verification commands | [Testing Strategy](testing-strategy.md) |
| Hybrid backup/restore operator runbook | [Backup and Restore Runbook](backup-restore-runbook.md) |
| Online backup consistency, barrier, staging, and free space | [Online Backup](online-backup.md) |
| Fixed server tasks, schedules, self-managed backups, retention, and audit | [Tasks and Self-Managed Backups](tasks.md) |
| Server-wide admin webhooks, event payload, delivery, and audit | [Server-Wide Webhooks](server-webhooks.md) |
| S3 object storage adapter configuration and local/remote migration | [Object Storage Adapter and Migration](object-storage-migration.md) |
| SQLite storage and migration decisions | [ADR 0001](../decisions/0001-sqlite-storage.md) |
| Bare Git and object storage separation | [ADR 0002](../decisions/0002-bare-git-and-object-storage.md) |
| Check-in commit serialization and branch ref race handling | [ADR 0003](../decisions/0003-checkin-commit-serialization.md) |
| Engine CLI invocation boundary | [ADR 0004](../decisions/0004-engine-cli-invocation.md) |
| Studio file attributes and content-cache contract | [ADR 0005](../decisions/0005-studio-file-attributes-and-cache.md) |
| Bootstrap identity and bearer-token authentication | [ADR 0006](../decisions/0006-bootstrap-identity-and-bearer-auth.md) |
| Runner protocol and job lifecycle | [ADR 0007](../decisions/0007-runner-protocol-and-job-lifecycle.md) |
| `.parametron` project config repository and policy compiler | [ADR 0008](../decisions/0008-config-repository-and-policy-compiler.md) |
| Declarative RBAC, team membership, and effective permissions | [ADR 0009](../decisions/0009-declarative-rbac-and-effective-permissions.md) |
| Repository branch model and branch-aware workspace flows | [ADR 0010](../decisions/0010-branch-model-and-branch-aware-flows.md) |
| Dependency lock scope, reference graph cache, and lock policy | [ADR 0011](../decisions/0011-dependency-locks-and-lock-policy.md) |
| WorkItem core for Issues with typed fields, relations, and comments | [ADR 0012](../decisions/0012-workitem-core-issues.md) |
| Pull request lifecycle, reviews, hybrid release merge, and config gating | [ADR 0013](../decisions/0013-pull-request-lifecycle-and-hybrid-merge.md) |
| Workflow engine for repository lifecycle and Issue/PR automation | [ADR 0014](../decisions/0014-workflow-engine.md) |
| Native in-app notification engine with outbox, debounce, and SSE | [ADR 0015](../decisions/0015-notification-engine.md) |
| Engine record-package ingestion boundary (canonical policy pointer) | [ADR 0016](../decisions/0016-record-package-ingestion-boundary.md) |
| Durable Engine record-package ingestion and query APIs | [ADR 0017](../decisions/0017-record-package-ingestion-and-query.md) |
| Deterministic project storage quota enforcement | [ADR 0018](../decisions/0018-storage-quota-enforcement.md) |
| Hard fork provenance and two-stage intentional sync | [ADR 0019](../decisions/0019-hard-fork-and-sync.md) |
| Deterministic two-level Project Manager views | [ADR 0020](../decisions/0020-project-manager-views.md) |
| Optional external notification adapters (webhook/email) | [ADR 0021](../decisions/0021-external-notification-adapters.md) |
| Generic shell/container runner executors and job definitions | [ADR 0022](../decisions/0022-generic-runner-executors.md) |
| Hybrid backup and restore for SQLite, object storage, and bare Git | [ADR 0023](../decisions/0023-hybrid-backup-restore.md) |
| Online consistent hybrid backups and Git no-GC | [ADR 0071](../decisions/0071-online-consistent-hybrid-backups.md) |
| Fixed server tasks, schedules, and self-managed backups | [ADR 0072](../decisions/0072-server-tasks-and-self-managed-backups.md) |
| Server-wide admin webhooks | [ADR 0073](../decisions/0073-server-wide-admin-webhooks.md) |
| Sign-in attempt wait and 429 | [ADR 0074](../decisions/0074-sign-in-attempt-wait.md) |
| Production user authentication, sessions, API tokens, and user administration | [ADR 0024](../decisions/0024-production-user-authentication.md) |
| Production server configuration, topology, middleware hardening, and observability | [ADR 0025](../decisions/0025-production-server-configuration-and-observability.md) |
| S3/MinIO-compatible object storage adapter and presigned URLs | [ADR 0026](../decisions/0026-s3-object-storage-adapter.md) |
| Runner credentials, state transitions, and job cancel/retry/stale recovery | [ADR 0027](../decisions/0027-runner-credentials-and-job-lifecycle.md) |
| Webhook/SMTP delivery security and local key rotation | [ADR 0028](../decisions/0028-delivery-security-and-key-rotation.md) |
| Deterministic audit JSONL export and external delivery observability | [ADR 0029](../decisions/0029-audit-export-and-delivery-observability.md) |
| WorkItem attachments with immutable object storage, quota, and RBAC | [ADR 0030](../decisions/0030-workitem-attachments.md) |
| Real Engine+FreeCAD cross-repository release gate | [ADR 0033](../decisions/0033-real-engine-freecad-release-gate.md) |
| Real Engine+FreeCAD release gate guide | [Release Gate](release-gate.md) |
| Bounded opt-in load/failure/upgrade production validation stages | [ADR 0034](../decisions/0034-bounded-opt-in-production-validation-stages.md) |
| Repository approval workflow policy schema | [ADR 0035](../decisions/0035-repository-approval-policy-schema.md) |
| Approval policy compatibility fallback for legacy compiled policies | [ADR 0036](../decisions/0036-approval-policy-compatibility-fallback.md) |
| Pull request self-approval rule and sole policy-admin exception | [ADR 0037](../decisions/0037-pull-request-self-approval-and-sole-policy-admin-exception.md) |
| Approval policy enforcement and last check-in actor exclusion | [ADR 0038](../decisions/0038-approval-policy-enforcement-and-last-checkin-actor-exclusion.md) |
| Default-branch direct check-in guard | [ADR 0039](../decisions/0039-default-branch-direct-checkin-guard.md) |
| Unresolved changes-requested release blocker | [ADR 0040](../decisions/0040-unresolved-changes-requested-release-blocker.md) |
| Repository completion on the pr.merged workflow event | [ADR 0041](../decisions/0041-repository-completion-on-pr-merged.md) |
| Check-in merge authorization and revision resubmit transition | [ADR 0042](../decisions/0042-checkin-merge-authorization-and-revision-resubmit.md) |
| Ask-to-review-again dismissals and config requester eligibility | [ADR 0043](../decisions/0043-request-review-dismissals-and-config-requester-eligibility.md) |
| Unified pull request mergeability and release readiness | [ADR 0044](../decisions/0044-unified-pr-mergeability-and-release-readiness.md) |
| Durable merge intents and pull request merge recovery | [ADR 0045](../decisions/0045-durable-merge-intents-and-recovery.md) |
| Atomic new-branch creation during checkout | [ADR 0046](../decisions/0046-atomic-checkout-branch-creation.md) |
| Checkout lock expiry and scope-aware lock-group append | [ADR 0047](../decisions/0047-checkout-lock-expiry-and-scope-aware-append.md) |
| Optional check-in commit message and request-hash contract | [ADR 0048](../decisions/0048-optional-checkin-message-and-request-hash.md) |
| Repository-scoped notification outbox dedup key | [ADR 0049](../decisions/0049-repo-scoped-notification-dedup-key.md) |
| Repository-scope checkout locks (`scope: repo`) | [ADR 0050](../decisions/0050-repo-scope-checkout-locks.md) |
| Active repository locks listing API | [ADR 0051](../decisions/0051-active-repository-locks-listing.md) |
| Pull request changed files and diff endpoint | [ADR 0052](../decisions/0052-pull-request-diff-endpoint.md) |
| Project teams list and approval settings read/update endpoints | [ADR 0053](../decisions/0053-project-teams-and-approval-settings-endpoints.md) |
| Dynamic PR notification recipients (pr_author/reviewers) and actor exclusion | [ADR 0054](../decisions/0054-dynamic-pr-notification-recipients-and-actor-exclusion.md) |
| Build-time server version injection (`-ldflags -X`) | [ADR 0055](../decisions/0055-build-time-server-version-injection.md) |
| Versioned server-wide settings in `server.yaml` | [ADR 0056](../decisions/0056-server-settings-server-yaml.md) |
| First-server setup with a setup code | [ADR 0057](../decisions/0057-first-server-setup.md) |
| Webhook delivery when the actor is the only recipient | [ADR 0058](../decisions/0058-webhooks-actor-only-recipient.md) |
| Job-written file safety and job process cleanup | [ADR 0060](../decisions/0060-runner-job-files-and-process-cleanup.md) |
| Runner Docker image with Engine and FreeCAD 1.1.4 | [ADR 0061](../decisions/0061-runner-docker-image.md) |
| Streaming check-in and merge content | [ADR 0062](../decisions/0062-streaming-checkin-and-merge-content.md) |
| Runner exit after name-not-found timeout in the image | [ADR 0063](../decisions/0063-runner-exit-on-name-not-found.md) |
| Server roles and project, repository, and storage limits | [ADR 0064](../decisions/0064-server-roles-and-limits.md) |
| Server settings admin HTTP API and additional defaults | [ADR 0065](../decisions/0065-server-settings-http.md) |
| Repository defaults, visibility following, file limits, and merged branch cleanup | [ADR 0066](../decisions/0066-repository-defaults-and-settings.md) |
| Admin server status, storage self-test, and server-wide email | [ADR 0067](../decisions/0067-server-status-and-server-email.md) |
| Admin server status and server-wide email | [Server Status and Server-Wide Email](server-status-and-server-email.md) |
| User management, temporary passwords, and password change | [ADR 0068](../decisions/0068-user-management-and-password-change.md) |
| User management and password change | [User Management and Password Change](user-management.md) |
| Admin project inventory, ownership, limits, and storage sizes | [ADR 0069](../decisions/0069-admin-projects-inventory-and-management.md) |
| Admin jobs and activity | [ADR 0070](../decisions/0070-admin-jobs-and-activity.md) |
| Admin projects inventory and management | [Admin Projects](admin-projects.md) |
| Admin jobs and activity lists | [Admin Jobs and Activity](admin-jobs-activity.md) |
| Server-wide settings file and behavior | [Server-Wide Settings](server-settings.md) |
| Production validation targets and CI stages | [Production Validation](production-validation.md) |
| Read-only repository browsing, commit history, and diffs | [ADR 0031](../decisions/0031-read-only-repository-browsing.md) |
| Project and repository lifecycle management (rename, archive, delete, retention) | [ADR 0032](../decisions/0032-project-repository-lifecycle.md) |
| Project/repository lifecycle operator runbook | [Project/Repository Lifecycle Runbook](project-repository-lifecycle-runbook.md) |

## OpenAPI

The OpenAPI description of the product-facing API lives in
[`api/openapi.yaml`](../../api/openapi.yaml).
