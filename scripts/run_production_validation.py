#!/usr/bin/env python3
"""Run bounded, opt-in PDM load/soak, failure-injection, or upgrade validation stages.

The default Go test suite remains fast and hermetic: each validation test skips
unless its explicit gate environment variable is set. This wrapper sets the
gate variable, runs the stage inside the PDM Nix devShell, validates that the
expected test actually passed (not skipped), and writes a machine-readable
report. It is the CI stage runner used by the production-validation workflow.
"""

from __future__ import annotations

import argparse
import json
import os
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from typing import Any

REPOSITORY_ROOT = Path(__file__).resolve().parents[1]

STAGES: dict[str, dict[str, Any]] = {
    "load": {
        "gate": "PARAMETRON_LOAD_SOAK",
        "package": "./internal/pdm/e2e",
        "test": "TestLoadSoakValidation",
        "description": "bounded load/soak: concurrent checkout/check-in, SQLite numbering/queue, SSE fanout, webhook retries, runner/license-slot job concurrency",
        "boundedEnv": [
            "PARAMETRON_LOAD_WORKERS",
            "PARAMETRON_LOAD_ITERATIONS",
            "PARAMETRON_LOAD_JOBS",
            "PARAMETRON_LOAD_SSE_CLIENTS",
        ],
    },
    "failure": {
        "gate": "PARAMETRON_FAILURE_INJECTION",
        "package": "./internal/pdm/e2e",
        "test": "TestFailureInjectionValidation",
        "description": "failure injection: runner crash/stale/offline job recovery, expired locks/stale intents/orphan GC, corrupt object/database, interrupted backup/restore and write failures",
        "boundedEnv": [],
    },
    "upgrade": {
        "gate": "PARAMETRON_UPGRADE_VALIDATION",
        "package": "./internal/pdm/backup",
        "test": "TestUpgradeBackupKeyRotationValidation",
        "description": "upgrade/backup validation: legacy 0001 and pre-final DB migration to current schema, upgraded snapshot backup/verify/restore, legacy/rotated keyring continuity",
        "boundedEnv": [],
    },
}


class ValidationStageError(RuntimeError):
    pass


def require(condition: bool, message: str) -> None:
    if not condition:
        raise ValidationStageError(message)


def git_revision(repo: Path) -> str:
    try:
        completed = subprocess.run(
            ["git", "rev-parse", "HEAD"], cwd=repo, text=True, capture_output=True, timeout=30, check=False
        )
    except (OSError, subprocess.TimeoutExpired):
        return ""
    return completed.stdout.strip() if completed.returncode == 0 else ""


def write_json(path: Path, value: Any) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, indent=2, sort_keys=True) + "\n", encoding="utf-8")


def run_stage(nix: str, stage_name: str, workspace: Path, timeout: int) -> dict[str, Any]:
    spec = STAGES[stage_name]
    env = os.environ.copy()
    env[spec["gate"]] = "1"
    command = [
        nix, "develop", "--command", "go", "test", spec["package"],
        "-run", f"^{spec['test']}$", "-count=1", "-v",
    ]
    started = time.monotonic()
    try:
        completed = subprocess.run(
            command, cwd=REPOSITORY_ROOT, env=env, text=True, capture_output=True, timeout=timeout, check=False
        )
    except subprocess.TimeoutExpired as exc:
        raise ValidationStageError(
            f"stage {stage_name} timed out after {timeout}s: {' '.join(command)}"
        ) from exc
    except OSError as exc:
        raise ValidationStageError(f"stage {stage_name} could not start: {exc}") from exc
    duration_ms = int((time.monotonic() - started) * 1000)
    passed_marker = f"--- PASS: {spec['test']}"
    skipped_marker = f"--- SKIP: {spec['test']}"
    output = (completed.stdout or "") + ("\n" + completed.stderr if completed.stderr else "")
    result = {
        "name": stage_name,
        "gate": spec["gate"],
        "test": spec["test"],
        "package": spec["package"],
        "description": spec["description"],
        "command": command,
        "exitCode": completed.returncode,
        "durationMs": duration_ms,
        "boundedEnv": {key: env.get(key, "") for key in spec["boundedEnv"] if env.get(key, "") != ""},
    }
    if completed.returncode != 0:
        result.update({
            "status": "failed",
            "error": f"go test exited {completed.returncode}",
            "outputTail": output[-8000:],
        })
        raise ValidationStageError(
            f"stage {stage_name} failed (exit {completed.returncode}):\n{output[-8000:]}"
        )
    if skipped_marker in output:
        result.update({"status": "failed", "error": "validation test was skipped despite gate env", "outputTail": output[-4000:]})
        raise ValidationStageError(f"stage {stage_name} skipped despite {spec['gate']}=1")
    if passed_marker not in output:
        result.update({"status": "failed", "error": "expected validation test pass marker missing", "outputTail": output[-8000:]})
        raise ValidationStageError(f"stage {stage_name} did not report {passed_marker}")
    result.update({"status": "passed", "passedTest": spec["test"]})
    return result


def parse_arguments(argv: list[str] | None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(
        description="Run opt-in bounded PDM load/soak, failure-injection, and upgrade validation stages."
    )
    parser.add_argument("--stage", choices=["all", *STAGES.keys()], default="all")
    parser.add_argument("--workspace", type=Path)
    parser.add_argument("--report", type=Path)
    parser.add_argument("--timeout", type=int, default=600, help="Per-stage timeout seconds (default 600)")
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    args = parse_arguments(argv)
    if args.timeout <= 0:
        print("production validation failed: --timeout must be positive", file=sys.stderr)
        return 1
    workspace = (args.workspace or Path(tempfile.mkdtemp(prefix="parametron-pdm-production-validation-"))).expanduser().resolve()
    workspace.mkdir(parents=True, exist_ok=True)
    report_path = (args.report or (workspace / "production-validation-report.json")).expanduser().resolve()
    stage_names = list(STAGES) if args.stage == "all" else [args.stage]
    report: dict[str, Any] = {
        "schemaVersion": "1.0",
        "status": "failed",
        "gate": "pdm-production-validation",
        "pdmRepo": {"path": str(REPOSITORY_ROOT), "revision": git_revision(REPOSITORY_ROOT)},
        "workspace": str(workspace),
        "stagesRequested": stage_names,
        "stages": [],
    }
    try:
        nix = shutil.which("nix")
        if nix is None:
            raise ValidationStageError(
                "nix is required to run production validation stages in the PDM devShell; install Nix and re-run"
            )
        failures: list[str] = []
        for stage_name in stage_names:
            try:
                stage_result = run_stage(nix, stage_name, workspace, args.timeout)
                report["stages"].append(stage_result)
            except ValidationStageError as exc:
                report["stages"].append({
                    "name": stage_name,
                    "gate": STAGES[stage_name]["gate"],
                    "test": STAGES[stage_name]["test"],
                    "package": STAGES[stage_name]["package"],
                    "description": STAGES[stage_name]["description"],
                    "status": "failed",
                    "error": str(exc),
                })
                failures.append(f"{stage_name}: {exc}")
        if failures:
            raise ValidationStageError("; ".join(failures))
        report["status"] = "passed"
        write_json(report_path, report)
        print(json.dumps({
            "status": "passed",
            "gate": "pdm-production-validation",
            "stages": [stage["name"] for stage in report["stages"]],
            "report": str(report_path),
            "workspace": str(workspace),
        }, indent=2))
        return 0
    except Exception as exc:  # noqa: BLE001 - explicit operator-facing failure report
        message = str(exc)
        report["status"] = "failed"
        report["error"] = message
        try:
            write_json(report_path, report)
        except OSError:
            pass
        print(f"production validation failed: {message}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
