# ADR 0055: Build-Time Server Version Injection

- Status: Accepted
- Date: 2026-12-30

## Context

`httpapi.Version` was a `const`, so release binaries always reported `"dev"`
on `/healthz`, `/readyz`, and `parametron_pdm_build_info`. Go `-ldflags -X`
only overrides package variables.

## Decision

- Change `httpapi.Version` from `const` to `var Version = "dev"` (default
  remains `"dev"`).
- Keep `/healthz`, `/readyz`, and `/metrics` response schemas unchanged; they
  continue reading `Version` at request time.
- Release builds inject the version with
  `go build -ldflags "-X parametron/internal/pdm/httpapi.Version=<version>"`.
  Documented in `docs/development/local-development.md` and the production
  operations runbook build step.
- Tests set `Version` to a non-default value with `t.Cleanup` restoration and
  assert `/healthz`, `/readyz`, and `parametron_pdm_build_info{version="..."}`
  reflect it; an env-gated test verifies the actual `-ldflags -X` injection
  contract.

## Consequences

- Release binaries report their real version; local/dev builds stay `"dev"`.
- No API route, auth, or health/readiness schema changes.

## Verification

- `gofmt -l .`, `go test ./...`, `go vet ./...`.
- `go build -ldflags "-X parametron/internal/pdm/httpapi.Version=0.1.0"` and
  env-gated `TestBuildTimeVersionInjectionContract` with matching ldflags.
