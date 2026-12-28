# Legacy Policy Migration Guide

Existing projects whose `.parametron` repository still contains the legacy
`workflows/repo-lifecycle.yaml` must be migrated with a normal `.parametron`
config pull request. PDM never rewrites `.parametron` files or
`compiled_policies` rows automatically; until the config PR is approved,
merged, and compiled, the old compiled policy remains active.

## What the migration changes

Inspect the project's existing `.parametron` file first. Do not replace the
whole file with the default template and do not discard project customizations
(custom rules, rule names, guards, actions, condition values, `approval.team`,
`approval.needed`, or `approval.ask_again`). Apply only the targeted changes
below; step 4 avoids carrying a CI-only guard into a project with no CI jobs.

### 1. Add an explicit `approval` section when missing

`approval.team` must name a team defined in `rbac/teams.yaml`; referencing a
missing team produces an `unknown_reference` policy validation error. Check the
project's `rbac/teams.yaml` first: use `managers` only when that team exists;
otherwise choose an existing suitable team (for example a reviewer team whose
role grants `repo:approve`) or add that team in `rbac/teams.yaml` in the same
config PR before referencing it.

Legacy policies without an `approval` section use the compatibility fallback
(`needed: 1`, `ask_again: true`, `managers` team when present, otherwise project
owners only). Make the intended policy explicit by adding the block after
`kind: RepoWorkflow`:

```yaml
approval:
  team: managers
  needed: 1
  ask_again: true
```

Keep existing project-specific values if an `approval` section is already
present.

### 2. Move `approve-release` from `pr.approved` to `pr.merged`

Change only the event line of the existing completion rule; keep its name,
guards, actions, and any customized values:

```yaml
  - name: approve-release
    event: pr.merged   # was: pr.approved
```

Until this config PR is merged, approval still drives the old `done` +
read-only transition for legacy projects.

### 3. Add `resubmit-for-review` before `start-revision`

Legacy files also lack the transition back from `in-revision` to review. Insert
the new rule immediately before `start-revision`; rule evaluation order matters
because rules mutate the working status as they are evaluated:

```yaml
  - name: resubmit-for-review
    event: manual.transition
    when:
      field: status
      equals: in-revision
    guards:
      - locks_empty
    actions:
      - type: set-repo-metadata
        field: status
        value: in-review
  - name: start-revision
```

Keep `resubmit-for-review` before `start-revision`; placing it after can cause
both rules to match a transition and reject the transition.

### 4. Decide on the legacy `ci_passed` guards

The original template (commit `85fe840`) also put `ci_passed` in the guards of
both `submit-for-review` and `approve-release`. If this project does not run CI
jobs (or does not want CI-pass to gate review/merge), remove the `ci_passed`
line from both rules:

```yaml
  - name: submit-for-review
    guards:
      - locks_empty
      # remove: - ci_passed

  - name: approve-release
    guards:
      - locks_empty
      # remove: - ci_passed
      - metadata_required
```

Without a passed CI job, leaving `ci_passed` makes `in-progress -> in-review`
and merge fail with `workflow_guard_failed` (`guard: ci_passed`) even after the
other changes. If the project intentionally requires CI to pass before review
or merge, keep `ci_passed` and ensure jobs are configured to produce a passed
job.

## Apply the migration through `.parametron`

1. Create a branch in the project's `.parametron` config repository and edit
   `workflows/repo-lifecycle.yaml` with the incremental changes above (including
   the CI guard decision in step 4).
2. Commit the file and open a config PR targeting the config repository's
   default branch.
3. Approve the config PR under the existing config-repository rules: another
   active policy admin, or the sole active policy-admin self-approval exception
   when that admin is the PR author. Without required approval the config PR
   cannot release and the old compiled policy stays active.
4. Merge/release the config PR and verify deterministic policy recompilation.
   An invalid config PR leaves the last working compiled policy active and marks
   the project degraded until a corrected config PR is merged.
5. Verify the compiled policy has the `approval` section, `approve-release` on
   `pr.merged`, `resubmit-for-review` before `start-revision`, and preserved
   project customizations. Approval alone no longer makes new-policy repos
   read-only; merge completes the repo.

## Recover a repository stuck at `done` + read-only

A legacy policy could make a repository `done` and read-only on PR approval
before its PR was merged. Normal merging is still blocked in that read-only
state, so recover it in this order after the migration config PR has been
merged and compiled:

1. Confirm the migrated policy is compiled (step 5 above).
2. Transition the repository metadata from `done` to `in-revision` through the
   normal repository metadata update (`start-revision` rule; requires no active
   locks).
3. Transition `in-revision` to `in-review` (`resubmit-for-review`; requires no
   active locks). The repository is writable again and `product-team`
   visibility is restored.
4. Merge the already approved PR. If its approval targets an old source head or
   is missing, approve the current head first. The merge now completes through
   `approve-release` on `pr.merged` and marks the repository `done` +
   read-only.
5. Subsequent revisions use `done -> in-revision -> in-review -> approve ->
   merge -> done` normally, including with a sole policy-admin project.
