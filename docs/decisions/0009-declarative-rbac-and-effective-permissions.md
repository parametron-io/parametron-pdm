# ADR 0009: Declarative RBAC, Team Membership, and Effective Permissions

- Status: Accepted
- Date: 2026-12-25

## Context

Phase 2 task #13 requires evaluating compiled `.parametron` RBAC rules as a
permission ceiling, combining them with workflow-state narrowing, managing
concrete team memberships, and enforcing permissions across PDM APIs without
breaking the fixed bootstrap identity or introducing password login/sessions.

## Decision

- **Compiled policy as the only RBAC source:** Evaluation reads
  `compiled_policies.policy_blob_json` (via `Service.loadCompiledPolicy`), never
  YAML files directly. Permission atoms are `repo:read`, `repo:write`,
  `repo:checkout`, `repo:checkin`, `repo:approve`, `repo:admin`,
  `policy:admin`, `locks:force_unlock`, `locks:transfer`,
  `work-items:read`, `work-items:write`, `notifications:read`, and
  `notifications:manage`.
- **Identity boundary:** The fixed bootstrap token continues to resolve to the
  bootstrap user with `is_instance_admin = true`; instance admins bypass RBAC
  and workflow narrowing so operational recovery remains possible. Handler
  `Config.TokenAuthenticator` is an optional pluggable resolver for additional
  bearer tokens. Password login, external identity providers, sessions, token
  rotation, and user-management endpoints remain out of scope; `Store.CreateUser`
  exists for membership references and tests.
- **Concrete membership storage:** Migration `0005` adds `project_team_members`
  (`project_id`, `team_slug`, `user_id`, `assigned_by`, `created_at`, unique per
  project/team/user) and `repo_metadata_values` (`repo_id`, `field_key`,
  `value_json`, `updated_by`, `updated_at`). Team assignment APIs:
  - `GET /api/v1/projects/{p}/teams/{team}/members` — project members and
    instance admins; ordered by user id; unknown team returns `team_not_found`.
  - `PUT /api/v1/projects/{p}/teams/{team}/members` — requires `policy:admin`;
    body `{user_ids?, usernames?}` is unioned, deduplicated, and bulk-replaced;
    unknown users return `user_not_found`; records
    `project.team_members_updated` with deterministic `userIds`, `added`, and
    `removed` sets; rejects changes leaving no active `policy:admin` actor
    (`409 self_lockout`).
- **Effective permission = RBAC ceiling ∩ workflow narrowing:**
  - Instance admin: full allow, visible, no narrowing.
  - Project owner: implicit ceiling from the compiled `project_owner` role
    (during initial bootstrap before the first compile, the owner temporarily
    has full access to bootstrap `.parametron`).
  - Team members: union of permissions of roles mapped by compiled teams for
    memberships in `project_team_members`.
  - Visibility baseline: non-members get `repo:read` only for repositories with
    `internal` or `public` visibility (and visible project); private
    repositories/projects stay hidden. `.parametron` is readable by project
    members (read endpoints) regardless of team role.
  - Workflow narrowing is derived from compiled repository lifecycle rules:
    `set-repo-metadata` status actions combined with `hide-repo-from-teams`
    produce `hidden_teams_by_state` (`in-revision` hides `product-team` in the
    default template), and combined with the new `set-repo-readonly` action
    produce `read_only_states` (`done` in the default template). Current state
    comes from `repo_metadata_values` for field `status` (falling back to the
    compiled field default). Narrowing only removes permissions/visibility, never
    widens them. Read-only states remove `repo:write`, `repo:checkout`,
    `repo:checkin`, `repo:approve`, `locks:force_unlock`, and
    `locks:transfer`; lock release remains allowed for existing locks.
  - Hidden states remove repository visibility and all repo access for matching
    teams. The metadata transition API and workflow guard execution belong to
    task #18; this task adds the state storage, `repo.metadata_changed` audit,
    and narrowing evaluation.
- **Endpoint permission matrix (non-admin):**
  - Project/repo reads: project visibility/membership + `repo:read` (or
    visibility baseline); lists are filtered per actor and hidden/unreadable
    repos are omitted; direct access to forbidden resources returns
    deterministic `403 forbidden`.
  - Create project: any authenticated actor becomes owner. Create repository:
    `repo:admin`.
  - Upload target: `repo:checkin` or `repo:write`; checkout: `repo:checkout`;
    check-in: `repo:checkin`; lock release: `repo:checkout` or `repo:write`
    (allowed in read-only states for cleanup). `.parametron` write operations
    additionally require `policy:admin`.
  - Job trigger: `repo:write`; job inspection: `repo:read`.
  - Policy validate, policy compile hook, audit query, team membership write:
    `policy:admin`.
- **Compile-time protections:** The config compile hook and policy validation
  apply database-aware diagnostics after pure schema compilation:
  - `orphaned_binding` (`rbac/teams.yaml`, path `teams`): an active
    `project_team_members` row references a team removed from the candidate
    policy.
  - `self_lockout` (`rbac/roles.yaml`, path `roles`): the candidate policy
    would leave zero active `policy:admin` actors, counting the project owner
    only when compiled `project_owner` grants `policy:admin`, plus members of
    teams whose compiled role grants it (instance admins excluded).
  Protection failures behave like schema failures: config check-in stays
  committed, last working compiled policy remains active, project is marked
  `degradedPolicy`, and `policy_compile_failed` audit metadata carries the
  structured diagnostics; validation returns the same diagnostics without
  persistence.

## Consequences

- Authorization is deterministic, centralized in the service layer, and
  exercised through HTTP with injectable non-bootstrap actors.
- RBAC/policy changes cannot orphan active memberships or silently remove the
  last project administrator.
- Workflow-state visibility and read-only states work from the first lifecycle
  configuration without hardcoding status names in PDM code.

## Boundaries and follow-ups

- Login/sessions/API-token issuance and user CRUD APIs remain later work;
  current HTTP deployments authenticate non-bootstrap actors only through the
  pluggable authenticator boundary.
- WorkItem action atoms are defined and ready but their API surfaces arrive in
  task #16; workflow automation guards/actions and metadata transitions arrive
  in task #18; notification access arrives in task #19.
- Lock `force_unlock`/`transfer` operations are permission atoms already
  enforced where lock surface exists; lease/transfer APIs arrive in task #15.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [ADR 0008: Config Repository and Policy Compiler](0008-config-repository-and-policy-compiler.md)
