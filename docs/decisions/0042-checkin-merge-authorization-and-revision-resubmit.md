# ADR 0042: Check-in Merge Authorization and Revision Resubmit Transition

- Status: Accepted
- Date: 2026-12-28

## Context

Normal-repository PR release required `repo:approve`, so a mechanical/check-in
actor could not merge even after another eligible reviewer approved the PR,
while a manager with `repo:approve` but no check-in permission could. Also the
default repo-lifecycle workflow lacked an `in-revision -> in-review` transition,
so after a second revision started a repository could never reach review and
`done` again.

## Decision

- `ReleasePullRequest` authorizes normal (non-config) repositories with
  `repo:checkin`; approval counting, `changes_requested`, last-check-in actor
  exclusion, and default-branch workflow guards remain unchanged and cannot be
  bypassed by check-in permission. Read-only lifecycle narrowing clears
  `repo:checkin`, so merges remain forbidden while a repository is `done`.
- `.parametron` config-repository release authorization is unchanged: it still
  requires current `repo:approve` plus `policy:admin` and the config approval
  rule.
- The default `workflows/repo-lifecycle.yaml` template adds
  `resubmit-for-review` (`manual.transition`, when status `in-revision`,
  guards `locks_empty`, actions set status `in-review`), placed before
  `start-revision` so multi-rule transition evaluation resolves deterministically.
  A second revision therefore follows `done -> in-revision -> in-review ->
  approve -> merge -> done`, restoring product-team visibility on re-review.
- Existing compiled policies are not silently rewritten; migration guidance for
  adding the rule via `.parametron` config PR is tracked on issue #87.

## Consequences

- Check-in actors can merge approved normal PRs; approve-only actors cannot.
- Config-repository and read-only protections stay intact.
- Revisions can complete repeatedly; old projects need the documented config
  migration to gain the transition rule.
