# Container packaging

The one-shot executable ships as a minimal container: a multi-stage build
produces one static Go binary, and the final image is `scratch` plus CA
certificates. It runs as the unprivileged numeric user `65532:65532`, has no
shell, no package manager, and no entrypoint beyond the binary itself.

## Build

Build from the repository root with the Docker CLI or any BuildKit-compatible
builder:

```sh
docker build -t truenas-app-reconciler:<version> .
```

Pin `<version>` to the revision you deploy (for example a release tag or the
commit SHA) and reference that exact tag or digest in your deployment; the
image is not published to a registry by this repository. The build stage uses
`golang:1.26.12`, matching the `go` directive, and compiles with
`CGO_ENABLED=0 -trimpath`, so the binary has no libc dependency.

## Runtime contract

The container runs exactly the [invocation contract](entrypoint.md): one
reconcile of one explicitly declared app, then exit. Nothing about credentials
changes: they are injected at runtime through the environment and never
accepted as flags.

| Input | How it reaches the container |
| --- | --- |
| `-app`, `-path`, `-compose`, `-managed-file`, `-allowed-root`, `-lock-dir`, `-external-revision-marker`, `-settle-timeout`, `-maintenance-pause` | Container `command` (or the image `ENTRYPOINT` arguments) in your deployment definition. |
| `TRUENAS_URL`, `TRUENAS_USERNAME`, `TRUENAS_API_KEY`, optional transfer identity, optional pinned API version | Container environment, injected by the scheduler from your secret provider. |
| Desired Compose file and managed file sources | Read-only bind mount or copied files at the paths you pass to `-compose` and `-managed-file`. |
| Cross-process lock directory (`-lock-dir`) | A writeable directory shared by every invocation of one runner, for example a named volume or host directory mounted into each invocation. `flock(2)` is host-local. The image ships `/run/locks` owned by the non-root user, so a fresh named volume mounted there works without extra setup; for a host directory mount, make it writeable by that user. |
| External revision marker (`-external-revision-marker`) | A read-only mount of the directory where your delivery process publishes the atomic marker. The helper only reads it. |

Exit codes are unchanged: 0 converged (or a reported maintenance pause),
1 failed or cancelled reconcile, 2 invalid invocation before any TrueNAS call.

## What the container never does

- No SSH, no Docker socket, no Docker-in-Docker, and no mounted TrueNAS
  dataset. All TrueNAS interaction is the versioned middleware API over TLS
  with verification always on; there is no option to disable it.
- No secret values in flags, images, logs, or state. Credential values are
  redacted from error output, and the only external data kept in apply state
  is the non-secret revision digest and the delivered revision identifier.
- No standing service behavior: the process is one-shot by contract, so a
  scheduler that restarts it (for example `restart: on-failure`) re-runs a
  reconcile rather than keeping a daemon.

## Scheduling

The [Doco CD mapping](dococd.md) is the documented scheduler: it runs the
container on Git changes and periodically through Doco CD's own deployment and
scheduled-job mechanisms, with Git polling and scheduling staying in Doco CD.
