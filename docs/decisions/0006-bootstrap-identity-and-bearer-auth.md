# ADR 0006: Bootstrap Identity and Bearer-Token Authentication

- Status: Accepted
- Date: 2026-12-25

## Context

Phase 1 delivers one fixed user identity and one project/repository baseline
without a full RBAC or account system. PDM is the single product-facing API, so
project and repository endpoints must be authenticated and must fail
deterministically when credentials are missing or invalid. The PDM design
manifest describes Phase 1 as one project, one repository, and one fixed/basic
identity.

## Decision

- At startup, PDM idempotently ensures one fixed bootstrap identity in `users`:
  username `admin`, email `admin@parametron.local`, `is_instance_admin = 1`.
  Password authentication is not implemented in Phase 1; `password_hash` stays
  empty.
- The bearer token is supplied explicitly at startup through
  `--bootstrap-token` (`config.Config.BootstrapToken`). No default token is
  built into the server; startup fails when the token is empty.
- Every `/api/v1/...` route requires `Authorization: Bearer <token>`. The token
  comparison uses constant-time equality. Missing or invalid tokens return
  `401` with the error code `unauthorized` and a `WWW-Authenticate: Bearer`
  header. `/healthz` stays public.
- Audit events for HTTP-originated mutations attribute the fixed bootstrap
  identity as actor, record `origin = api`, and preserve the client IP address.
- Created projects use the bootstrap identity as `owner_id`.

## Consequences

- Local and single-user development need no account provisioning.
- Every API test and deployment must supply an explicit bootstrap token.
- The bootstrap identity can later become a normal user row when multi-user
  authentication and RBAC arrive; no schema change is required.

## Boundaries

This decision does not:

- define teams, RBAC ceilings, password login, sessions, token rotation, or
  multi-user account management;
- persist the bearer token in the database;
- create a second API surface; it guards the single PDM HTTP API.

## Related architecture

- [PDM Design Manifest](https://github.com/parametron-io/parametron-docs/blob/main/docs/pdm/manifest.md)
- [ADR 0001: SQLite Storage and Embedded Migrations](0001-sqlite-storage.md)
