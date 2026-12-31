# ADR 0063: Runner Exit After Name-Not-Found Timeout in the Image

- Status: Accepted
- Date: 2026-12-31

## Context

Docker copies `/etc/resolv.conf` into a container only when the container
starts. A runner container started after a computer restart, before a VPN such
as Tailscale has installed its DNS settings, can keep a stale resolver forever.
The server name then never resolves, the runner stays offline, jobs stay
queued, and the container healthcheck still sees a live process. The same can
happen when the DNS server changes while a runner is running.

## Decision

- **Opt-in runner flag:** `--exit-on-name-not-found` turns on a name-not-found
  exit timeout. It is off by default outside the image; the Docker runner
  entrypoint (`docker/runner-entrypoint.sh`) always passes it, and the command
  shown by Studio is unchanged (it already uses `--restart unless-stopped`).
- **Only name-not-found (`net.DNSError`) counts.** Each request host (the PDM
  server and, in S3 mode, the file storage origin) is tracked independently by
  an HTTP transport observer. When a host reports a "name not found" error
  continuously for two minutes with no successful request to that host, the
  runner logs `Cannot find <host>: this computer does not know that name.` and
  then `Runner will start again to read the DNS settings.`, cancels its worker
  loop, and returns an error so the process exits nonzero and Docker's restart
  policy starts it again with fresh DNS settings.
- **Other failures keep retrying.** Refused connections, closed ports, server
  errors, timeouts, and certificate failures do not start or sustain the timer.
  A successful resolution/request to the host clears its timer, and a different
  host's success never clears a still-failing host.
- **Never while a job is running.** Starting a job pauses and clears the
  timers; name-not-found observations during a job are ignored. After the job
  finishes, a continuous name-not-found streak must start fresh and last the
  full two minutes before the runner exits.
- **Identity and state are unchanged.** No state files, join key handling, or
  runner protocol contracts change; a restarted container keeps its `/data`
  volume and `state.json` (or pending join token before the first connection),
  so it is the same runner id.

## Consequences

- A runner container whose server or storage name was not known yet exits after
  two minutes and Docker restarts it with the current DNS settings; once the
  name resolves it connects again under the same runner id.
- Outside the Docker image the flag is off by default, so a process manager is
  not required to restart the runner.
- `docs/development/docker.md` documents the behavior for the runner image.
