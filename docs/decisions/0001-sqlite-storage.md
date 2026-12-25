# ADR 0001: SQLite Storage and Embedded Migrations

- Status: Accepted
- Date: 2026-12-25

## Context

The product model has one logical architecture for single-user local and
multi-user central installations. Phase 1 must deliver one project, one
repository, one fixed user, global file locks, write-ahead check-in intents,
and audit events without introducing an operational database dependency for
local use. Gitea-derived lessons require locks and check-in intents to live in
a transactional metadata store rather than in Git.

## Decision

- Use SQLite as the Phase 1 metadata database with the pure-Go
  `modernc.org/sqlite` driver (no cgo toolchain requirement, single-binary
  builds on Linux and Windows).
- Open databases with WAL journaling, `foreign_keys = ON`,
  `busy_timeout = 5000`, and `synchronous = NORMAL`. The server uses one
  database connection (`SetMaxOpenConns(1)`) so per-connection pragmas apply
  predictably and writes serialize inside the PDM process.
- Ship schema changes as numbered embedded SQL migrations
  (`internal/pdm/storage/migrations/`) applied in filename order inside
  transactions. Applied versions are recorded in `schema_migrations`. An
  applied migration file is never edited; a new numbered migration is added.
- Keep SQL behind storage/domain packages so PostgreSQL can be introduced for
  multi-user central installations without changing API contracts.
- `audit_events` is append-only at the database layer: SQLite triggers reject
  UPDATE and DELETE. A PostgreSQL deployment will enforce the same rule with
  database privileges.

## Consequences

- Local installations need no external database service.
- In-process writes serialize through the single connection; write-heavy
  paths must stay short and explicit. Multi-process deployments require a
  shared database (PostgreSQL) rather than sharing one SQLite file.
- Some PostgreSQL syntax checks (e.g. `ON CONFLICT`, `RETURNING`) must avoid
  SQLite-only idioms where practical or be isolated per dialect.

## Core Schema (Migration 0001)

`users`, `projects`, `repositories`, `lfs_objects`, `file_locks`,
`checkin_intents`, `audit_events`. `file_locks` intentionally has no branch
column: locks are repository-global.
