# ADR 0061: Runner Docker Image with Engine and FreeCAD 1.1.4

- Status: Accepted
- Date: 2026-12-31

## Context

A person should start a Parametron Runner with one `docker run` command that
already contains the runner, the Engine CLI, and exactly FreeCAD 1.1.4. The
runner joins with a one-time key, runs jobs as a dedicated non-root user, opens
no port, and transfers files directly to S3 with signed URLs.

## Decision

- **FreeCAD 1.1.4 comes from the official FreeCAD 1.1.4 x86_64 AppImage.** The
  release asset `FreeCAD_1.1.4-Linux-x86_64-py311.AppImage` is downloaded with
  its published SHA-256 and extracted with `--appimage-extract` during the image
  build; the extracted AppDir lives at `/opt/freecad` (about 3.1 GiB
  uncompressed). The AppImage bundles FreeCAD 1.1.4 and its Python 3.11 runtime;
  `parametron-freecad` runs through that bundled Python and the bundled
  `freecadcmd` shim (`/usr/local/bin/freecadcmd`).
  - The alternative Nix FreeCAD 1.1.4 closure used by the development shells
    was measured at about 5.8 GiB uncompressed (669 store paths), including
    GUI/Qt extras; the official AppImage is both smaller and the upstream
    1.1.4 build. The AppImage needs no FUSE in the image because extraction
    happens at build time, and it works headless without network access.
  - Measured built image: `docker image inspect` reports **983,601,415 bytes
    (~938 MiB)**; extracted `/opt/freecad` is about 3.1 GiB inside the
    container. CI measured container start-to-ready (`phase=ready` with
    passed FreeCAD check) at **0.64 s** on the GitHub runner.
- **One pinned inputs file.** `docker/runner-pins.env` pins the exact
  `parametron-engine` and `parametron-freecad` commits, their GitHub source
  tarball URLs and SHA-256 digests, the FreeCAD 1.1.4 AppImage URL/SHA-256,
  and the test-only MinIO release binary URL/SHA-256. `Dockerfile.runner`
  verifies every downloaded source/AppImage with `sha256sum`; base images are
  pinned by digest; Go module downloads are verified by `go.sum`. Labels carry
  the runner version, the PDM source commit, and the Engine/FreeCAD commits and
  FreeCAD version.
- **Image layout:** `Dockerfile.runner` (linux/amd64 only) builds a static
  runner and Engine binary, the AppImage FreeCAD runtime, and a dedicated
  `parametron-job` user (UID/GID 10002, not `nobody`). `/data` is the root-only
  runner state volume (`PARAMETRON_RUNNER_DATA=/data`); `/work` is the
  ephemeral workspace directory outside `/data`. Jobs run as `parametron-job`
  through `--job-user`; one job at a time. The image exposes no ports, has no
  `EXPOSE`, does not mount the Docker socket, and its healthcheck is the local
  process check `kill -0 1`. Licence texts are under
  `/usr/share/licenses/parametron-runner/`.
- **Command capability stays environment-driven:** `PARAMETRON_ALLOW_COMMANDS=true`
  advertises `shell` in runner `capabilities`; without it a join-mode runner
  advertises only `engine`. The old/new container update command only needs the
  same volume and the same `PARAMETRON_ALLOW_COMMANDS` value (Studio derives it
  from the reported capabilities); no join key or server address is needed
  because `state.json` in the volume holds the runner identity and server.
- **Shutdown and cleanup failure:** `docker stop` sends SIGTERM; the runner
  exits promptly without writing a terminal job completion, so the server's
  stale/offline recovery returns an interrupted job to waiting (or another
  runner) under `stale_job_policy`. When a job's process cleanup fails
  (`job_process_cleanup_failed`) in join mode with a job user, the runner
  reports that failed job, takes no other job, and exits nonzero; the
  container's `--restart unless-stopped` policy starts it again and the old
  container's processes disappear with it.
- **Publishing:** the `Docker images` workflow builds and tests the server and
  runner images in one job. On a `v*` tag both images are built and all server
  and runner container tests pass before the login/push step publishes the two
  images with the same version; a build or test failure publishes neither.
  Pull requests build the runner image only when runner-image inputs change.
  No tag or image is published by this change itself.

## Consequences

- The runner image is large because it contains FreeCAD 1.1.4 (measured
  983,601,415 bytes / ~938 MiB in Docker image metadata; ~3.1 GiB extracted
  inside the container). It starts FreeCAD headless without network or display,
  and keeps `/data` readable only by root while jobs run as their own user.
- The runner image is built for linux/amd64 only. Compose-with-server, ARM,
  Windows containers, SolidWorks, and concurrent jobs remain out of scope.
