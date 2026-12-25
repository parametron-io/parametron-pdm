#!/usr/bin/env python3
"""Controlled external CAD runtime fixture for the PDM Hello CAD E2E proof.

Implements the Engine external runtime contract for the minimal fixture project
without requiring FreeCAD. `PARAMETRON_CAD_PROOF_MODE=runtime_failure` returns a
controlled runtime failure for failure-path coverage.
"""

import argparse
import hashlib
import json
import os
from pathlib import Path
import sys


def fail(message):
    print(message, file=sys.stderr)
    raise SystemExit(2)


def canonical(path):
    return Path(path).resolve(strict=False)


def beneath(root, path):
    try:
        path.relative_to(root)
    except ValueError:
        fail(f"path escapes working copy: {path}")


def write_json(path, value):
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(value, sort_keys=True, separators=(",", ":")) + "\n", encoding="utf-8")


def failure(result_path, code, message):
    write_json(result_path, {
        "schemaVersion": "1.0",
        "status": "failed",
        "failure": {
            "boundary": "freecad",
            "category": "runtime",
            "code": code,
            "message": message,
            "stage": "execute",
        },
    })
    return 17


def observed_payload(working, manifest, request):
    source = Path(manifest["sourceDocument"])
    if not source.is_absolute():
        source = working / source
    digest = hashlib.sha256(source.read_bytes()).hexdigest()
    expected = request.get("expected", {})
    bindings = {item["id"]: item for item in request.get("observationContext", {}).get("parameters", [])}
    parameters = []
    for item in expected.get("parameters", []):
        binding = bindings.get(item["id"], {})
        parameters.append({
            "id": item["id"],
            "name": binding.get("name", item.get("name", item["id"])),
            "value": item["value"],
            "valueKind": item.get("valueKind", "number"),
        })
    metadata = []
    for item in expected.get("metadata", []):
        value = digest if item["key"] == "working_copy_sha256" else item["value"]
        metadata.append({
            "id": item.get("id", item["key"]),
            "key": item["key"],
            "value": value,
            "valueKind": item.get("valueKind", "string"),
        })
    references = [{"kind": item["kind"], "name": item["name"]} for item in expected.get("references", [])]
    components = [{"id": item["id"], "kind": item["kind"], "name": item["name"]} for item in expected.get("components", [])]
    return {
        "schemaVersion": "1.0",
        "workingCopy": {"path": str(working), "sha256": digest},
        "observation": {
            "parameters": parameters,
            "metadata": metadata,
            "references": references,
            "components": components,
        },
    }


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("command")
    parser.add_argument("--working-copy", required=True)
    parser.add_argument("--manifest", required=True)
    parser.add_argument("--result", required=True)
    parser.add_argument("--output-dir", required=True)
    parser.add_argument("--observation-request", required=True)
    parser.add_argument("--reference-traversal-request", required=True)
    args = parser.parse_args()
    if args.command != "execute":
        fail("expected execute subcommand")

    names = ("working_copy", "manifest", "result", "output_dir", "observation_request", "reference_traversal_request")
    raw = {name: getattr(args, name) for name in names}
    if any(not Path(raw[name]).is_absolute() for name in names):
        fail("all aligned paths must be absolute")
    working, manifest_path, result_path, output_dir, request_path, traversal_request_path = [
        canonical(raw[name]) for name in names
    ]
    for path in (manifest_path, result_path, output_dir, request_path, traversal_request_path):
        beneath(working, path)

    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    request = json.loads(request_path.read_text(encoding="utf-8"))
    traversal_request = json.loads(traversal_request_path.read_text(encoding="utf-8"))
    if traversal_request != {"schemaVersion": "1.0", "externalTargets": []}:
        fail("unexpected traversal request")
    mode = os.environ.get("PARAMETRON_CAD_PROOF_MODE", "success")
    if mode == "runtime_failure":
        return failure(result_path, "controlled_runtime_failure", "intentional controlled runtime failure")

    artifacts = []
    for output in manifest.get("outputs", []):
        relative = output["path"]
        target = working.joinpath(*relative.split("/"))
        beneath(output_dir, target)
        target.parent.mkdir(parents=True, exist_ok=True)
        logical_expected = json.loads(json.dumps(request.get("expected", {})))
        for reference in logical_expected.get("references", []):
            if reference.get("kind") == "working_copy_path":
                reference["name"] = "source/" + Path(reference["name"]).name
        logical = json.dumps({
            "format": output["format"],
            "id": output["id"],
            "manifest": manifest,
            "requestExpected": logical_expected,
        }, sort_keys=True, separators=(",", ":"))
        target.write_bytes((logical + "\n").encode())
        artifacts.append({"id": output["id"], "format": output["format"], "path": relative})

    write_json(output_dir / "prm.observed.json", observed_payload(working, manifest, request))
    write_json(result_path, {"schemaVersion": "1.0", "status": "succeeded", "artifacts": artifacts})
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
