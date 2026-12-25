# ADR 0013: Pull Request Lifecycle, Reviews, Hybrid Release Merge, and Config Gating

- Status: Accepted
- Date: 2026-12-25

## Context

Phase 2 task #17 extends the WorkItem core with Pull Requests: source/target
branch PRs, reviews with `repo:approve`, hybrid text/binary release merge into
`released`, deterministic conflict resolution, branch cleanup, and
`.parametron` config repository gating with policy recompilation.

## Decision

- **PR WorkItems:** PRs are `work_items.kind = 'pr'` with `source_branch`,
  `target_branch`, `head_sha`, state `open|closed|released`. Creation validates
  both branches exist with commits, source != target, non-empty title, labels
  against compiled metadata, and for `.parametron` requires `policy:admin`
  (via work-items write helper) and target == default branch. PR detail/list
  tracks the live source branch head (`head_sha`) until release; stored
  `head_sha` is refreshed to the source head on release. Opening records
  `pr.opened` audit/domain metadata (source/target/head). Dedicated
  `/api/v1/repos/{repo}/pull-requests` APIs and unified `/work-items` create
  (kind=pr) are both supported.
- **Reviews (migration `0009`):** `work_item_reviews` stores reviewer, status
  `approved|changes_requested|commented`, commit SHA, optional body, timestamp.
  Submitting requires `repo:approve` (`.parametron` additionally
  `policy:admin`); commit_sha defaults to the live source head and must exist
  on source branch history; PR must be open; status validated. Reviews emit
  `pr.review_submitted`, plus `pr.approved` for approved reviews; listing is
  ascending id. Reviews are included in hydrated PR detail.
- **Hybrid release merge:** `POST .../pull-requests/{number}/release` requires
  `repo:approve` (`.parametron` additionally `policy:admin` and at least one
  approved review), open state, source branch with no prepared check-in
  intent, per-branch locks for source and target:
  - merge base = source head → already merged (no target change);
  - merge base = target head (target ancestor of source) → fast-forward target
    ref to source head with CAS;
  - otherwise per-path hybrid merge against target:
    - target unchanged → take source state (add/modify/delete; existing
      content copied through object storage, binary pointers preserved);
    - source unchanged or source==target → keep target;
    - both changed differently: all-text (`utf8`, no NUL) files use real
      `git merge-file` three-way merge; clean merge writes merged content into
      object storage and commit; binary/add-add/delete-modify divergence and
      text merge conflicts are collected as deterministic `merge_conflict`
      entries (`path`, `kind`, `reason`) sorted by path.
  - Conflicts without `resolution` return `409 merge_conflict` with details
    conflicts and leave refs/PR untouched. `resolution: source|target` applies
    the chosen side to every conflicted path; any other value returns
    `invalid_resolution` (never silent overwrite).
  - Three-way merges create a merge commit with parents `[targetHead,
    sourceHead]` and release intent trailer; target branch is updated with CAS
    (stale base error on movement). Source branch is deleted with CAS after
    successful target update (automatic cleanup).
  - Release transaction marks PR `released` (sets `closed_at`, source head),
    inserts merged `lfs_objects`, and records `pr.merged` audit metadata
    (`mergeCommitSha`, `mergeType` already_merged|fast_forward|three_way,
    `conflictResolution`, source/target branch/head SHAs). The released PR is
    returned hydrated with reviews.
- **Config repository gating:** After initial bootstrap compile, direct
  check-in to `.parametron` default branch is rejected (`409
  config_repo_pr_required`); changes go through branch check-in + PR. Config
  PRs must target the default branch; reviews require `policy:admin` +
  `repo:approve`; release requires `policy:admin` + approved review.
  Config release runs the T1 compile hook on the merged default-branch commit:
  valid policies are compiled and project degraded state cleared; invalid or
  protection-rejected policies (schema errors, `orphan_binding`,
  `self_lockout`) keep the last working policy active, mark
  `degradedPolicy`, and record `policy_compile_failed` with structured
  diagnostics. Non-default config branch check-ins do not affect active policy
  until released.
- **PR/issue patch behavior:** Patch/close/reopen remain available for PR
  title/body/labels/state (open↔closed) with PR-prefixed events; typed fields
  are rejected for PRs; a released PR is terminal. Release is open-only.

## Consequences

- PRs have deterministic lifecycle, review audit trail, hybrid merge with real
  3-way text merge and binary pointer copying, explicit conflict resolution,
  CAS-safe target updates, and automatic branch cleanup.
- Config policy changes cannot bypass review/gating and never silently replace
  a working policy with an invalid one.

## Boundaries and follow-ups

- Workflow guards/actions (blocking issues/sub-issues, auto-assign reviewer,
  card automation) and PR CI gating arrive in task #18; notifications in #19.
- Hard fork/provenance, merge queues, and batch merging remain out of scope.
- Review approval is "at least one approved review" (no distinct-reviewer or
  latest-review override policy in this task); comment/body editing and PR
  linked paths reuse WorkItem endpoints without dedicated endpoints.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [ADR 0008: Config Repository and Policy Compiler](0008-config-repository-and-policy-compiler.md)
- [ADR 0010: Branch Model](0010-branch-model-and-branch-aware-flows.md)
- [ADR 0012: WorkItem Core](0012-workitem-core-issues.md)
