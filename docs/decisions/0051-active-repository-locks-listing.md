# ADR 0051: Active Repository Locks Listing API

- Status: Accepted
- Date: 2026-12-29

## Context

Studio needs to display who holds a repository lock and when it expires. PDM
already stores repository-global locks (file, dependencies, and repo scopes)
and exposes mutation endpoints, but no read endpoint for active locks.

## Decision

- Add `GET /api/v1/repos/{repo}/locks`, requiring authentication and existing
  repository read permission (same authorization boundary as browse reads).
- Return a JSON object `{"locks":[...]}` containing only active (non-expired)
  locks for the repository. Expired rows are excluded without mutating state.
- Deterministic order is `path ASC, id ASC` (repo-scope wildcard row sorts as
  its stored path). Empty repositories / no locks return `{"locks":[]}`.
- Each entry exposes only safe fields: `id`, `lock_group_id`, `scope`
  (`file`, `dependencies`, `repo`), `path` when applicable (omitted for repo
  scope), `holder` (`id`, `username`), `created_at`, and `expires_at` (null for
  an indefinite lock). Tokens, emails, internal credentials, and unrelated
  identifiers are never selected or returned.
- Unauthorized requests return 401 via the authentication middleware; users
  without repository read permission return 403 `forbidden`; missing
  repository returns 404.
- No UI or lock-transfer/force-unlock behavior is added in this change.

## Consequences

- Studio can surface lock ownership/expiry without exposing sensitive user or
  credential data.
- Listing is read-only and does not reclaim expired rows (expiry cleanup stays
  with acquisition/recovery).

## Verification

- HTTP tests cover empty list, 401 (missing/unknown token), 403 (no read
  permission), active file locks, active repo lock, expired lock exclusion
  (file and repo), deterministic ordering across repeated requests, safe-field
  checks, and no token/email leakage.
