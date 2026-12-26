# ADR 0020: Deterministic Two-Level Project Manager Views

- Status: Accepted
- Date: 2026-12-26

## Context

Task #34 delivers read-only Project Manager read models at two levels:
repository/product portfolio views and engineering work-item views in Board,
Table, and Roadmap forms, deterministic under compiled metadata, RBAC/workflow
narrowing, and live lock/CI/PR state.

## Decision

- **Routes:** project-scoped read APIs
  `GET /api/v1/projects/{project}/views/{repo|work-items}?view=board|table|roadmap`
  and path-selected `GET /api/v1/projects/{project}/views/{repo|work-items}/{board|table|roadmap}`.
  Read-only; no mutation endpoints in views. Requires visible project +
  `repo:read`; work-item views additionally require per-repo
  `work-items:read`. Unknown/invalid level or view returns `400 invalid_view`;
  unknown/invalid filters return `400 invalid_view_filter` with deterministic
  messages.
- **Field projection:** `fields` projects compiled `metadata/repo.yaml` (repo
  level) or `metadata/issues-pr.yaml` (work-items level) in schema order with
  key/type/required/options/default. Repo items use effective metadata
  (schema defaults overlaid by stored values); work-item items use hydrated
  typed fields from the WorkItem core. `.parametron` config repositories are
  excluded from both levels; only repositories and work items passing current
  visibility, RBAC ceiling, and workflow narrowing (`in-revision` hidden teams)
  are included per item.
- **Board:** `group_field` is `status` (repo) or `card_status` (work-items)
  when compiled as single-select, otherwise the first compiled single-select
  field (work-items fallback `state`); columns are emitted in compiled option
  order with deterministic counts and `items` arrays; items whose value is not
  an option are placed in one trailing `unassigned` column only when present.
  Boards are ordered by repository slug (repo) or repository slug then work-item
  number (work-items).
- **Table:** deterministic rows in the same repository-slug/work-item-number
  order with projected fields, labels, relations, reviews/review_state, and
  live summaries. `limit` (1..200 default 50) / `offset` paginate rows while
  `total` reports matching items before pagination.
- **Roadmap:** `date_field` is `target_date` (repo) or `due_date` (work-items)
  when compiled as date, otherwise the first compiled date field. Only items
  with a valid `YYYY-MM-DD` value are included, optionally bounded by inclusive
  `date_from`/`date_to` (valid only on roadmap); sorted by date ascending then
  stable item key (repo slug; repo slug + number for work items). Undated
  items remain in Table/Board but are excluded from Roadmap.
- **Filters:** repo level supports `status`/`priority` (compiled single-select
  options) and `owner_team` (compiled team slug); work-items level supports
  `kind` (issue|pr), `state` (open|closed|released), `issue_type` (compiled
  slug), `card_status`/`priority` (compiled options), `assignee` (existing
  user), `owner_team` (compiled team), `label` (compiled label), and `repo_id`
  (repository within project). Level-inappropriate filters, unknown query keys,
  duplicate values, invalid dates/ranges, or invalid option/team/user/label
  identifiers fail deterministically with `invalid_view_filter`.
- **Live summaries:** each item includes `live` with `active_locks` count,
  `open_pull_requests` count, latest job id/status for its repository; work-item
  items additionally include PR review count/approved count and live PR source
  head SHA. View `summary` carries deterministic matching counts
  (`repositories`/`work_items`, open work items, open PRs, and active locks
  summed across visible repositories without double counting). Responses contain
  no server timestamps, so identical state yields identical payloads.
- **Tests:** service tests cover repo/work-item Board/Table/Roadmap payloads,
  field/meta defaults, grouping/column/unassigned ordering, live lock/job/PR
  summaries, review state, filters and pagination, invalid filter/level/view
  errors, hidden `in-revision` visibility, config-repo exclusion, project RBAC,
  and roadmap date ordering/bounds; HTTP tests cover query parsing, path/query
  view agreement, deterministic errors, routes, and RBAC/401/403.

## Consequences

- Studio and other clients consume deterministic, permission-filtered Project
  Manager view payloads from PDM without duplicating metadata/RBAC/workflow
  interpretation or introducing server-time nondeterminism.
- Unknown filters and invalid option values fail loudly rather than silently
  returning misleading views.

## Boundaries

This decision does not implement Studio UI rendering/interaction, drag-and-drop
mutations, arbitrary user-saved view configurations, external BI/export,
notification UI, or new workflow rules beyond reading compiled policy.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
- [ADR 0009: Declarative RBAC](0009-declarative-rbac-and-effective-permissions.md)
- [ADR 0012: WorkItem Core](0012-workitem-core-issues.md)
- [ADR 0014: Workflow Engine](0014-workflow-engine.md)
