# Real Engine + FreeCAD PDM Release Gate

> Part of [Release validation](production-operations-runbook.md#release-validation)
> in the Production Operations Runbook.

This is the explicit opt-in cross-repository release gate for the complete
Parametron product path:

```text
Studio/API -> PDM HTTP API -> Runner -> real Engine CLI -> parametron-freecad -> real FreeCAD 1.1.4
```

The default Go test suite stays hermetic: the gate test skips unless
`PARAMETRON_RELEASE_GATE=1` is set, and no real FreeCAD/Engine prerequisite is
required by `go test ./...`. The gate is wired into release validation through
`.github/workflows/release-gate.yml` (manual dispatch, `v*` tags, and pull
requests labeled `release-gate`).

## Canonical command (recommended)

Run from the PDM repository inside its Nix devShell:

```bash
nix develop --command python3 scripts/run_real_release_gate.py \
  --engine-repo ../parametron-engine \
  --freecad-repo ../parametron-freecad \
  --workspace /tmp/parametron-pdm-release-gate \
  --report /tmp/parametron-pdm-release-gate/release-gate-report.json
```

What the wrapper resolves/builds using repository conventions:

1. **Nix** (required): `nix` must be on `PATH`. Missing Nix fails explicitly.
2. **Engine CLI**: uses `--engine-bin` / `PARAMETRON_ENGINE_BIN` when provided
   (must be executable), otherwise requires a sibling `parametron-engine`
   checkout (or `--engine-repo` / `PARAMETRON_ENGINE_REPO`) with `flake.nix` and
   `cmd/parametron`, and builds it with
   `nix develop --command go build -o <workspace>/bin/parametron ./cmd/parametron`.
3. **real FreeCAD runtime**: uses `--freecad-runtime` /
   `PARAMETRON_FREECAD_RUNTIME` when provided, otherwise requires a sibling
   `parametron-freecad` checkout (or `--freecad-repo` /
   `PARAMETRON_FREECAD_REPO`) and builds the production launcher with
   `nix build --no-link --print-out-paths <repo>#parametron-freecad`. The
   launcher's `smoke` command must return `status=ok`, `host=freecadcmd`, and
   FreeCAD version `1.1.4`; otherwise the gate fails with the smoke diagnostics.
4. **PDM CLI**: uses `--pdm-bin` / `PARAMETRON_PDM_BIN` when provided,
   otherwise builds `./cmd/parametron-pdm` with the PDM Nix devShell for
   backup/restore validation.
5. **Canonical fixture**: uses `--fixture` / `PARAMETRON_RELEASE_GATE_FIXTURE`
   when provided, otherwise `<freecad-repo>/tests/fixtures/canonical_lifecycle`.
   Required files: `prm.project.json`, `cube.project.dsl`, `prm.cad.json`,
   `prm.semantic-map.json`, `tables/cube_variants.json`, `input/cube.FCStd`.
   `input/cube.FCStd` must be a real ZIP (`PK` header) with SHA-256 matching
   `prm.cad.json` `sourceDocument.fingerprint`; Git LFS pointers fail
   explicitly with a `git lfs pull` instruction.

Optional flags: `--workspace` (defaults to a temporary workspace; kept with
reports for evidence), `--report` (defaults to
`<workspace>/release-gate-report.json`), `--timeout` (default 900s, used for
build/Go gate commands). The wrapper leaves the workspace and reports on disk
for evidence inspection; CI uploads the reports as artifacts.

## Direct Go gate invocation

When prerequisites are already built/resolved, the wrapper ultimately runs:

```bash
nix develop --command env \
  PARAMETRON_RELEASE_GATE=1 \
  PARAMETRON_ENGINE_BIN=/path/to/engine/parametron \
  PARAMETRON_FREECAD_RUNTIME=/path/to/parametron-freecad/bin/parametron-freecad \
  PARAMETRON_PDM_BIN=/path/to/parametron-pdm \
  PARAMETRON_RELEASE_GATE_FIXTURE=/path/to/parametron-freecad/tests/fixtures/canonical_lifecycle \
  PARAMETRON_RELEASE_GATE_REPORT=/tmp/release-gate-report.harness.json \
  go test ./internal/pdm/e2e -run '^TestRealEngineFreeCADReleaseGate$' -count=1 -v
```

If `PARAMETRON_RELEASE_GATE=1` is set but any required environment path is
missing, not executable, the fixture is incomplete/LFS-pointer/hash-mismatched,
or the report path is missing, the test fails explicitly instead of skipping.
With the gate flag unset, the test is skipped and default tests remain
hermetic.

## What the gate proves

The Go harness (`internal/pdm/e2e/release_gate_test.go`) exercises the real
product path through the PDM HTTP API, real Runner worker, real Engine CLI, and
real `parametron-freecad`/FreeCAD 1.1.4:

1. **Checkout/check-in flow**: creates project/repository, uploads the
   canonical real FreeCAD capture fixture via presigned object targets, checks
   in the seed commit, checks out `cube.project.dsl`, edits it, checks in a
   modified commit, and releases locks.
2. **Notifications and audit**: assigns the project owner to the mechanical
   team, creates a defect work item (`issue.opened`), dispatches in-app
   notifications, verifies `GET /api/v1/notifications` and redacted outbox
   observability (`notification.dispatched`), and exports the append-only audit
   JSONL stream.
3. **Real Engine + FreeCAD job execution (twice)**: triggers jobs on the edited
   commit, runs the Runner worker with the real Engine CLI and real FreeCAD
   launcher, and validates passed jobs with artifact upload checksums/sizes/
   storage keys. Job artifacts are `prm.report.json`, normalized
   `CubeBox.csv`, `prm.export-manifest.json`, and the runtime
   `prm.result.json`.
4. **Real runtime evidence boundary**: the runtime manifest must be schema
   `1.0` with source `source/cube.FCStd`, the five table-driven parameter
   assignments (`VarSet.boxLength=80`, `boxWidth=50`, `boxHeight=60`,
   `holeDia=18`, `boxChamfer=5`), two suppression entries, five visibility
   entries, and `Body002` deletion; the raw runtime result must be schema `1.0`
   `status=succeeded` with `outputs=[]` (fixture declares `outputs=["none"]`),
   never a controlled fake.
5. **Record-package ingestion/query**: verifies ingested package identity
   (`engine-run:<planHash>`), records/raw evidence counts, normalized families
   (`execution`, `artifact`, `observation`, `verification`), three artifact
   records, verification outcome non-empty, query APIs
   (`/repos/{repo}/record-packages`, `/jobs/{id}/record-package`,
   `/projects/{project}/records`, `/repos/{repo}/records?family=verification`),
   and normalized-vs-raw boundary separation (normalized record contract paths
   never start with `raw/`; raw evidence paths do, including
   `raw/runtime/prm.result.json`).
6. **Deterministic normalized/evidence boundaries**: two jobs on the same
   commit must have the same Engine `dslHash` (relocated per-job workspaces may
   change plan/job IDs), identical relocation-stable checksums for
   `CubeBox.csv`, `prm.export-manifest.json`, and runtime `prm.result.json`,
   and equal record counts/families/verification outcome. `.FCStd` archive byte
   identity is explicitly not required or compared.
7. **Backup/verify/restore**: runs the built PDM CLI `backup create`,
   `backup verify`, and `restore` against the gate data directory, then checks
   the restored SQLite DB (project/repo, two passed jobs, two record packages,
   normalized record count, in-app notifications, `restore.completed` audit),
   restored bare Git head matching the edited commit, and restored object
   content digest.

## Reports and failure behavior

- `<report>.harness.json` is written by the Go gate after all checks pass
  (`schemaVersion: "1.0"`, `status: "passed"`, provenance paths/fixture SHA,
  job summaries with checksums/record-package facts, notification/audit/outbox
  counts, audit action counts, backup/restore summary, and `checks` map).
- `<report>` is written by the Python wrapper with prerequisite/build
  provenance, FreeCAD smoke payload, Go command/exit, and embedded validated
  harness report. On any prerequisite/build/test/report-validation failure the
  wrapper writes `status: "failed"` with the explicit error and exits non-zero.
- The wrapper rejects missing/partial harness reports, false checks, different
  DSL identities/checksums/record counts/verification outcomes between jobs,
  missing audit actions, non-1.1.4 FreeCAD smoke, and restore/audit mismatches.

## Release CI

`.github/workflows/release-gate.yml` runs the gate on manual dispatch, `v*`
release tags, or a pull request labeled `release-gate`. It checks out PDM,
`sibling` Engine (`engine-src`), and FreeCAD (`freecad-src` with Git LFS),
installs Nix, runs the canonical wrapper command, and uploads both reports as
the `pdm-real-release-gate-report` artifact. Normal pull-request CI
(`test-suite.yml`) remains hermetic and does not require FreeCAD/real
repositories.

## Non-claims

- `.FCStd` archive bytes are not deterministic and are not compared.
- The gate uses the committed canonical capture fixture (`outputs=["none"]`)
  for native parameter/target-mutation execution; it does not claim STEP/CSV
  output export for that fixture beyond the Engine-normalized CSV/manifest/
  report artifacts.
- It does not change Engine/FreeCAD contracts, CAD behavior, or hosted CI fleet
  provisioning beyond standard GitHub Actions/Nix/FreeCAD packages.
