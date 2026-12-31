#!/usr/bin/env python3
"""Docker-based integration checks for the published runner image.

Runs the built runner image against a real PDM server container (and a MinIO
container for S3) and verifies the #135 acceptance points. Requires Docker and
the images/fixture passed through the environment by the workflow.
"""

from __future__ import annotations

import hashlib
import hmac
import http.client
import json
import os
import re
import secrets
import shutil
import subprocess
import sys
import time
import urllib.parse
from pathlib import Path
from typing import Any

REPO_ROOT = Path(__file__).resolve().parents[1]
PINS_PATH = REPO_ROOT / "docker" / "runner-pins.env"
BOOTSTRAP_TOKEN = "runner-image-test-bootstrap-token"
PROJECT_SLUG = "runner-image"
REPO_SLUG = "part"
SHELL_TEMPLATES = """apiVersion: parametron.pdm/v1
kind: JobTemplate
jobs:
  - name: default
    workflow: engine
    required_engine_version: ""
    required_adapters:
      - freecad
  - name: shell-token-check
    workflow: shell
    script: |
      if [ -r /data/state.json ] || [ -x /data ]; then
        echo "data directory is accessible" >&2
        exit 11
      fi
      case "$(cat /proc/1/environ 2>/dev/null)" in
        *pdp_runner_*|*PARAMETRON_JOIN_KEY*) echo "token visible in pid1 environ" >&2; exit 12 ;;
      esac
      case "$(env 2>/dev/null)" in
        *pdp_runner_*|*PARAMETRON_JOIN_KEY*) echo "token visible in job environment" >&2; exit 13 ;;
      esac
      echo isolated > token-check.txt
    artifacts:
      - token-check.txt
  - name: shell-leave-child
    workflow: shell
    script: |
      sleep 300 &
      exit 0
  - name: shell-ok
    workflow: shell
    script: |
      echo ok > result.txt
    artifacts:
      - result.txt
  - name: shell-slow
    workflow: shell
    script: |
      sleep 20
"""


class CheckError(RuntimeError):
    pass


def parse_env_file(path: Path) -> dict[str, str]:
    values: dict[str, str] = {}
    for line in path.read_text(encoding="utf-8").splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        key, value = line.split("=", 1)
        values[key] = value
    return values


def require(condition: bool, message: str) -> None:
    if not condition:
        raise CheckError(message)


def run(command: list[str], *, timeout: int = 120, check: bool = True, capture: bool = True) -> subprocess.CompletedProcess[str]:
    completed = subprocess.run(command, text=True, capture_output=capture, timeout=timeout, check=False)
    if check and completed.returncode != 0:
        raise CheckError(
            f"command failed ({completed.returncode}): {' '.join(command)}\n"
            f"stdout:\n{completed.stdout}\nstderr:\n{completed.stderr}"
        )
    return completed


def docker(*args: str, timeout: int = 120, check: bool = True) -> str:
    return run(["docker", *args], timeout=timeout, check=check).stdout.strip()


def free_port() -> int:
    import socket

    sock = socket.socket()
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    sock.close()
    return port


def container_process_listeners(harness: Harness, container: str, pid: int = 1) -> list[str]:
    links = docker("exec", container, "/bin/sh", "-c",
                   f'for f in /proc/{pid}/fd/*; do /bin/readlink "$f" 2>/dev/null || true; done')
    inodes = set()
    for line in links.splitlines():
        line = line.strip()
        if line.startswith("socket:[") and line.endswith("]"):
            inodes.add(line[len("socket:["):-1])
    table = docker("exec", container, "/bin/sh", "-c", "cat /proc/net/tcp /proc/net/tcp6")
    found: list[str] = []
    for line in table.splitlines():
        fields = line.split()
        if not fields or fields[0] == "sl" or len(fields) < 10:
            continue
        state, inode = fields[3], fields[9]
        if state == "0A" and inode in inodes:
            found.append(f"local={fields[1]} inode={inode}")
    return found


class Harness:
    def __init__(self) -> None:
        self.runner_image = os.environ.get("PARAMETRON_RUNNER_IMAGE", "").strip()
        self.server_image = os.environ.get("PARAMETRON_PDM_IMAGE", "").strip()
        self.minio_image = os.environ.get("PARAMETRON_MINIO_IMAGE", "").strip()
        self.fixture_dir = Path(os.environ.get("PARAMETRON_FREECAD_FIXTURE", "")).expanduser()
        self.expected_version = os.environ.get("PARAMETRON_RUNNER_VERSION", "0.2.0").strip()
        self.expected_pdm_commit = os.environ.get("PARAMETRON_PDM_COMMIT", "").strip()
        self.pins = parse_env_file(PINS_PATH)
        require(self.runner_image, "PARAMETRON_RUNNER_IMAGE is required")
        require(self.server_image, "PARAMETRON_PDM_IMAGE is required")
        require(self.minio_image, "PARAMETRON_MINIO_IMAGE is required")
        require(self.fixture_dir.is_dir(), f"fixture directory is unavailable: {self.fixture_dir}")
        self.suffix = secrets.token_hex(4)
        self.network = f"parametron-runner-test-{self.suffix}"
        self.containers: list[str] = []
        self.volumes: list[str] = []
        self.minio_host_port = 0
        self.passed: list[str] = []

    def pass_check(self, message: str) -> None:
        self.passed.append(message)
        print(f"PASS: {message}", flush=True)

    def cleanup(self) -> None:
        for container in reversed(self.containers):
            run(["docker", "rm", "-f", container], check=False)
        for volume in self.volumes:
            run(["docker", "volume", "rm", "-f", volume], check=False)
        if getattr(self, "network", ""):
            run(["docker", "network", "rm", self.network], check=False)

    def new_volume(self, name: str) -> str:
        volume = f"parametron-test-{name}-{self.suffix}"
        docker("volume", "create", volume)
        self.volumes.append(volume)
        return volume

    def start_container(self, name: str, args: list[str], *, timeout: int = 120) -> str:
        container = docker("run", "-d", "--name", name, *args, timeout=timeout)
        self.containers.append(name)
        return container

    def http(
        self,
        method: str,
        url: str,
        *,
        token: str | None = None,
        body: Any = None,
        headers: dict[str, str] | None = None,
        expect: int | None = None,
        timeout: float = 60.0,
    ) -> tuple[int, bytes, dict[str, str]]:
        parsed = urllib.parse.urlsplit(url)
        require(parsed.scheme == "http", f"unsupported URL scheme: {url}")
        connect_host = parsed.hostname or "127.0.0.1"
        connect_port = parsed.port or 80
        if connect_host == "minio":
            require(self.minio_host_port > 0, "minio host port is not configured")
            connect_host = "127.0.0.1"
            connect_port = self.minio_host_port
        path = parsed.path or "/"
        if parsed.query:
            path += "?" + parsed.query
        payload = None
        request_headers: dict[str, str] = {"Host": parsed.netloc}
        if headers:
            request_headers.update(headers)
        if body is not None:
            if isinstance(body, (dict, list)):
                payload = json.dumps(body).encode("utf-8")
                request_headers.setdefault("Content-Type", "application/json")
            elif isinstance(body, str):
                payload = body.encode("utf-8")
            else:
                payload = bytes(body)
        if token:
            request_headers["Authorization"] = f"Bearer {token}"
        connection = http.client.HTTPConnection(connect_host, connect_port, timeout=timeout)
        try:
            connection.putrequest(method, path, skip_host=True, skip_accept_encoding=True)
            for key, value in request_headers.items():
                connection.putheader(key, value)
            if payload is not None:
                connection.putheader("Content-Length", str(len(payload)))
            elif method in ("POST", "PUT", "PATCH"):
                connection.putheader("Content-Length", "0")
            connection.endheaders(payload)
            response = connection.getresponse()
            data = response.read()
            response_headers = {k.lower(): v for k, v in response.getheaders()}
        finally:
            connection.close()
        if expect is not None and response.status != expect:
            raise CheckError(f"{method} {url}: status={response.status} want {expect} body={data[:1000]!r}")
        return response.status, data, response_headers

    def api(self, base: str, method: str, path: str, *, token: str | None = BOOTSTRAP_TOKEN, body: Any = None, expect: int | None = None) -> Any:
        status, data, _ = self.http(method, base + path, token=token, body=body, expect=expect)
        if expect is None and not (200 <= status < 300):
            raise CheckError(f"{method} {path}: status={status} body={data[:1000]!r}")
        if not data:
            return None
        return json.loads(data.decode("utf-8"))

    def wait_http(self, url: str, timeout: float = 90.0, label: str = "endpoint") -> None:
        deadline = time.time() + timeout
        last = ""
        while time.time() < deadline:
            try:
                status, _, _ = self.http("GET", url, timeout=5)
                if status == 200:
                    return
                last = f"status {status}"
            except Exception as exc:  # noqa: BLE001
                last = str(exc)
            time.sleep(0.5)
        raise CheckError(f"{label} did not become ready: {last}")

    def wait_runner(self, base: str, runner_id: int, *, predicate, timeout: float = 90.0, label: str = "runner") -> dict[str, Any]:
        deadline = time.time() + timeout
        last: Any = None
        while time.time() < deadline:
            runner = self.api(base, "GET", f"/api/v1/runners/{runner_id}")
            last = runner
            if predicate(runner):
                return runner
            time.sleep(0.5)
        raise CheckError(f"{label} did not reach expected state: {last}")

    def wait_job(self, base: str, job_id: int, *, timeout: float = 240.0, label: str = "job") -> dict[str, Any]:
        deadline = time.time() + timeout
        last: Any = None
        while time.time() < deadline:
            job = self.api(base, "GET", f"/api/v1/jobs/{job_id}")
            last = job
            if job.get("status") in ("passed", "failed", "canceled"):
                return job
            time.sleep(0.5)
        raise CheckError(f"{label} did not finish: {last}")

    # --- object storage helpers -------------------------------------------------

    def upload_bytes(self, base: str, repo_id: int, content: bytes) -> str:
        digest = hashlib.sha256(content).hexdigest()
        target = self.api(base, "POST", f"/api/v1/repos/{repo_id}/objects", body={
            "sha256": digest, "size_bytes": len(content),
        })
        if not target.get("already_present"):
            upload_url = target.get("upload_url") or target.get("UploadURL")
            require(bool(upload_url), f"upload target has no URL: {target}")
            if upload_url.startswith("/"):
                upload_url = base + upload_url
            status, data, _ = self.http("PUT", upload_url, body=content, headers={"Content-Type": "application/octet-stream"})
            require(200 <= status < 300, f"object PUT failed ({status}): {data[:500]!r}")
        return digest

    def create_project_and_seed(self, base: str, *, seed_templates: bool) -> tuple[dict[str, Any], int, str]:
        project = self.api(base, "POST", "/api/v1/projects", body={
            "slug": PROJECT_SLUG, "name": "Runner Image Project",
        })
        repo = self.api(base, "POST", f"/api/v1/projects/{PROJECT_SLUG}/repos", body={"slug": REPO_SLUG})
        repo_id = int(repo["id"])
        required = [
            "prm.project.json",
            "cube.project.dsl",
            "prm.cad.json",
            "prm.semantic-map.json",
            "tables/cube_variants.json",
            "input/cube.FCStd",
        ]
        files = {relative: (self.fixture_dir / relative).read_bytes() for relative in required}
        require(files["input/cube.FCStd"].startswith(b"PK"), "fixture cube.FCStd is not a real FCStd zip (LFS pointer?)")
        changes = []
        for relative in sorted(files):
            digest = self.upload_bytes(base, repo_id, files[relative])
            changes.append({"path": relative, "action": "add", "sha256": digest})
        checkout = self.api(base, "POST", f"/api/v1/repos/{repo_id}/checkout", body={
            "scope": "file", "paths": sorted(files),
        })
        checkin = self.api(base, "POST", f"/api/v1/repos/{repo_id}/checkin", body={
            "base_commit_sha": checkout.get("base_commit_sha", ""),
            "idempotency_key": f"seed-{self.suffix}",
            "changes": changes,
        })
        lock_group = checkout.get("lock_group_id")
        if lock_group:
            self.api(base, "DELETE", f"/api/v1/repos/{repo_id}/locks/{lock_group}")
        commit = checkin["commit_sha"]
        if seed_templates:
            self.update_config_template(base, int(project["configRepoId"]))
        return project, repo_id, commit

    def upload_raw(self, base: str, repo_id: int, content: bytes) -> str:
        return self.upload_bytes(base, repo_id, content)

    def update_config_template(self, base: str, config_repo_id: int) -> None:
        branch = f"cfg-runner-image-{self.suffix}"
        self.api(base, "POST", f"/api/v1/repos/{config_repo_id}/branches", body={
            "name": branch, "start_point": "main",
        })
        checkout = self.api(base, "POST", f"/api/v1/repos/{config_repo_id}/checkout", body={
            "scope": "file", "branch": branch, "paths": ["templates/ci.yaml"],
        })
        digest = self.upload_raw(base, config_repo_id, SHELL_TEMPLATES.encode("utf-8"))
        checkin = self.api(base, "POST", f"/api/v1/repos/{config_repo_id}/checkin", body={
            "branch": branch,
            "base_commit_sha": checkout.get("base_commit_sha", ""),
            "idempotency_key": f"cfg-{self.suffix}",
            "changes": [{"path": "templates/ci.yaml", "action": "modify", "sha256": digest}],
        })
        lock_group = checkout.get("lock_group_id")
        if lock_group:
            self.api(base, "DELETE", f"/api/v1/repos/{config_repo_id}/locks/{lock_group}")
        pr = self.api(base, "POST", f"/api/v1/repos/{config_repo_id}/pull-requests", body={
            "title": "Add runner image shell templates",
            "body": "Used by the runner image integration test.",
            "source_branch": branch,
            "target_branch": "main",
        })
        number = pr["number"]
        self.api(base, "POST", f"/api/v1/repos/{config_repo_id}/pull-requests/{number}/reviews", body={
            "status": "approved",
        })
        self.api(base, "POST", f"/api/v1/repos/{config_repo_id}/pull-requests/{number}/release", body={})

    # --- MinIO / S3 helpers -----------------------------------------------------

    def sigv4_request(
        self,
        method: str,
        path: str,
        *,
        query: str = "",
        body: bytes = b"",
        access_key: str,
        secret_key: str,
        region: str = "us-east-1",
    ) -> tuple[int, bytes]:
        host = "minio:9000"
        now = time.strftime("%Y%m%dT%H%M%SZ", time.gmtime())
        datestamp = now[:8]
        payload_hash = hashlib.sha256(body).hexdigest()
        canonical_uri = urllib.parse.quote(path, safe="/~")
        canonical_headers = (
            f"host:{host}\n"
            f"x-amz-content-sha256:{payload_hash}\n"
            f"x-amz-date:{now}\n"
        )
        signed_headers = "host;x-amz-content-sha256;x-amz-date"
        canonical_request = (
            f"{method}\n{canonical_uri}\n{query}\n{canonical_headers}\n"
            f"{signed_headers}\n{payload_hash}"
        )
        scope = f"{datestamp}/{region}/s3/aws4_request"
        string_to_sign = (
            f"AWS4-HMAC-SHA256\n{now}\n{scope}\n"
            f"{hashlib.sha256(canonical_request.encode()).hexdigest()}"
        )

        def sign(key: bytes, value: str) -> bytes:
            return hmac.new(key, value.encode(), hashlib.sha256).digest()

        k_date = sign(("AWS4" + secret_key).encode(), datestamp)
        k_region = sign(k_date, region)
        k_service = sign(k_region, "s3")
        k_signing = sign(k_service, "aws4_request")
        signature = hmac.new(k_signing, string_to_sign.encode(), hashlib.sha256).hexdigest()
        authorization = (
            f"AWS4-HMAC-SHA256 Credential={access_key}/{scope}, "
            f"SignedHeaders={signed_headers}, Signature={signature}"
        )
        connection = http.client.HTTPConnection("127.0.0.1", self.minio_host_port, timeout=30)
        try:
            target = path + (f"?{query}" if query else "")
            connection.putrequest(method, target, skip_host=True, skip_accept_encoding=True)
            connection.putheader("Host", host)
            connection.putheader("x-amz-content-sha256", payload_hash)
            connection.putheader("x-amz-date", now)
            connection.putheader("Authorization", authorization)
            connection.putheader("Content-Length", str(len(body)))
            connection.endheaders(body)
            response = connection.getresponse()
            return response.status, response.read()
        finally:
            connection.close()

    def minio_put_bucket(self, bucket: str, access_key: str, secret_key: str) -> None:
        status, data = self.sigv4_request("PUT", f"/{bucket}", access_key=access_key, secret_key=secret_key)
        require(status in (200, 409), f"create MinIO bucket failed ({status}): {data[:500]!r}")

    def minio_get_object(self, bucket: str, key: str, access_key: str, secret_key: str) -> bytes:
        status, data = self.sigv4_request("GET", f"/{bucket}/{key}", access_key=access_key, secret_key=secret_key)
        require(status == 200, f"MinIO GET {key} failed ({status}): {data[:500]!r}")
        return data


def start_server(
    harness: Harness,
    *,
    name: str,
    volume: str,
    port: int,
    extra_env: dict[str, str] | None = None,
) -> str:
    env_args = [
        "-e", "PDM_ADDR=:8080",
        "-e", "PDM_DATA_DIR=/data",
        "-e", "PDM_DEPLOYMENT_MODE=single-node",
        "-e", "PDM_RUNNER_LEGACY_TOKEN_ENABLED=false",
        "-e", f"PDM_BOOTSTRAP_TOKEN={BOOTSTRAP_TOKEN}",
        "-e", "PDM_RUNNER_STALE_AFTER=5s",
        "-e", "PDM_RUNNER_OFFLINE_AFTER=10s",
        "-e", "PDM_JOB_LEASE_DURATION=20s",
        "-e", "PDM_SHUTDOWN_TIMEOUT=10s",
    ]
    for key, value in (extra_env or {}).items():
        env_args += ["-e", f"{key}={value}"]
    harness.start_container(name, [
        "--network", harness.network,
        "-p", f"127.0.0.1:{port}:8080",
        "-v", f"{volume}:/data",
        *env_args,
        harness.server_image,
    ])
    return f"http://127.0.0.1:{port}"


def start_runner(
    harness: Harness,
    *,
    name: str,
    volume: str,
    server_url: str | None,
    join_key: str | None,
    allow_commands: bool | None,
    extra_args: list[str] | None = None,
    restart: str = "unless-stopped",
    network: str | None = None,
) -> str:
    args = [
        "--network", network or harness.network,
        "-v", f"{volume}:/data",
    ]
    if restart:
        args += ["--restart", restart]
    if server_url is not None:
        args += ["-e", f"PARAMETRON_SERVER={server_url}"]
    if join_key is not None:
        args += ["-e", f"PARAMETRON_JOIN_KEY={join_key}"]
    if allow_commands is not None:
        args += ["-e", f"PARAMETRON_ALLOW_COMMANDS={'true' if allow_commands else 'false'}"]
    args += extra_args or []
    args.append(harness.runner_image)
    harness.start_container(name, args)
    return name


def create_join_key(harness: Harness, base: str, name: str) -> tuple[int, str]:
    issue = harness.api(base, "POST", "/api/v1/runners/join-keys", body={"name": name, "project_id": None})
    return int(issue["runner"]["id"]), issue["join_key"]


def enqueue_job(harness: Harness, base: str, repo_id: int, commit: str, *, job_definition: str | None = None) -> dict[str, Any]:
    body: dict[str, Any] = {
        "commit_sha": commit,
        "required_engine_version": "dev",
        "required_adapters": ["freecad"],
    }
    if job_definition:
        body = {"commit_sha": commit, "job_definition": job_definition}
    return harness.api(base, "POST", f"/api/v1/repos/{repo_id}/jobs", body=body)


def check_image_metadata(harness: Harness) -> None:
    info = json.loads(docker("image", "inspect", harness.runner_image))
    image = info[0]
    size = int(image["Size"])
    print(f"runner_image_size_bytes={size}", flush=True)
    labels = image.get("Config", {}).get("Labels") or {}
    require(labels.get("org.opencontainers.image.version") == harness.expected_version,
            f"image version label = {labels.get('org.opencontainers.image.version')!r}, want {harness.expected_version!r}")
    if harness.expected_pdm_commit:
        require(labels.get("org.opencontainers.image.revision") == harness.expected_pdm_commit,
                f"pdm revision label = {labels.get('org.opencontainers.image.revision')!r}")
    require(labels.get("org.parametron.runner.engine.commit") == harness.pins["ENGINE_COMMIT"],
            f"engine commit label = {labels.get('org.parametron.runner.engine.commit')!r}")
    require(labels.get("org.parametron.runner.freecad.commit") == harness.pins["FREECAD_COMMIT"],
            f"freecad commit label = {labels.get('org.parametron.runner.freecad.commit')!r}")
    require(labels.get("org.parametron.runner.freecad.version") == harness.pins["FREECAD_VERSION"],
            f"freecad version label = {labels.get('org.parametron.runner.freecad.version')!r}")
    require(image.get("Config", {}).get("ExposedPorts") in (None, {}), "runner image must not expose or publish ports")
    healthcheck = image.get("Config", {}).get("Healthcheck") or {}
    require(healthcheck.get("Test"), "runner image has no healthcheck")
    require(not any("http" in str(part) or "8080" in str(part) for part in healthcheck.get("Test", [])),
            f"healthcheck must not probe a port: {healthcheck.get('Test')}")
    licenses = docker("run", "--rm", "--entrypoint", "/bin/sh", harness.runner_image, "-c",
                      "ls /usr/share/licenses/parametron-runner")
    for required in (
        "parametron-pdm-LICENSE.txt",
        "parametron-engine-LICENSE.txt",
        "parametron-freecad-LICENSE.txt",
        "freecad-LICENSE.txt",
    ):
        require(required in licenses.splitlines(), f"missing licence text in image: {required} ({licenses})")
    uid = docker("run", "--rm", "--entrypoint", "/usr/bin/id", harness.runner_image, "-u", "parametron-job")
    require(int(uid) not in (0, 65534), f"image job user must be its own non-nobody user, got uid {uid}")
    harness.pass_check("image metadata, labels, licenses, healthcheck, own job user, no exposed ports")


def check_offline_freecad_smoke(harness: Harness) -> None:
    completed = run([
        "docker", "run", "--rm", "--network", "none", "--user", "10002:10002",
        "-e", "HOME=/tmp", "-e", "TMPDIR=/tmp",
        "--entrypoint", "/usr/local/bin/parametron-freecad",
        harness.runner_image, "smoke",
    ], timeout=120)
    lines = [line.strip() for line in completed.stdout.splitlines() if line.strip()]
    require(bool(lines), "parametron-freecad smoke printed no JSON")
    payload = json.loads(lines[-1])
    require(payload.get("status") == "ok", f"FreeCAD smoke status: {payload}")
    require(payload.get("host") == "freecadcmd", f"FreeCAD smoke host: {payload}")
    version = payload.get("freecadVersion")
    require(isinstance(version, list) and version[:3] == ["1", "1", "4"], f"freecad version is not 1.1.4: {version!r}")
    harness.pass_check("FreeCAD 1.1.4 smoke works offline without a display")


def check_minio_storage(harness: Harness) -> None:
    minio_name = f"minio-{harness.suffix}"
    minio_port = free_port()
    harness.minio_host_port = minio_port
    minio_volume = harness.new_volume("minio")
    harness.start_container(minio_name, [
        "--network", harness.network,
        "--network-alias", "minio",
        "-p", f"127.0.0.1:{minio_port}:9000",
        "-v", f"{minio_volume}:/data",
        "-e", "MINIO_ROOT_USER=testaccess",
        "-e", "MINIO_ROOT_PASSWORD=testsecret123",
        harness.minio_image,
    ])
    harness.wait_http(f"http://127.0.0.1:{minio_port}/minio/health/ready", label="MinIO")
    harness.minio_put_bucket("parametron-pdm", "testaccess", "testsecret123")

    server_port = free_port()
    server_name = f"pdm-s3-{harness.suffix}"
    server_volume = harness.new_volume("pdm-s3")
    base = start_server(harness, name=server_name, volume=server_volume, port=server_port, extra_env={
        "PDM_OBJECT_STORE": "s3",
        "PDM_S3_ENDPOINT": "http://minio:9000",
        "PDM_S3_BUCKET": "parametron-pdm",
        "PDM_S3_REGION": "us-east-1",
        "PDM_S3_ACCESS_KEY_ID": "testaccess",
        "PDM_S3_SECRET_ACCESS_KEY": "testsecret123",
        "PDM_S3_PATH_STYLE": "true",
        "PDM_S3_USE_TLS": "false",
        "PDM_S3_TIMEOUT": "10s",
        "PDM_S3_RETRIES": "1",
    })
    harness.wait_http(base + "/readyz", label="S3 PDM server")
    _, repo_id, commit = harness.create_project_and_seed(base, seed_templates=False)
    runner_id, join_key = create_join_key(harness, base, f"image-runner-s3-{harness.suffix}")
    runner_name = f"runner-s3-{harness.suffix}"
    runner_volume = harness.new_volume("runner-s3")
    start_runner(harness, name=runner_name, volume=runner_volume, server_url=f"http://{server_name}:8080",
                 join_key=join_key, allow_commands=False)
    ready = harness.wait_runner(
        base, runner_id,
        predicate=lambda r: r.get("phase") == "ready" and (r.get("check") or {}).get("status") == "passed",
        label="S3 runner",
    )
    require(ready.get("cad_version", "").startswith("1.1.4"), f"S3 runner cad_version={ready.get('cad_version')!r}")

    job = enqueue_job(harness, base, repo_id, commit)
    result = harness.wait_job(base, int(job["id"]), timeout=240, label="S3 engine job")
    require(result.get("status") == "passed" and result.get("record_package_id"),
            f"S3 engine job did not pass cleanly: {result}")
    artifacts = result.get("artifacts") or []
    require(bool(artifacts), "S3 engine job returned no artifacts")
    artifact_sha = artifacts[0]["sha256"]
    key = f"{artifact_sha[:2]}/{artifact_sha}"
    object_bytes = harness.minio_get_object("parametron-pdm", key, "testaccess", "testsecret123")
    require(hashlib.sha256(object_bytes).hexdigest() == artifact_sha, "MinIO stored artifact digest mismatch")
    server_local = run(["docker", "exec", server_name, "/bin/sh", "-c",
                        f"test ! -e /data/objects/{key} && echo absent"], check=False)
    require(server_local.returncode == 0, "server stored an object locally in S3 mode")
    harness.pass_check("S3/MinIO job passes and artifact goes directly to MinIO storage")

    run(["docker", "rm", "-f", runner_name], check=False)
    run(["docker", "rm", "-f", server_name], check=False)
    run(["docker", "rm", "-f", minio_name], check=False)


def check_storage_unreachable(harness: Harness) -> None:
    server_port = free_port()
    server_name = f"pdm-unreachable-{harness.suffix}"
    server_volume = harness.new_volume("pdm-unreachable")
    base = start_server(harness, name=server_name, volume=server_volume, port=server_port, extra_env={
        "PDM_OBJECT_STORE": "s3",
        "PDM_S3_ENDPOINT": "http://storage-unreachable:9000",
        "PDM_S3_BUCKET": "parametron-pdm",
        "PDM_S3_REGION": "us-east-1",
        "PDM_S3_ACCESS_KEY_ID": "testaccess",
        "PDM_S3_SECRET_ACCESS_KEY": "testsecret123",
        "PDM_S3_PATH_STYLE": "true",
        "PDM_S3_USE_TLS": "false",
        "PDM_S3_TIMEOUT": "2s",
        "PDM_S3_RETRIES": "0",
    })
    harness.wait_http(base + "/healthz", label="unreachable-storage server")
    runner_id, join_key = create_join_key(harness, base, f"image-runner-nostorage-{harness.suffix}")
    runner_name = f"runner-nostorage-{harness.suffix}"
    runner_volume = harness.new_volume("runner-nostorage")
    start_runner(harness, name=runner_name, volume=runner_volume, server_url=f"http://{server_name}:8080",
                 join_key=join_key, allow_commands=False)
    runner = harness.wait_runner(
        base, runner_id,
        predicate=lambda r: r.get("phase") == "problem" and (r.get("check") or {}).get("code") == "storage_unreachable",
        timeout=120,
        label="storage-unreachable runner",
    )
    require(runner["phase"] == "problem" and runner["check"]["code"] == "storage_unreachable",
            f"unexpected storage-unreachable phase: {runner}")
    harness.pass_check("unreachable storage gives phase=problem with storage_unreachable")
    run(["docker", "rm", "-f", runner_name], check=False)
    run(["docker", "rm", "-f", server_name], check=False)


def check_dns_restart(harness: Harness) -> None:
    """Runner exits when its server name is unknown and Docker restarts it; once
    DNS works again it reconnects with the same runner id and container."""
    dns_network = f"parametron-dns-restart-{harness.suffix}"
    server_name = f"pdm-dns-{harness.suffix}"
    join_runner = f"runner-dns-join-{harness.suffix}"
    runner_name = f"runner-dns-{harness.suffix}"
    unknown_name = f"pdm-dns-unknown-{harness.suffix}.invalid"
    docker("network", "create", dns_network)
    try:
        server_port = free_port()
        server_volume = harness.new_volume("pdm-dns")
        base = start_server(harness, name=server_name, volume=server_volume, port=server_port)
        harness.wait_http(base + "/readyz", label="DNS restart PDM server")
        runner_id, join_key = create_join_key(harness, base, f"image-runner-dns-{harness.suffix}")
        runner_volume = harness.new_volume("runner-dns")
        # First join once on the normal network and save the runner identity in /data.
        start_runner(harness, name=join_runner, volume=runner_volume,
                     server_url=f"http://{server_name}:8080", join_key=join_key,
                     allow_commands=False)
        harness.wait_runner(
            base, runner_id,
            predicate=lambda r: r.get("phase") == "ready" and (r.get("check") or {}).get("status") == "passed",
            timeout=120,
            label="DNS join runner",
        )
        run(["docker", "rm", "-f", join_runner], check=False)
        # Start the same runner state in a container whose server name does not exist yet,
        # like a container started before the VPN DNS is up. Docker restarts it after 2 minutes.
        start_runner(harness, name=runner_name, volume=runner_volume,
                     server_url=f"http://{unknown_name}:8080", join_key=None,
                     allow_commands=False, network=dns_network)
        container_id = docker("inspect", "-f", "{{.Id}}", runner_name)
        deadline = time.time() + 200
        restarts = 0
        while time.time() < deadline:
            restarts = int(docker("inspect", "-f", "{{.RestartCount}}", runner_name))
            if restarts >= 1:
                break
            time.sleep(1)
        if restarts < 1:
            diagnostics = subprocess.run(
                ["docker", "logs", "--tail", "60", runner_name],
                text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30, check=False,
            ).stdout
            raise CheckError(
                "runner did not exit and restart after its server name was not found for 2 minutes\n"
                + diagnostics
            )
        require(docker("inspect", "-f", "{{.Id}}", runner_name) == container_id,
                "Docker replaced the runner container instead of restarting it")
        completed = subprocess.run(
            ["docker", "logs", runner_name],
            text=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30, check=False,
        )
        logs = completed.stdout
        require(f"Cannot find {unknown_name}: this computer does not know that name." in logs,
                f"runner log did not report unknown server name:\n{logs[-4000:]}")
        require("Runner will start again to read the DNS settings." in logs,
                f"runner log did not report DNS restart:\n{logs[-4000:]}")
        # Make the name known; the restarted runner connects under the same id and container.
        docker("network", "connect", "--alias", unknown_name, dns_network, server_name)
        reconnected = harness.wait_runner(
            base, runner_id,
            predicate=lambda r: r.get("phase") == "ready" and (r.get("check") or {}).get("status") == "passed",
            timeout=120,
            label="DNS recovered runner",
        )
        require(int(reconnected["id"]) == runner_id,
                f"runner id changed after DNS restart: got {reconnected.get('id')} want {runner_id}")
        require(docker("inspect", "-f", "{{.Id}}", runner_name) == container_id,
                "runner container changed after DNS restart")
        harness.pass_check(
            "runner exits when its server name is unknown, Docker restarts it, "
            "and it reconnects with the same runner id once the name resolves"
        )
    finally:
        run(["docker", "rm", "-f", join_runner], check=False)
        run(["docker", "rm", "-f", runner_name], check=False)
        run(["docker", "rm", "-f", server_name], check=False)
        run(["docker", "network", "rm", dns_network], check=False)


def main() -> int:
    harness = Harness()
    try:
        docker("network", "create", harness.network)
        check_image_metadata(harness)
        check_offline_freecad_smoke(harness)

        # Shared local-storage server for the main runner, command capability,
        # restart/update, stop/recovery, and cleanup-failure checks.
        server_port = free_port()
        server_name = f"pdm-main-{harness.suffix}"
        server_volume = harness.new_volume("pdm-main")
        base = start_server(harness, name=server_name, volume=server_volume, port=server_port)
        harness.wait_http(base + "/readyz", label="PDM server")
        _, repo_id, commit = harness.create_project_and_seed(base, seed_templates=True)

        # Runner without PARAMETRON_ALLOW_COMMANDS must not report shell.
        no_shell_id, no_shell_key = create_join_key(harness, base, f"image-runner-engine-{harness.suffix}")
        no_shell_name = f"runner-engine-only-{harness.suffix}"
        no_shell_volume = harness.new_volume("runner-engine-only")
        start_runner(harness, name=no_shell_name, volume=no_shell_volume, server_url=f"http://{server_name}:8080",
                     join_key=no_shell_key, allow_commands=None)
        no_shell = harness.wait_runner(
            base, no_shell_id,
            predicate=lambda r: r.get("phase") == "ready",
            label="engine-only runner",
        )
        require(no_shell.get("capabilities") == ["engine"],
                f"runner without PARAMETRON_ALLOW_COMMANDS capabilities={no_shell.get('capabilities')}")
        harness.pass_check("runner without PARAMETRON_ALLOW_COMMANDS does not report shell")
        run(["docker", "rm", "-f", no_shell_name], check=False)

        # Main runner with shell capability, join key and first-start timing.
        runner_id, join_key = create_join_key(harness, base, f"image-runner-{harness.suffix}")
        runner_name = f"runner-main-{harness.suffix}"
        runner_volume = harness.new_volume("runner-main")
        started = time.time()
        start_runner(harness, name=runner_name, volume=runner_volume, server_url=f"http://{server_name}:8080",
                     join_key=join_key, allow_commands=True)
        ready = harness.wait_runner(
            base, runner_id,
            predicate=lambda r: r.get("phase") == "ready" and (r.get("check") or {}).get("status") == "passed",
            timeout=120,
            label="main runner",
        )
        first_start = time.time() - started
        print(f"first_start_seconds={first_start:.2f}", flush=True)
        require(ready.get("phase") == "ready" and (ready.get("check") or {}).get("status") == "passed",
                f"runner did not pass check: {ready}")
        require(ready.get("cad_version", "").startswith("1.1.4"), f"cad_version={ready.get('cad_version')!r}")
        require("shell" in (ready.get("capabilities") or []) and "engine" in (ready.get("capabilities") or []),
                f"runner capabilities={ready.get('capabilities')}")
        require(ready.get("version") == harness.expected_version, f"runner version={ready.get('version')!r}")
        require(ready.get("name") == f"image-runner-{harness.suffix}", f"runner name={ready.get('name')!r}")
        harness.pass_check("join with key, FreeCAD check passes, phase=ready with shell capability")

        # No listening port in the container.
        require(not docker("port", runner_name), "runner publishes a port")
        listeners = container_process_listeners(harness, runner_name)
        require(not listeners, f"runner process has listening TCP sockets: {listeners}")
        all_listeners = docker("exec", runner_name, "/bin/sh", "-c",
                               "grep -E ' 0A ' /proc/net/tcp /proc/net/tcp6 2>/dev/null || true")
        if all_listeners:
            print(f"note: other container-netns listeners: {all_listeners}", flush=True)
        harness.pass_check("runner opens no listening port and publishes none")

        # A job cannot read the runner token or data directory.
        token_job = enqueue_job(harness, base, repo_id, commit, job_definition="shell-token-check")
        token_result = harness.wait_job(base, int(token_job["id"]), timeout=120, label="token isolation job")
        require(token_result.get("status") == "passed", f"token isolation job failed: {token_result}")
        harness.pass_check("job cannot read runner token or /data")

        # Real Engine+FreeCAD job with the real canonical fixture.
        engine_job = enqueue_job(harness, base, repo_id, commit)
        engine_result = harness.wait_job(base, int(engine_job["id"]), timeout=300, label="real engine job")
        require(engine_result.get("status") == "passed", f"real engine job failed: {engine_result}")
        require(engine_result.get("record_package_id"), f"real engine job has no record package: {engine_result}")
        artifacts = engine_result.get("artifacts") or []
        require(len(artifacts) >= 3, f"real engine job returned too few artifacts: {engine_result}")
        artifact_sha = artifacts[0]["sha256"]
        local_artifact = run(["docker", "exec", server_name, "/bin/sh", "-c",
                              f"test -f /data/objects/{artifact_sha[:2]}/{artifact_sha} && echo present"], check=False)
        require(local_artifact.returncode == 0, "server did not store real job artifact")
        harness.pass_check("real Engine+FreeCAD job passes and results are stored on the server")

        # Restart keeps identity and capability.
        docker("restart", runner_name)
        restarted = harness.wait_runner(
            base, runner_id,
            predicate=lambda r: r.get("phase") == "ready" and (r.get("check") or {}).get("status") == "passed",
            timeout=120,
            label="restarted runner",
        )
        require(restarted.get("name") == ready.get("name"), f"restart changed runner name: {restarted}")
        require("shell" in (restarted.get("capabilities") or []), "restart changed capabilities")
        harness.pass_check("restart keeps the runner identity, check, and capabilities")

        # Update: remove container, start new image same volume with no key/server.
        docker("rm", "-f", runner_name)
        start_runner(harness, name=runner_name, volume=runner_volume, server_url=None,
                     join_key=None, allow_commands=True)
        updated = harness.wait_runner(
            base, runner_id,
            predicate=lambda r: r.get("phase") == "ready" and (r.get("check") or {}).get("status") == "passed",
            timeout=120,
            label="updated runner",
        )
        require(updated.get("name") == ready.get("name"), f"update changed runner name: {updated}")
        require("shell" in (updated.get("capabilities") or []),
                f"update lost shell capability: {updated.get('capabilities')}")
        harness.pass_check("update with same volume and no key keeps runner, name, and shell capability")

        # Starting the runner empties /work/jobs (only that folder) after an abrupt kill.
        workdir_id, workdir_key = create_join_key(harness, base, f"image-runner-workdir-{harness.suffix}")
        workdir_name = f"runner-workdir-{harness.suffix}"
        workdir_volume = harness.new_volume("runner-workdir")
        start_runner(harness, name=workdir_name, volume=workdir_volume,
                     server_url=f"http://{server_name}:8080", join_key=workdir_key,
                     allow_commands=False, restart="no")
        harness.wait_runner(
            base, workdir_id,
            predicate=lambda r: r.get("phase") == "ready",
            timeout=120,
            label="workdir cleanup runner",
        )
        docker("exec", workdir_name, "/bin/sh", "-c",
               "mkdir -p /work/jobs/1/workspace /work/other && "
               "printf stale > /work/jobs/1/workspace/secret.txt && "
               "printf keep > /work/keep.txt && printf other > /work/other/keep.txt")
        docker("kill", workdir_name)
        docker("start", workdir_name)
        harness.wait_runner(
            base, workdir_id,
            predicate=lambda r: r.get("phase") == "ready" and (r.get("check") or {}).get("status") == "passed",
            timeout=120,
            label="restarted workdir cleanup runner",
        )
        cleaned = docker("exec", workdir_name, "/bin/sh", "-c",
                         "test ! -e /work/jobs/1 && test -f /work/keep.txt && "
                         "test -f /work/other/keep.txt && echo clean")
        require(cleaned == "clean", f"startup did not clean only /work/jobs: {cleaned}")
        harness.pass_check("runner start empties only /work/jobs after docker kill/start")
        run(["docker", "rm", "-f", workdir_name], check=False)

        # docker stop ends within 30s; server recovers its running job to waiting.
        slow_job = enqueue_job(harness, base, repo_id, commit, job_definition="shell-slow")
        deadline = time.time() + 60
        while True:
            current = harness.api(base, "GET", f"/api/v1/jobs/{slow_job['id']}")
            if current.get("status") == "running":
                break
            require(time.time() < deadline, f"slow job was not picked: {current}")
            time.sleep(0.5)
        stop_started = time.time()
        docker("stop", "--time", "30", runner_name, timeout=40)
        stop_elapsed = time.time() - stop_started
        require(stop_elapsed < 30, f"docker stop took {stop_elapsed:.2f}s (>30s)")
        # Server recovery runs once a minute; wait for the interrupted job to be queued again.
        recovered = None
        deadline = time.time() + 120
        while time.time() < deadline:
            current = harness.api(base, "GET", f"/api/v1/jobs/{slow_job['id']}")
            if current.get("status") == "queued":
                recovered = current
                break
            require(current.get("status") != "passed", f"interrupted slow job unexpectedly passed: {current}")
            time.sleep(1)
        require(recovered is not None and recovered.get("status") == "queued",
                f"server did not return job to waiting: {recovered}")
        harness.api(base, "POST", f"/api/v1/jobs/{slow_job['id']}/cancel", body={})
        harness.pass_check(f"docker stop ended runner in {stop_elapsed:.2f}s and server returned job to waiting")

        # Cleanup failure: container restarts by itself and next job passes.
        cleanup_id, cleanup_key = create_join_key(harness, base, f"image-runner-cleanup-{harness.suffix}")
        cleanup_name = f"runner-cleanup-{harness.suffix}"
        cleanup_volume = harness.new_volume("runner-cleanup")
        start_runner(harness, name=cleanup_name, volume=cleanup_volume, server_url=f"http://{server_name}:8080",
                     join_key=cleanup_key, allow_commands=True, extra_args=["--cap-drop=KILL"])
        harness.wait_runner(
            base, cleanup_id,
            predicate=lambda r: r.get("phase") == "ready",
            timeout=120,
            label="cleanup runner",
        )
        leave_job = enqueue_job(harness, base, repo_id, commit, job_definition="shell-leave-child")
        leave_result = harness.wait_job(base, int(leave_job["id"]), timeout=120, label="cleanup-failure job")
        failure = leave_result.get("failure") or {}
        require(leave_result.get("status") == "failed" and failure.get("code") == "job_process_cleanup_failed",
                f"cleanup-failure job result unexpected: {leave_result}")
        deadline = time.time() + 60
        restarts = 0
        while time.time() < deadline:
            restarts = int(docker("inspect", "-f", "{{.RestartCount}}", cleanup_name))
            if restarts >= 1:
                break
            time.sleep(1)
        require(restarts >= 1, "container did not restart after job_process_cleanup_failed")
        harness.wait_runner(
            base, cleanup_id,
            predicate=lambda r: r.get("phase") == "ready" and (r.get("check") or {}).get("status") == "passed",
            timeout=120,
            label="restarted cleanup runner",
        )
        ok_job = enqueue_job(harness, base, repo_id, commit, job_definition="shell-ok")
        ok_result = harness.wait_job(base, int(ok_job["id"]), timeout=120, label="post-restart job")
        require(ok_result.get("status") == "passed", f"post-restart job failed: {ok_result}")
        harness.pass_check("cleanup failure reports job, restarts container automatically, next job passes")
        run(["docker", "rm", "-f", cleanup_name], check=False)

        # S3/MinIO direct transfer and unreachable-storage phase.
        check_minio_storage(harness)
        check_storage_unreachable(harness)
        # Runner exits after a continuous name-not-found error; Docker restarts it.
        check_dns_restart(harness)

        run(["docker", "rm", "-f", server_name], check=False)
        print(f"all runner image checks passed ({len(harness.passed)})", flush=True)
        for item in harness.passed:
            print(f"  ok - {item}")
        return 0
    except Exception as exc:  # noqa: BLE001
        print(f"FAILED: {exc}", file=sys.stderr, flush=True)
        try:
            docker("ps", "-a", "--format", "{{.Names}} {{.Status}}")
        except Exception:
            pass
        return 1
    finally:
        harness.cleanup()


if __name__ == "__main__":
    raise SystemExit(main())
