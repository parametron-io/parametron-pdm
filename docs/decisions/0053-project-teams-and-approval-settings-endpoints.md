# ADR 0053: Project Teams and Approval Settings Endpoints

- Status: Accepted
- Date: 2026-12-29

## Context

Clients need to list project teams and read/update the minimal approval policy
(`team`, `needed` 0..3, `ask_again`) without editing `.parametron` YAML
directly. PDM already compiles and validates the approval policy and enforces
policy-admin/owner authorization, but had no dedicated APIs.

## Decision

- Add authenticated `GET /api/v1/projects/{project}/teams` requiring project
  access (visible project member or instance admin). It returns
  `{project_slug, teams:[{slug,name}]}` from the compiled RBAC team catalog,
  sorted deterministically by `slug` then `name`, exposing only safe slug/name
  fields. Missing project returns `404 not_found`; authenticated users without
  project access return `403 forbidden`; unauthenticated requests return `401`.
- Add authenticated `GET /api/v1/projects/{project}/settings/approval`
  returning the existing resolved `EffectiveApprovalPolicy` shape
  (`team`, `needed`, `ask_again`, `defaulted`, `reason`) using the existing
  read-only resolver (including compatibility fallback and corrupt-compiled
  policy failure behavior; no silent zero-approval fallback).
- Add `PUT /api/v1/projects/{project}/settings/approval` accepting
  `{team, needed, ask_again}`. Requires policy:admin (or project owner/instance
  admin via existing RBAC) and an active project; non-authorized project
  members/outsiders get `403 forbidden`, missing project `404 not_found`,
  archived project `409 project_archived`, unauthenticated `401`.
- Validate requested values through the existing policy compiler over the full
  candidate config snapshot plus policy protection diagnostics: empty/unknown
  team returns `400 invalid_team`, out-of-range `needed` (`<0` or `>3`) returns
  `400 invalid_needed`, other compiler diagnostics return `400 invalid_policy`
  with diagnostics in `details`. Validation never bypasses the existing
  compiler/validator.
- On valid input PDM opens or updates a pull request on the project's
  `.parametron` config repository instead of mutating its default branch:
  loads the default branch snapshot (or the existing open approval-settings PR
  branch), updates `workflows/repo-lifecycle.yaml`'s `approval` section while
  preserving all other policy, commits to a deterministic `approval-settings`
  branch (or a fresh `approval-settings-<n>` branch if a stale branch exists
  without an open PR), and opens/reuses the open config PR targeting `main`.
  The default branch head and compiled effective policy remain unchanged until
  that PR is reviewed and released through the normal config PR flow.
- `PUT` returns a PR summary with PR number and branch both at top level and
  nested under `pull_request` (`number`, `pull_request_number`, `branch`,
  `pull_request_branch`, `target_branch`, `state`, `title`, `repo_id`,
  `commit_sha`, `created`, `updated`). Repeating PUT while the PR is open
  updates the same branch/PR (`updated=true`).
- Out of scope: creating/deleting teams, arbitrary YAML editing, diagram
  editors, Studio UI.

## Consequences

- Clients have typed endpoints for teams and approval settings; every policy
  change is reviewable and validated through the existing config PR path.
- Repeated updates coalesce into the same open PR rather than opening duplicate
  config PRs.

## Verification

- Service tests cover deterministic team listing and access; default/configured
  approval resolution; PUT opening a config PR without changing the default
  branch; repeated updates reusing the same PR/branch for needed 0/1/2/3 and
  ask_again values; invalid team/needed rejection without moving the branch;
  and forbidden/outsider/missing-project errors.
- HTTP tests cover 401/403/404 on teams/settings, safe team payload fields,
  default settings, PUT created/updated PR summary shape and branch/PR state,
  unchanged default branch head, validation error codes, and authorization.
