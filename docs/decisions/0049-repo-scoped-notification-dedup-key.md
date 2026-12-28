# ADR 0049: Repository-Scoped Notification Outbox Dedup Keys

- Status: Accepted
- Date: 2026-12-28

## Context

The notification outbox debounce/coalescing dedup key omitted `repo_id`, so the
same actor/target/rule/event in two repositories of one project (for example
PR #1 in two repos, or issue #1 in two repos) coalesced into one pending row
and one repo's notification was lost.

## Decision

- Include `repo_id` in every enqueue dedup key:
  `project:<p>:repo:<r>:rule:<name>:event:<type>:actor:<id>:target:<type>:<id>`
  (repository-less events use `repo:0`). Same-repository repeated events still
  coalesce exactly as before.
- Migration `0022` rewrites legacy-format pending outbox keys using the
  `repo_id` stored in each row's JSON payload (0 when absent and JSON valid),
  preserving status/debounce/payload so pre-upgrade pending notifications are
  delivered normally and can still coalesce with new events in their repo.
  Rows with malformed payload/key shapes are left untouched and remain
  dispatchable via the normal due-row loop.

## Consequences

- Repository events in different repos no longer merge together, while
  same-repo debounce coalescing and dispatch behavior are unchanged.
- Upgrade never drops or stalls pending legacy outbox rows.
