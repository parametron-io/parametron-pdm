# ADR 0041: Repository Completion on the pr.merged Workflow Event

- Status: Accepted
- Date: 2026-12-28

## Context

The default `repo-lifecycle` workflow bound repository completion (`status:
done` plus read-only narrowing) to `pr.approved`. In a repository already in
`in-review`, approving a PR therefore made the repository read-only before it
could be merged, blocking even the project owner. Approved but unmerged PRs
also had to accept new source-branch check-ins.

## Decision

- Add `pr.merged` to allowed repository workflow events.
- Change the default `workflows/repo-lifecycle.yaml` completion rule
  (`approve-release`) to `event: pr.merged` instead of `pr.approved`.
- In `ReleasePullRequest`, evaluate repository `pr.merged` workflow rules only
  when the merge target is the repository default branch, after source/target
  branch locks and head resolution and before any ref mutation. Guard failure
  aborts release with `workflow_guard_failed` and leaves target branch, PR
  state, source branch, and repository metadata unchanged. Matching rule
  actions are committed only after the merge (`ReleaseWorkItem` and config
  recompilation) succeeds.
- Non-default target merges never run repository completion rules. Existing
  compiled policies that explicitly bind a repository rule to `pr.approved`
  continue to evaluate on approval and are not silently rewritten; migration
  guidance for updating those policies via `.parametron` config PR is tracked
  in issue #87.

## Consequences

- Approval alone no longer marks a new-project repository `done`/read-only;
  approved unmerged PRs stay writable and accept new source-branch check-ins.
- Merge completion works for the default branch and leaves state untouched when
  a `pr.merged` guard fails or the target is another branch.
