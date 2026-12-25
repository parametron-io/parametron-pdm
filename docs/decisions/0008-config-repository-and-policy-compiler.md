# ADR 0008: `.parametron` Project Configuration Repository and Policy Compiler

- Status: Accepted
- Date: 2026-12-25

## Context

Phase 2 requires every project to carry declarative RBAC, metadata, workflow,
notification, and lock policy in a project-owned `.parametron` repository
(PDM Design Manifest §5–§6, §10.1 A). PDM must validate candidate changes
before commit, compile accepted policy into a deterministic cache, and degrade
safely when a committed change cannot compile.

## Decision

- **Project config repository:** `POST /api/v1/projects` creates the project
  and then bootstraps a reserved repository with slug `.parametron`
  (`is_config_repo = 1`, `repositories.default_branch = main`, visibility equal
  to the project visibility) and links it through `projects.config_repo_id`.
  Client repository creation still rejects the reserved slug through normal
  slug validation.
- **Template bootstrap via existing paths:** The default template tree is
  embedded in the PDM binary (`internal/pdm/policy/templates`) and committed by
  the same flow as user repositories: content-addressed object upload, bare Git
  commit, checkout/check-in write-ahead intent with repository-global locks, and
  append-only audit events (`repo.created` with `isConfigRepo`, lock events,
  `repo.checkin`, `policy_compiled`). Project members can read `.parametron`
  through the existing repository endpoints.
- **Config schema:** Required files and schemas live in
  `internal/pdm/policy`: `rbac/teams.yaml`, `rbac/roles.yaml`,
  `metadata/repo.yaml`, `metadata/issues-pr.yaml`,
  `workflows/repo-lifecycle.yaml`, `workflows/issues-pr.yaml`,
  `notifications/rules.yaml`, `policies/lock.yaml`, `templates/ci.yaml`,
  `templates/issue/default.md`, and `templates/pr.md`. Unknown YAML fields and
  duplicate mapping keys are rejected; cross-file references (team roles,
  permission atoms, metadata fields, issue types, lock permissions) produce
  `unknown_reference` diagnostics. Diagnostics carry stable codes and
  file/path locations, are deduplicated, and are sorted deterministically.
  YAML parsing uses `gopkg.in/yaml.v3`; no other new external dependency is
  introduced.
- **Compiled policy cache:** Migration `0004` adds `compiled_policies`
  (`project_id`, `config_commit_sha`, `policy_blob_json`, `updated_at`) and
  `projects.degraded_policy`. A valid snapshot compiles to one canonical JSON
  blob with fixed struct field order and sorted map keys. Re-saving the same
  commit and blob with an undegraded project is an idempotent no-op (no new
  audit event). Successful compiles clear `degraded_policy` and record
  `policy_compiled`; failed compiles leave the previous row untouched, set
  `degraded_policy = 1`, and record `policy_compile_failed` with structured
  diagnostics in audit metadata.
- **Compile triggers and hook:** Any check-in that finalizes a commit in the
  config repository recompiles synchronously through the same hook used by
  recovery finalization. `Service.CompileProjectPolicy(projectSlug, commitSHA)`
  exposes the hook for the later config-repo PR release flow; validation
  failures are recorded as degraded state rather than failing the already
  durable commit.
- **Pre-commit validation API:** `POST
  /api/v1/projects/{project}/policy/validate` accepts either a complete
  candidate `files` snapshot (path to content) or an empty object to validate
  the current config repository head. It returns `{valid, diagnostics}` and
  never persists a compiled policy or changes degraded state.
- **Project exposure:** `Project` responses include `configRepoId` and
  `degradedPolicy`; repository listings include the config repository with
  `isConfigRepo = true`.

## Consequences

- Policy validation and compilation are deterministic, testable offline, and
  independent of Studio.
- A bad committed policy change cannot break the last working policy; the
  project clearly reports degraded state and audit evidence.
- Later Phase 2 tasks consume `compiled_policies` for RBAC, locking policy,
  workflow automation, and notifications without re-parsing YAML.

## Boundaries and follow-ups

- This decision does not enforce RBAC yet (task #13), does not require PR +
  `policy:admin` review for config changes (task #17), and does not execute
  workflow or notification rules (tasks #18/#19).
- Direct check-in to the config repository default branch is temporarily
  accepted and compiled; config-repo PR gating and direct-push rejection are
  added by the PR lifecycle task.
- Credentials/secrets are not part of the config repository schema; external
  notification endpoint secrets remain a Phase 3 concern.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [ADR 0001: SQLite Storage](0001-sqlite-storage.md)
- [ADR 0006: Bootstrap Identity and Bearer Auth](0006-bootstrap-identity-and-bearer-auth.md)
