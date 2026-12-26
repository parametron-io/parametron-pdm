# ADR 0033: Real Engine + FreeCAD Cross-Repository PDM Release Gate

- Status: Accepted
- Date: 2026-12-27

## Context

Task #55 adds an explicit opt-in release gate that proves the complete PDM
product path with the real sibling Engine CLI and real
`parametron-freecad`/FreeCAD 1.1.4 execution, while keeping default tests
hermetic. It must exercise PDM HTTP API + Runner + checkout/check-in + job
execution + artifact upload + record-package ingestion/query + notifications/
audit + backup/restore validation and fail explicitly when prerequisites are
absent.

## Decision

- **Opt-in Go gate test** `internal/pdm/e2e/release_gate_test.go`
  (`TestRealEngineFreeCADReleaseGate`):
  - Skips when `PARAMETRON_RELEASE_GATE != "1"`, keeping `go test ./...`
    hermetic with no Engine/FreeCAD requirement.
  - When enabled, requires executable `PARAMETRON_ENGINE_BIN`,
    `PARAMETRON_FREECAD_RUNTIME`, `PARAMETRON_PDM_BIN`, a valid
    `PARAMETRON_RELEASE_GATE_FIXTURE`, and `PARAMETRON_RELEASE_GATE_REPORT`;
    missing/invalid prerequisites fail with explicit prerequisite messages
    rather than skipping.
  - Uses the canonical real FreeCAD capture fixture (`canonical_lifecycle`):
    validates required files, real `.FCStd` ZIP (rejects Git LFS pointers) and
    SHA-256 fingerprint against `prm.cad.json`.
  - Lifecycle: create project/repository; upload all fixture files via
    presigned object targets; seed check-in; checkout/edit/check-in DSL;
    release locks. Assign owner to mechanical team, create a WorkItem
    (`issue.opened`), dispatch in-app notifications, verify
    `/api/v1/notifications` and redacted outbox observability.
  - Real execution: trigger two Runner jobs on the edited commit with the real
    Engine CLI and real FreeCAD launcher, run the Runner worker, assert passed
    jobs/exit 0/runner IDs, artifact upload checksums/sizes/storage keys for
    `prm.report.json`, normalized `CubeBox.csv`, `prm.export-manifest.json`,
    and raw runtime `prm.result.json`. Assert the runtime manifest schema 1.0
    source/5 table-driven parameter assignments/native target mutations and the
    runtime result schema 1.0 `succeeded` with empty artifacts (fixture outputs
    `["none"]`), proving real runtime invocation rather than a controlled fake.
  - Record package: verify `engine-run:<planHash>`, records/raw counts,
    normalized families `execution|artifact|observation|verification`, artifact
    record count 3, verification outcome, package/record query APIs, and
    normalized-versus-raw path separation (`raw/runtime/prm.result.json` raw;
    normalized records never under `raw/`).
  - Deterministic boundaries: compare two jobs for equal Engine `dslHash`,
    relocation-stable checksums for CSV/export manifest/runtime result, and
    equal record counts/families/verification outcome; never compare `.FCStd`
    archive bytes and allow plan/job/attempt identity relocation.
  - Audit JSONL export after all activity must contain required actions
    (`project.created`, `repo.created`, `policy_compiled`, `repo.checkin`,
    `job.queued`, `job.picked`, `job.completed`, `issue.opened`,
    `notification.dispatched`) with ascending ids.
  - Backup/restore: invoke built `parametron-pdm` CLI `backup create`,
    `backup verify`, `restore`, then validate restored SQLite DB rows (project/
    repo, two passed jobs, two packages, normalized record counts,
    notifications, `restore.completed` audit), restored Git head, and restored
    object bytes/digest.
  - Writes a deterministic-shape harness report (`schemaVersion 1.0`,
    `status: passed`, provenance paths/fixture hash, job summaries, counts,
    audit action map, backup summary, checks map).
- **Prerequisite/build wrapper** `scripts/run_real_release_gate.py`:
  - Resolves/builds Engine CLI (env bin or sibling repo + Engine Nix devShell
    `go build`), production `parametron-freecad` launcher (env runtime or
    sibling FreeCAD repo + `nix build <repo>#parametron-freecad`), and PDM CLI
    (env bin or PDM Nix devShell `go build`); requires `nix`.
  - Validates `parametron-freecad smoke` payload (`status=ok`,
    `host=freecadcmd`, FreeCAD `1.1.4`).
  - Validates canonical fixture files/fingerprint/LFS pointer state; explicit
    failure guidance (`git lfs pull`, sibling repo flags, env overrides).
  - Runs the Go gate with required env paths and report path; validates the
    harness report (schema/status/checks/provenance/two-job determinism/audit
    actions/backup restore) and embeds it in a wrapper report with Engine/
    FreeCAD/PDM git revisions and smoke provenance.
  - Any failure writes `status: failed` with explicit error to the wrapper
    report and exits non-zero; no silent skip.
- **CI wiring**: `.github/workflows/release-gate.yml` runs the wrapper on
  `workflow_dispatch`, `v*` tags, and PRs labeled `release-gate`; checks out
  PDM + Engine (`engine-src`) + FreeCAD (`freecad-src` with LFS), installs Nix,
  runs the canonical command, and uploads both reports as artifacts. The normal
  `test-suite.yml` remains hermetic and unchanged.

## Tests and documentation

Manual verification in the repository's Nix environment ran the full release
gate successfully against sibling Engine/FreeCAD checkouts: real FreeCAD 1.1.4
smoke, two passed real jobs, checksum/artifact/record-package assertions,
notifications/audit JSONL, deterministic boundaries, and CLI backup/verify/
restore all passed. Missing-prerequisite failure was also verified (missing
Engine checkout exits non-zero with an explicit failure report). Documentation:
`docs/development/release-gate.md` documents canonical/direct commands, env
flags, prerequisites, evidence/report schema, CI wiring, failure behavior, and
non-claims; README/docs-map/architecture/local-development/testing-strategy and
hello-cad non-claims were synchronized.

## Boundaries

No Engine/FreeCAD contract or CAD behavior change, no hosted CI fleet
provisioning beyond standard repository workflow/Nix packages, no `.FCStd`
archive byte determinism claim, and no requirement for real FreeCAD in default
unit tests. The gate uses committed canonical capture fixture; controlled
failure injection/load/soak/upgrade validation are separate Phase 4 tasks.

## Related architecture

- [ADR 0004: Engine CLI Invocation](0004-engine-cli-invocation.md)
- [ADR 0007: Runner Protocol and Job Lifecycle](0007-runner-protocol-and-job-lifecycle.md)
- [ADR 0023: Hybrid Backup and Restore](0023-hybrid-backup-restore.md)
- [Release Gate Guide](../development/release-gate.md)
- [PDM Repository Architecture and Invariants](../development/architecture.md)
