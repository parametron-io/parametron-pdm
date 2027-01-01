# ADR 0066: Repository Defaults, Visibility Following, File Limits, and Merge Branch Cleanup

- Status: Accepted
- Date: 2027-01-01

## Context

Administrators need to control what new repositories start with and adjust
per-repository visibility mode, maximum file size, merged source-branch
cleanup, and main branch behavior. Existing repositories must migrate without
becoming more visible, and code paths that assumed a branch named `main` must
honor each repository's actual default branch. A broken `server.yaml` must be
replaceable even when the desired values equal the built-in fallback.

## Decision

- Extend optional `server.yaml` keys and admin settings with
  `defaults.repository.visibility` (`project` or `private`, default `project`),
  `defaults.repository.main_branch` (valid branch name, default `main`),
  `defaults.repository.max_file_mb` (`1` or more, or `none`; default `500`;
  `1 MB` is `1024^2` bytes), and
  `defaults.repository.delete_merged_branch` (boolean, default `true`). All
  four keys are required in `PUT /api/v1/admin/settings` like every other
  settings key (missing -> `400 invalid_settings` with `field` and reason
  `is required`) while remaining optional in `server.yaml`; number settings are
  whole numbers only. If startup found an unreadable or invalid `server.yaml`,
  the next save always writes a valid file even when its values equal the
  built-in fallback.
- Migration `0026_repository_defaults.sql` adds
  `repositories.visibility_follows_project` (default `0`),
  `repositories.max_file_bytes` (nullable, default `NULL`),
  `repositories.delete_merged_branch` (default `1`). Existing repositories
  whose visibility is `internal` or `public` and already equals their
  project's visibility get `visibility_follows_project = 1`; private
  repositories stay private and do not follow. Existing repositories keep no
  file limit, delete merged source branches, and keep their existing default
  branch.
- New non-config repositories copy all four defaults:
  `defaults.repository.main_branch` becomes `default_branch`; visibility
  `project` stores the current project visibility with
  `visibility_follows_project = true` while `private` stores private and does
  not follow; omitted/explicit create-request visibility uses that visibility
  and stops following; `max_file_mb` converts to `max_file_bytes` (or `null`
  for `none`); `delete_merged_branch` copies as-is. `.parametron` always uses
  `main`, keeps `max_file_bytes = NULL`, keeps merged branch deletion enabled,
  and does not copy defaults. Forks preserve source default branch/visibility
  semantics and copy the new max-file/merged-branch defaults.
- Repository visibility with `visibility_follows_project = true` tracks the
  project on future project visibility changes. Project visibility updates
  update following repositories (and the config repository as before) instead
  of rejecting them, while non-following broader repositories still block with
  `visibility_exceeds_project`. `PATCH /api/v1/projects/{project}/repos/{repo}`
  accepts admin-only `visibility_follows_project`, `max_file_bytes` (number or
  `null`), and `delete_merged_branch`; `visibility` together with
  `visibility_follows_project: true` returns `400 invalid_request`, and
  `visibility` alone stops following. Repository responses expose the three
  fields. Changes write `repo.updated` audit with the actor and changed keys.
- Repository `max_file_bytes` is enforced at upload-target creation when size
  is known (error details `path: ""`) and at check-in before any commit for
  each add/modify path (details `path`, `size_bytes`, `limit_bytes`) using
  `413 file_too_large`. Existing files, checkouts, and merges of existing files
  remain allowed, and `.parametron` has no file limit.
- When `delete_merged_branch` is `false`, normal merge finalization and
  interrupted-merge recovery leave the source branch in place; the recovery
  path reads the repository setting for the merge intent.
- Code paths and store defaults that previously assumed `main` use the
  repository's `default_branch` (including check-in intent/actor lookups);
  `.parametron` and `server-config.git` remain on `main`.

## Consequences

- Studio can configure repository defaults and per-repository limits through
  admin settings and the repository PATCH endpoint.
- Migration preserves existing visibility and limits/cleanup behavior; private
  repositories never gain broader visibility.
- New repositories can use a non-`main` default branch end-to-end, and file
  limit violations fail deterministically before upload/commit.

## Verification

- `internal/pdm/storage`: migration 0026 backfills follow flags without
  making private repositories follow, and keeps no file limit/delete-default.
- `internal/pdm/serverconfig`: repository defaults parse/serialize/validate,
  strict whole numbers, required admin settings keys, and invalid
  `server.yaml` rewrite on save.
- `internal/pdm/service`: copied defaults, `.parametron` exemption, following
  and private visibility behavior on project changes, admin-only PATCH
  validation, upload-target/check-in file limits below/at/above, existing
  files and merges still allowed, merged-branch retention on normal merge and
  interrupted-merge recovery, and full `trunk` round (check-in, branch, PR,
  merge, checkout, fork, job).
- `internal/pdm/httpapi`: repository response/request contract including
  snake_case fields, admin-only refusal, conflict errors, missing admin
  settings repo keys, and `413 file_too_large` details.
