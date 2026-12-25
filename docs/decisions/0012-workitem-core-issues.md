# ADR 0012: WorkItem Core for Issues with Typed Fields, Relations, and Comments

- Status: Accepted
- Date: 2026-12-25

## Context

Phase 2 task #16 establishes the shared repository-scoped WorkItem core for
Issues: deterministic numbering, typed custom fields from compiled
`metadata/issues-pr.yaml`, labels, Issue type restrictions, `sub_issue`/
`blocks` relations, linked repository paths, comments, RBAC enforcement, and
durable audit/domain events for later workflow/notification tasks.

## Decision

- **Schema (migration `0008`):** `work_items` (repo-scoped `number` unique per
  repo, `kind issue|pr`, `issue_type_slug`, `title`, `body`, `state
  open|closed|released`, `author_id`, source/target branch, `head_sha`,
  `labels_json`, timestamps, `closed_at`), `work_item_metadata_values`,
  `work_item_relations` (`sub_issue|blocks`, unique directed edge, self-check),
  `work_item_linked_paths`, and `work_item_comments`. PR fields remain empty for
  Issues; later PR tasks extend the shared core.
- **Numbering and ordering:** Issue creation allocates `MAX(number)+1` per
  repository inside the insert transaction; failed validation never consumes a
  number. Lists are ordered by `number ASC`; filters `kind`, `state`, and
  `issue_type` are validated. Hydrated detail includes typed `fields`, sorted
  `labels`, sorted `linked_paths`, and relations touching the item ordered by
  relation type, source number, target number, id.
- **Typed fields from compiled policy:** `CreateIssue`/`PatchWorkItem` load
  `compiled_policies` and validate `issue_type` against compiled issue types,
  apply field defaults for allowed fields, enforce required fields, and reject
  unknown fields, fields not allowed for the chosen issue type, invalid
  values, and invalid/duplicate labels with deterministic
  `invalid_work_item_fields` diagnostics (`field`, `code`, `message`; codes
  include `unknown_field`, `not_allowed_for_issue_type`, `missing_required`,
  `invalid_value`, `unknown_reference`, `duplicate_value`). Supported field
  types are `string`, `single-select`, `multi-select`, `labels`, `user`,
  `team`, `date`, `number`, and `boolean`. Field-level RBAC ceiling checks:
  writes require `work-items:write`, reads require `work-items:read`;
  `user` values must reference an existing project-scope user (project
  owner/team member/instance admin), and `team` values must reference compiled
  RBAC teams. The default issues-pr template adds an `owner_team` team field.
- **Patch semantics:** `PATCH` updates title, body, state, labels, and field
  overrides; a `null` field removes the override and re-applies the schema
  default when present. State transitions via patch/close/reopen are
  open↔closed (idempotent when unchanged); other transitions return
  `invalid_work_item_state` (open only closes; closed only reopens).
- **Audit/domain events:** `issue.opened` on create; `issue.title_changed`
  (`oldTitle`/`newTitle`), `issue.body_edited` (lengths), `issue.checklist_toggled`
  (Markdown checkbox state transitions with counts), `issue.field_changed`
  (sorted changed field keys including `labels` when labels changed),
  `issue.closed`/`issue.reopened`, plus `issue.comment_added`,
  `issue.relation_added`/`issue.relation_removed`, and
  `issue.linked_paths_updated`. Events are written in the same transaction as
  the domain mutation with repo scope and actor/origin/IP metadata, providing
  durable hooks for T8.
- **Relations:** `POST /work-items/{n}/relations` accepts `relation_type` (or
  alias `type`) `sub_issue|blocks` and `target_number`. Both relation types are
  directed edges (`src → dst`) and must be acyclic: self-relations return
  `invalid_relation`, duplicate edges `relation_exists`, cycles
  `relation_cycle`; targets must exist in the same repository
  (`work_item_not_found`). `DELETE /work-items/{n}/relations/{type}/{target}`
  removes only the directed edge and returns `relation_not_found` when absent.
- **Linked paths and comments:** `PUT/GET /work-items/{n}/linked-paths`
  bulk-replace/get repository-relative paths (deduplicated, sorted,
  `ValidateRepoPath`); comments are add/list only with non-empty body
  validation (`invalid_comment`), author metadata, and ascending id ordering.
- **Permissions:** Issue read/list/get/comments/linked paths/relations
  visibility require `work-items:read`; create/patch/state/comment/relation/
  linked-paths mutations require `work-items:write`; repo visibility/hidden
  and workflow narrowing from #13 apply; `.parametron` work item writes also
  require `policy:admin` via the shared repo permission helper.

## Consequences

- Issues have deterministic identities/ordering and schema-validated typed
  fields grounded in the compiled policy cache.
- Relations are safe partial orders (no cycles/self-edges), and all mutations
  leave auditable domain events that later automation and notifications can
  consume without re-deriving diffs.

## Boundaries and follow-ups

- PR-specific lifecycle/reviews/merge fields and APIs arrive in task #17;
  workflow guards/actions/card automation in #18; notification dispatch in #19.
- Binary issue attachments/object storage policy remains deferred; comments
  and text fields are in scope only.
- No issue type change on patch and no comment edit/delete endpoints are added
  in this task.
- User/team typed-field values validate against project scope and compiled
  teams; per-field custom permission metadata beyond the WorkItem atoms and
  reference checks is not introduced.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [ADR 0008: Config Repository and Policy Compiler](0008-config-repository-and-policy-compiler.md)
- [ADR 0009: Declarative RBAC](0009-declarative-rbac-and-effective-permissions.md)
