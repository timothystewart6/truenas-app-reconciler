# Container packaging

The one-shot executable ships as a minimal container: a multi-stage build
produces one static Go binary, and the final image is `scratch` plus CA
certificates. It runs as the unprivileged numeric user `65532:65532`, has no
shell, no package manager, and no entrypoint beyond the binary itself.

## Published image

Release builds are published to GitHub Container Registry as
`ghcr.io/timothystewart6/truenas-app-reconciler`, a public multi-platform
image for `linux/amd64` and `linux/arm64`. Every release is one multi-platform
manifest tagged with two semantic versions (`X.Y.Z` and `vX.Y.Z`). A
`latest` alias exists, frozen at `v0.1.0` and never updated by future
releases; do not use it as a deployment reference. Release convention is
that a version tag is never re-published after the fact, but that is a
convention rather than an enforced protection: the digest is the durable
identity of what was built.

A release is cut by pushing a semantic version tag that matches
`v[major].[minor].[patch]` (for example `v0.1.0`). The Release workflow
builds both platforms, pushes the version tags, and then pulls the published
artifact on a clean runner and runs the offline smoke test: manifest
platforms, non-root runtime user, static binary, CA certificates, the
writable non-root lock directory, and anonymous readability of the published
package. The workflow log records the exact revision,
tag, digest, and architectures.

Pull a pinned release:

```sh
docker pull ghcr.io/timothystewart6/truenas-app-reconciler:v0.1.0
```

Pin deployments by the release digest for the strongest guarantee, because
the digest identifies the exact multi-platform manifest that was built:

```sh
docker pull ghcr.io/timothystewart6/truenas-app-reconciler@sha256:<digest>
```

The registry credentials are the workflow's own `GITHUB_TOKEN` with
`packages: write` on the Release job only; nothing is baked into the image,
passed as a build argument, or written to the repository.

## Build

The image can also be built locally from the repository root with the Docker
CLI or any BuildKit-compatible builder:

```sh
docker build -t truenas-app-reconciler:<version> .
```

Pin `<version>` to the revision you deploy (for example a release tag or the
commit SHA) and reference that exact tag or digest in your deployment. The
build stage uses `golang:1.26.12`, matching the `go` directive, and compiles
with `CGO_ENABLED=0 -trimpath`, so the binary has no libc dependency.

## Runtime contract

The container runs exactly the [invocation contract](entrypoint.md): one
reconcile of one explicitly declared app, or in batch mode one reconcile of
every app discovered under `-apps-dir` for one machine, then exit. Nothing
about credentials changes: they are injected at runtime through the
environment and never accepted as flags. Desired Compose files may reference
environment variables, which the helper resolves at invocation time and
renders in deploy-stable form before comparing, storing, and digesting.

| Input | How it reaches the container |
| --- | --- |
| `-app`, `-path`, `-compose`, `-managed-file`, `-allowed-root`, `-apps-dir`, `-destination-root`, `-lock-dir`, `-external-revision-marker`, `-settle-timeout`, `-maintenance-pause` | Container `command` (or the image `ENTRYPOINT` arguments) in your deployment definition. |
| `TRUENAS_URL`, `TRUENAS_USERNAME`, `TRUENAS_API_KEY`, optional transfer identity, optional pinned API version | Container environment, injected by the scheduler from your secret provider. |
| Deployment-time app variables (for example an app secret token) | Container environment, injected by the scheduler from your secret provider (the documented Doco CD mapping forwards `external_secrets` through the launcher environment, see [dococd.md](dococd.md)). The helper resolves them into the desired Compose file at invocation time and stores the rendered form; dataset permissions are the boundary protecting the stored values. |
| Desired Compose file(s) and managed file sources | Read-only bind mount or copied files at the paths you pass to `-compose`, `-managed-file`, or `-apps-dir` (in batch mode the desired tree usually arrives baked into the image by the Doco CD remote build, see [dococd.md](dococd.md)). |
| Cross-process lock directory (`-lock-dir`) | A writeable directory shared by every invocation of one runner, for example a named volume or host directory mounted into each invocation. `flock(2)` is host-local. The image ships `/run/locks` owned by the non-root user, so a fresh named volume mounted there works without extra setup; for a host directory mount, make it writeable by that user. |
| External revision marker (`-external-revision-marker`) | A read-only mount of the directory where your delivery process publishes the atomic marker. The helper only reads it. |

Exit codes are unchanged: 0 converged (or a reported maintenance pause),
1 failed or cancelled reconcile, 2 invalid invocation before any TrueNAS call.

## What the container never does

- No SSH, no Docker socket, no Docker-in-Docker, and no mounted TrueNAS
  dataset. All TrueNAS interaction is the versioned middleware API over TLS
  with verification always on; there is no option to disable it.
- No secret values in flags, images, or logs. Credential and resolved
  deployment-time variable values are redacted from error output, and the only
  external data kept in apply state is the non-secret revision digest and the
  delivered revision identifier. Deployment-time injection does persist the
  rendered Compose file with resolved values in the app dataset, where dataset
  permissions are the boundary (see the [entrypoint](entrypoint.md) doc).
- No standing service behavior: the process is one-shot by contract, so a
  scheduler that restarts it (for example `restart: on-failure`) re-runs a
  reconcile rather than keeping a daemon.

## Scheduling

The [Doco CD mapping](dococd.md) is the documented scheduler: it runs the
container on Git changes and periodically through Doco CD's own deployment and
scheduled-job mechanisms, with Git polling and scheduling staying in Doco CD.
