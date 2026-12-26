#!/usr/bin/env python3
"""Explicit opt-in real Engine+FreeCAD PDM release gate.

Resolves/builds the sibling Engine CLI, the production parametron-freecad
launcher (real FreeCAD 1.1.4), and the PDM CLI using the repositories' Nix
conventions, stages the canonical real FreeCAD capture fixture, runs the
hermetic-by-default Go release gate test with PARAMETRON_RELEASE_GATE=1, and
validates the emitted harness report. Prerequisite/configuration failures are
reported explicitly and written to the gate report with status "failed".
"""

from __future__ import annotations

import argparse
import hashlib
import json
import os
import shutil
import subprocess
import sys
import tempfile
from pathlib import Path
from typing import Any

REPOSITORY_ROOT = Path(__file__).resolve().parents[1]
DEFAULT_ENGINE_REPO = REPOSITORY_ROOT.parent / "parametron-engine"
DEFAULT_FREECAD_REPO = REPOSITORY_ROOT.parent / "parametron-freecad"
FIXTURE_RELATIVE = Path("tests/fixtures/canonical_lifecycle")
REQUIRED_FIXTURE_FILES = (
    "prm.project.json",
    "cube.project.dsl",
    "prm.cad.json",
    "prm.semantic-map.json",
    "tables/cube_variants.json",
    "input/cube.FCStd",
)
REQUIRED_CHECKS = (
    "engine_cli_resolved",
    "freecad_runtime_resolved",
    "fixture_validated",
    "checkout_checkin_flow",
    "notifications",
    "notifications_and_audit",
    "real_engine_freecad_execution",
    "record_package_ingestion_and_query",
    "deterministic_normalized_evidence_boundaries",
    "artifact_upload_checksums",
    "backup_verify_restore",
)
REQUIRED_AUDIT_ACTIONS = (
    "project.created",
    "repo.created",
    "policy_compiled",
    "repo.checkin",
    "job.queued",
    "job.picked",
    "job.completed",
    "issue.opened",
    "notification.dispatched",
)


class ReleaseGateError(RuntimeError):
    """Raised when release gate prerequisites or validation fail."""


def require(condition: bool, message: str) -> None:
    if not condition:
        raise ReleaseGateError(message)


def run_command(
    command: list[str],
    *,
    cwd: Path | None = None,
    env: dict[str, str] | None = None,
    timeout: int = 900,
) -> subprocess.CompletedProcess[str]:
    try:
        return subprocess.run(
            [str(part) for part in command],
            cwd=None if cwd is None else str(cwd),
            env=env,
            text=True,
            capture_output=True,
            timeout=timeout,
            check=False,
        )
    except subprocess.TimeoutExpired as exc:
        raise ReleaseGateError(
            f"command timed out after {timeout}s: {' '.join(map(str, command))}"
        ) from exc
    except OSError as exc:
        raise ReleaseGateError(
            f"command could not be started: {' '.join(map(str, command))}: {exc}"
        ) from exc


def require_nix() -> str:
    nix = shutil.which("nix")
    if nix is None:
        raise ReleaseGateError(
            "nix is required to build/resolve sibling Engine and FreeCAD runtimes; install Nix and re-run"
        )
    return nix


def require_repo(path: Path, label: str, marker: str) -> Path:
    resolved = path.expanduser().resolve()
    if not resolved.is_dir():
        raise ReleaseGateError(f"{label} checkout is unavailable: {resolved}")
    if not (resolved / "flake.nix").is_file():
        raise ReleaseGateError(f"{label} checkout is missing flake.nix: {resolved}")
    if not (resolved / marker).exists():
        raise ReleaseGateError(f"{label} checkout is missing {marker}: {resolved}")
    return resolved


def executable_path(path: Path, label: str) -> Path:
    resolved = path.expanduser().resolve()
    if not resolved.is_file() or not os.access(resolved, os.X_OK):
        raise ReleaseGateError(f"{label} is not an executable file: {resolved}")
    return resolved


def git_revision(repo: Path) -> str:
    completed = run_command(["git", "rev-parse", "HEAD"], cwd=repo, timeout=30)
    if completed.returncode != 0:
        return ""
    return completed.stdout.strip()


def build_engine_cli(nix: str, engine_repo: Path, workspace: Path, timeout: int) -> tuple[Path, Path]:
    repo = require_repo(engine_repo, "Engine", "go.mod")
    if not (repo / "cmd" / "parametron").is_dir():
        raise ReleaseGateError(f"Engine checkout is missing cmd/parametron: {repo}")
    binary = workspace / "bin" / "parametron"
    binary.parent.mkdir(parents=True, exist_ok=True)
    completed = run_command(
        [nix, "develop", "--command", "go", "build", "-o", str(binary), "./cmd/parametron"],
        cwd=repo,
        timeout=timeout,
    )
    if completed.returncode != 0:
        raise ReleaseGateError(
            "failed to build Engine CLI from "
            f"{repo}:\nstdout:\n{completed.stdout}\nstderr:\n{completed.stderr}"
        )
    return repo, executable_path(binary, "Engine CLI")


def validate_freecad_smoke(wrapper: Path, timeout: int) -> dict[str, Any]:
    completed = run_command([str(wrapper), "smoke"], timeout=min(timeout, 120))
    if completed.returncode != 0:
        raise ReleaseGateError(
            "parametron-freecad smoke failed for "
            f"{wrapper} (exit {completed.returncode}):\nstdout:\n{completed.stdout}\nstderr:\n{completed.stderr}"
        )
    lines = [line.strip() for line in completed.stdout.splitlines() if line.strip()]
    require(bool(lines), f"parametron-freecad smoke produced no JSON payload: {wrapper}")
    try:
        payload = json.loads(lines[-1])
    except json.JSONDecodeError as exc:
        raise ReleaseGateError(
            f"parametron-freecad smoke payload is not valid JSON: {lines[-1]!r}"
        ) from exc
    require(isinstance(payload, dict), "parametron-freecad smoke payload must be a JSON object")
    require(payload.get("status") == "ok", f"parametron-freecad smoke status is not ok: {payload}")
    require(payload.get("host") == "freecadcmd", f"parametron-freecad smoke did not use freecadcmd: {payload}")
    version = payload.get("freecadVersion")
    require(
        isinstance(version, list) and version[:3] == ["1", "1", "4"],
        f"parametron-freecad smoke did not run FreeCAD 1.1.4: {version!r}",
    )
    return payload


def build_freecad_runtime(nix: str, freecad_repo: Path, timeout: int) -> tuple[Path, Path, dict[str, Any]]:
    repo = require_repo(freecad_repo, "FreeCAD runtime", "parametron_freecad/runtime/launcher.py")
    completed = run_command(
        [nix, "build", "--no-link", "--print-out-paths", f"{repo}#parametron-freecad"],
        cwd=repo,
        timeout=timeout,
    )
    if completed.returncode != 0:
        raise ReleaseGateError(
            "failed to build parametron-freecad from "
            f"{repo}:\nstdout:\n{completed.stdout}\nstderr:\n{completed.stderr}"
        )
    outputs = [line.strip() for line in completed.stdout.splitlines() if line.strip()]
    require(bool(outputs), "nix build produced no parametron-freecad output path")
    wrapper = executable_path(Path(outputs[-1]) / "bin" / "parametron-freecad", "parametron-freecad wrapper")
    smoke = validate_freecad_smoke(wrapper, timeout)
    return repo, wrapper, smoke


def build_pdm_cli(nix: str, workspace: Path, timeout: int) -> Path:
    binary = workspace / "bin" / "parametron-pdm"
    binary.parent.mkdir(parents=True, exist_ok=True)
    completed = run_command(
        [nix, "develop", "--command", "go", "build", "-o", str(binary), "./cmd/parametron-pdm"],
        cwd=REPOSITORY_ROOT,
        timeout=timeout,
    )
    if completed.returncode != 0:
        raise ReleaseGateError(
            "failed to build parametron-pdm CLI:\n"
            f"stdout:\n{completed.stdout}\nstderr:\n{completed.stderr}"
        )
    return executable_path(binary, "parametron-pdm CLI")


def validate_fixture(fixture_dir: Path) -> tuple[Path, str]:
    fixture = fixture_dir.expanduser().resolve()
    if not fixture.is_dir():
        raise ReleaseGateError(f"canonical real FreeCAD fixture is unavailable: {fixture}")
    for relative in REQUIRED_FIXTURE_FILES:
        path = fixture / relative
        if not path.is_file():
            raise ReleaseGateError(f"fixture file missing: {path}")
    cad_source = (fixture / "input/cube.FCStd").read_bytes()
    if cad_source.startswith(b"version https://git-lfs"):
        raise ReleaseGateError(
            f"fixture CAD document is a Git LFS pointer, not real FreeCAD data: {fixture / 'input/cube.FCStd'}; run git lfs pull in the parametron-freecad checkout"
        )
    if not cad_source.startswith(b"PK"):
        raise ReleaseGateError(f"fixture CAD document is not a real .FCStd ZIP: {fixture / 'input/cube.FCStd'}")
    digest = hashlib.sha256(cad_source).hexdigest()
    try:
        cad_contract = json.loads((fixture / "prm.cad.json").read_text(encoding="utf-8"))
    except (OSError, json.JSONDecodeError) as exc:
        raise ReleaseGateError(f"fixture prm.cad.json is invalid: {exc}") from exc
    source_doc = cad_contract.get("sourceDocument") if isinstance(cad_contract, dict) else None
    require(
        isinstance(source_doc, dict)
        and source_doc.get("path") == "input/cube.FCStd"
        and source_doc.get("fingerprint") == f"sha256:{digest}",
        f"fixture source fingerprint mismatch: actual sha256:{digest} contract={source_doc!r}",
    )
    return fixture, digest


def write_json(path: Path, value: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def validate_harness_report(report: Any, expected_fixture_sha: str) -> None:
    require(isinstance(report, dict), "harness report root must be an object")
    require(report.get("schemaVersion") == "1.0", f"harness report schemaVersion is invalid: {report.get('schemaVersion')!r}")
    require(report.get("status") == "passed", f"harness report status is not passed: {report.get('status')!r}")
    require(report.get("gate") == "real-engine-freecad-release", "harness report gate identity mismatch")
    require(report.get("fixture_sha256") == expected_fixture_sha, "harness report fixture fingerprint mismatch")
    for key in ("engine_bin", "freecad_runtime", "pdm_bin", "fixture_dir", "seed_commit_sha", "edit_commit_sha"):
        require(isinstance(report.get(key), str) and bool(report.get(key)), f"harness report missing {key}")
    jobs = report.get("jobs")
    require(isinstance(jobs, list) and len(jobs) == 2, "harness report must contain two real Engine+FreeCAD jobs")
    for index, job in enumerate(jobs):
        require(isinstance(job, dict), f"harness job {index} must be an object")
        require(job.get("status") == "passed" and job.get("exit_code") == 0, f"harness job {index} did not pass")
        require(isinstance(job.get("dsl_hash"), str) and bool(job.get("dsl_hash")), f"harness job {index} missing dsl_hash")
        checksums = job.get("relocation_stable_checksums")
        require(isinstance(checksums, dict), f"harness job {index} missing relocation_stable_checksums")
        for key in ("csv", "export_manifest", "runtime_result"):
            require(isinstance(checksums.get(key), str) and len(checksums[key]) == 64, f"harness job {index} invalid {key} checksum")
        families = job.get("record_families")
        require(isinstance(families, list), f"harness job {index} missing record_families")
        for family in ("execution", "artifact", "observation", "verification"):
            require(family in families, f"harness job {index} missing record family {family}")
        require(job.get("record_count", 0) > 0 and job.get("raw_evidence_count", 0) > 0, f"harness job {index} empty record package")
        require(job.get("artifact_record_count") == 3, f"harness job {index} artifact_record_count must be 3")
        require(isinstance(job.get("verification_outcome"), str) and bool(job.get("verification_outcome")), f"harness job {index} missing verification outcome")
    require(jobs[0].get("job_id") != jobs[1].get("job_id"), "harness jobs are not distinct")
    require(jobs[0].get("dsl_hash") == jobs[1].get("dsl_hash"), "harness jobs produced different DSL identities")
    for key in ("csv", "export_manifest", "runtime_result"):
        require(
            jobs[0]["relocation_stable_checksums"][key] == jobs[1]["relocation_stable_checksums"][key],
            f"harness relocation-stable artifact {key} differs across jobs",
        )
    require(jobs[0].get("record_count") == jobs[1].get("record_count"), "normalized record counts differ across jobs")
    require(jobs[0].get("raw_evidence_count") == jobs[1].get("raw_evidence_count"), "raw evidence counts differ across jobs")
    require(jobs[0].get("verification_outcome") == jobs[1].get("verification_outcome"), "verification outcomes differ across jobs")
    require(report.get("notifications", 0) >= 1, "harness report has no in-app notification evidence")
    require(report.get("outbox_total", 0) >= 1, "harness report has no notification outbox evidence")
    require(report.get("audit_line_count", 0) > 0, "harness report has no audit JSONL evidence")
    actions = report.get("audit_actions")
    require(isinstance(actions, dict), "harness report missing audit_actions")
    for action in REQUIRED_AUDIT_ACTIONS:
        require(actions.get(action, 0) > 0, f"harness audit actions missing {action}")
    backup = report.get("backup")
    require(isinstance(backup, dict), "harness report missing backup summary")
    require(backup.get("restore_audit") == 1, "harness backup restore audit count is not 1")
    require(backup.get("restored_head_sha") == report.get("edit_commit_sha"), "harness restored git head mismatch")
    require(backup.get("restored_objects", 0) > 0, "harness restored object inventory is empty")
    require(isinstance(backup.get("backup_dir"), str) and bool(backup.get("backup_dir")), "harness missing backup_dir")
    require(isinstance(backup.get("restored_dir"), str) and bool(backup.get("restored_dir")), "harness missing restored_dir")
    checks = report.get("checks")
    require(isinstance(checks, dict), "harness report missing checks")
    for name in REQUIRED_CHECKS:
        require(checks.get(name) is True, f"harness report check {name!r} did not pass")


def arguments(argv: list[str] | None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description=(
            "Build/resolve sibling Engine and parametron-freecad runtimes and run the "
            "real Engine+FreeCAD PDM release gate."
        )
    )
    parser.add_argument(
        "--engine-repo", type=Path,
        default=Path(os.environ.get("PARAMETRON_ENGINE_REPO") or DEFAULT_ENGINE_REPO),
        help="Sibling parametron-engine checkout (default: ../parametron-engine)",
    )
    parser.add_argument(
        "--freecad-repo", type=Path,
        default=Path(os.environ.get("PARAMETRON_FREECAD_REPO") or DEFAULT_FREECAD_REPO),
        help="Sibling parametron-freecad checkout (default: ../parametron-freecad)",
    )
    parser.add_argument("--engine-bin", type=Path, default=os.environ.get("PARAMETRON_ENGINE_BIN") or None)
    parser.add_argument("--freecad-runtime", type=Path, default=os.environ.get("PARAMETRON_FREECAD_RUNTIME") or None)
    parser.add_argument("--pdm-bin", type=Path, default=os.environ.get("PARAMETRON_PDM_BIN") or None)
    parser.add_argument("--fixture", type=Path, default=os.environ.get("PARAMETRON_RELEASE_GATE_FIXTURE") or None)
    parser.add_argument("--workspace", type=Path)
    parser.add_argument("--report", type=Path)
    parser.add_argument("--timeout", type=int, default=900)
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = arguments(argv)
    if args.timeout <= 0:
        print("release gate failed: --timeout must be positive", file=sys.stderr)
        return 1
    workspace = (args.workspace or Path(tempfile.mkdtemp(prefix="parametron-pdm-release-gate-"))).expanduser().resolve()
    workspace.mkdir(parents=True, exist_ok=True)
    report_path = (args.report or (workspace / "release-gate-report.json")).expanduser().resolve()
    harness_report_path = report_path.with_name(report_path.stem + ".harness.json")
    try:
        report_path.parent.mkdir(parents=True, exist_ok=True)
        if harness_report_path.exists():
            harness_report_path.unlink()
        nix = None
        engine_repo = engine_bin = None
        if args.engine_bin is not None:
            engine_bin = executable_path(args.engine_bin, "Engine CLI")
        else:
            nix = require_nix()
            engine_repo, engine_bin = build_engine_cli(nix, args.engine_repo, workspace, args.timeout)
        freecad_repo = freecad_wrapper = smoke = None
        if args.freecad_runtime is not None:
            freecad_wrapper = executable_path(args.freecad_runtime, "parametron-freecad launcher")
            smoke = validate_freecad_smoke(freecad_wrapper, args.timeout)
        else:
            nix = nix or require_nix()
            freecad_repo, freecad_wrapper, smoke = build_freecad_runtime(nix, args.freecad_repo, args.timeout)
        if args.pdm_bin is not None:
            pdm_bin = executable_path(args.pdm_bin, "parametron-pdm CLI")
        else:
            nix = nix or require_nix()
            pdm_bin = build_pdm_cli(nix, workspace, args.timeout)
        fixture_input = args.fixture or (freecad_repo / FIXTURE_RELATIVE if freecad_repo else args.freecad_repo / FIXTURE_RELATIVE)
        fixture_dir, fixture_sha = validate_fixture(fixture_input)

        env = os.environ.copy()
        env.update({
            "PARAMETRON_RELEASE_GATE": "1",
            "PARAMETRON_ENGINE_BIN": str(engine_bin),
            "PARAMETRON_FREECAD_RUNTIME": str(freecad_wrapper),
            "PARAMETRON_PDM_BIN": str(pdm_bin),
            "PARAMETRON_RELEASE_GATE_FIXTURE": str(fixture_dir),
            "PARAMETRON_RELEASE_GATE_REPORT": str(harness_report_path),
        })
        go_command = [
            nix or require_nix(),
            "develop", "--command", "go", "test", "./internal/pdm/e2e",
            "-run", "^TestRealEngineFreeCADReleaseGate$", "-count=1", "-v",
        ]
        completed = run_command(go_command, cwd=REPOSITORY_ROOT, env=env, timeout=args.timeout)
        if completed.returncode != 0:
            raise ReleaseGateError(
                "Go release gate test failed (exit "
                f"{completed.returncode}):\nstdout:\n{completed.stdout}\nstderr:\n{completed.stderr}"
            )
        if not harness_report_path.is_file():
            raise ReleaseGateError(f"Go release gate did not write harness report: {harness_report_path}")
        try:
            harness = json.loads(harness_report_path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError) as exc:
            raise ReleaseGateError(f"harness report is unreadable or invalid JSON: {harness_report_path}: {exc}") from exc
        validate_harness_report(harness, fixture_sha)

        wrapper_report = {
            "schemaVersion": "1.0",
            "status": "passed",
            "gate": "real-engine-freecad-release",
            "pdmRepo": {
                "path": str(REPOSITORY_ROOT),
                "revision": git_revision(REPOSITORY_ROOT),
                "binary": str(pdm_bin),
            },
            "engine": {
                "repo": "" if engine_repo is None else str(engine_repo),
                "revision": "" if engine_repo is None else git_revision(engine_repo),
                "binary": str(engine_bin),
            },
            "freecad": {
                "repo": "" if freecad_repo is None else str(freecad_repo),
                "revision": "" if freecad_repo is None else git_revision(freecad_repo),
                "wrapper": str(freecad_wrapper),
                "smoke": smoke,
            },
            "fixture": {"path": str(fixture_dir), "sha256": fixture_sha},
            "workspace": str(workspace),
            "goTest": {
                "command": go_command,
                "exitCode": 0,
                "harnessReport": str(harness_report_path),
            },
            "harnessReport": harness,
        }
        write_json(report_path, wrapper_report)
        print(json.dumps({
            "status": "passed",
            "gate": "real-engine-freecad-release",
            "report": str(report_path),
            "harnessReport": str(harness_report_path),
            "workspace": str(workspace),
        }, indent=2))
        return 0
    except Exception as exc:  # noqa: BLE001 - explicit operator-facing failure report
        message = str(exc)
        failure = {
            "schemaVersion": "1.0",
            "status": "failed",
            "gate": "real-engine-freecad-release",
            "error": message,
            "workspace": str(workspace),
        }
        try:
            write_json(report_path, failure)
        except OSError:
            pass
        print(f"release gate failed: {message}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
