# Doco CD mapping

One documented mapping wires the packaged helper into [Doco CD](https://doco.cd)
for one TrueNAS app. Doco CD keeps Git polling and all scheduling; the mapping
only declares what to run and when. The mapping uses no SSH, no mounted
TrueNAS dataset, no Docker socket, and no Docker-in-Docker on the helper side:
the helper container talks only to the TrueNAS middleware API.

The mapping targets Doco CD v0.139.0 behavior. Field names below are the
upstream deployment-config and Compose contract, not a custom extension.

## Repository layout

Keep the mapping and the desired files in the app's GitOps repository:

```
myapp-gitops/
├── .doco-cd.yml              # Doco CD deployment configuration
├── compose.yaml              # the mapping Doco CD deploys (two one-shot services)
└── files/
    ├── desired-compose.yml   # the desired TrueNAS Compose file (source of truth)
    └── myapp.env             # optional additionally managed non-secret file
```

## Deployment configuration

`.doco-cd.yml`:

```yaml
---
name: myapp-reconciler
working_dir: .

# The mapping's services are one-shot reconcilers, not long-running workloads.
# force_recreate makes every admitted deployment re-run the reconcile service
# even when its own definition is unchanged, which is what a Git change to
# files/desired-compose.yml has to trigger.
force_recreate: true

# Nothing in this project is orphaned or pruned: both services are one-shot.
remove_orphans: false
prune_images: false

# Container-event reconciliation is the helper's job, not Doco CD's: a
# finished one-shot container is normal, and drift repair belongs to the
# reconcile passes.
reconciliation:
  enabled: false

# Scheduling-level maintenance freeze. Setting pause to true stops Doco CD
# from deploying or updating this project at all; it is Doco CD's own
# mechanism, not a helper input. The helper's separate -maintenance-pause
# flag covers a run that must happen but must not change anything.
pause: false

# Credentials are injected by the scheduler from the operator's secret
# provider at deploy time. Only the reference lives in Git.
external_secrets:
  TRUENAS_API_KEY: op://<vault>/<item>/credential
```

## Mapping Compose file

`compose.yaml` defines two one-shot services from the same image and arguments:

- `reconcile` runs whenever Doco CD admits a deployment, which happens on Git
  changes. `force_recreate: true` above guarantees it re-runs on every
  deployment even when the mapping itself is unchanged.
- `reconcile-periodic` runs on Doco CD's schedule through its built-in job
  scheduler, in `one_off` mode: each fire creates a fresh ephemeral container
  and removes it after completion. Scheduled jobs never run as a side effect
  of a deployment, so the two services cover the two triggers without
  interfering.

Image availability: the helper image is published to public GitHub Container
Registry as `ghcr.io/timothystewart6/truenas-app-reconciler` for
`linux/amd64` and `linux/arm64` (see [packaging](packaging.md) for the release
trigger, platforms, and version pinning). A fresh Doco CD runner following
this mapping pulls the published image from the registry, so no local build or
preload step is needed. Pin `<version>` to a release tag; by convention a
published tag is never re-published, and the release digest is the durable
identity when you need it.

```yaml
x-reconcile: &reconcile
  image: ghcr.io/timothystewart6/truenas-app-reconciler:<version>
  # The image is published to public GHCR, so the runner pulls it from the
  # registry. if_not_present additionally lets a runner with a preloaded copy
  # skip the pull and falls back to a registry pull only when it is absent.
  # Version tags are never re-published by convention, so pinning is safe
  # either way.
  pull_policy: if_not_present
  # Environment is the only credential channel; the secret value itself comes
  # from external_secrets above and never appears in Git.
  environment:
    TRUENAS_URL: https://truenas.example.internal
    TRUENAS_USERNAME: <app-api-account>
    TRUENAS_API_KEY: ${TRUENAS_API_KEY}
  volumes:
    # Desired files from the checkout, read-only.
    - ./files:/srv/files:ro
    # Runner-local cross-process exclusion, shared by every invocation of
    # this runner. flock(2) is host-local by design.
    - reconciler-locks:/run/locks
    # Where the delivery process publishes the external revision marker.
    - /srv/doco/markers/myapp:/run/revision:ro
  command:
    - -app
    - myapp
    - -path
    - /mnt/tank/apps/myapp/docker-compose.yml
    - -compose
    - /srv/files/desired-compose.yml
    - -managed-file
    - /mnt/tank/apps/myapp/myapp.env=/srv/files/myapp.env
    - -allowed-root
    - /mnt/tank
    - -lock-dir
    - /run/locks
    - -external-revision-marker
    - /run/revision/myapp

services:
  reconcile:
    <<: *reconcile

  reconcile-periodic:
    <<: *reconcile
    labels:
      cd.doco.job.enabled: "true"
      cd.doco.job.schedule: "@every 15m"
      cd.doco.job.execution_mode: "one_off"
      cd.doco.job.skip_running: "true"

volumes:
  reconciler-locks:
    name: myapp-reconciler-locks
```

Placeholder values (`<version>`, host, account, dataset paths, vault
reference, marker directory) are the operator's; keep real endpoints,
credentials, and private addresses out of the repository.

## Behavior the mapping produces

- **Git change:** a commit to any managed file is picked up by Doco CD's
  polling, the deployment is admitted, and the `reconcile` service runs one
  helper invocation that restores drift, creates or redeploys as needed,
  verifies, and exits. A nonzero exit fails the Doco CD job, which retries or
  notifies per your Doco CD settings; the durable pending claim makes the next
  invocation recover safely.
- **Periodic run:** every 15 minutes the scheduler starts a fresh
  `reconcile-periodic` container. When the target is converged this is a
  verified no-op that writes nothing. `skip_running` keeps a slow run from
  overlapping the next fire, and the shared lock directory excludes overlap
  with deployment-triggered runs on the same runner.
- **Image update:** change the image tag in `files/desired-compose.yml` and
  commit. The next helper run restores the file and redeploys the TrueNAS app
  natively; TrueNAS owns the container lifecycle.
- **Maintenance:** set `pause: true` in `.doco-cd.yml` to freeze this project
  entirely, or pass `-maintenance-pause` to a specific invocation to make a
  run that changes nothing and reports the pause.

## External revision delivery

Secret and external configuration values never travel through Git. The
operator's existing delivery mechanism moves the actual values to TrueNAS, and
after it has confirmed the new revision's values reached the target, it
publishes the revision by atomically replacing the marker file
(write-to-temp-then-rename) in the published marker directory with the opaque
non-secret revision string as its whole content. The helper reads that marker
through `-external-revision-marker`:

- A changed acknowledged revision redeploys the owned app on the next run,
  including a run with no Git change, so a secret-only rotation converges.
- Repeated runs with an unchanged marker are verified no-ops.
- An absent, empty, or unreadable marker is no signal and can never trigger an
  apply.

The marker never carries secret values or hashes of secret contents, and the
delivery process owns keeping that ordering. See the delivery protocol in the
[architecture](architecture.md) and the marker contract in the
[entrypoint](entrypoint.md).

## Deployment-time secret injection

App-level secret values can ride the same Doco CD pipeline without ever
living in Git. Declare the value as an `external_secrets` entry, forward it in
the launcher service's `environment`, and reference it from the app's desired
Compose file with Compose interpolation:

```yaml
# .doco-cd.yml
external_secrets:
  TRUENAS_API_KEY: op://<vault>/<item>/credential
  KOMETA_PLEX_TOKEN: op://<vault>/<item>/token
```

```yaml
# docker/truenas/compose.yaml (launcher)
services:
  reconcile:
    # ...
    environment:
      TRUENAS_URL: https://truenas.example
      TRUENAS_API_KEY: ${TRUENAS_API_KEY}
      KOMETA_PLEX_TOKEN: ${KOMETA_PLEX_TOKEN}
```

```yaml
# the app's desired Compose file in the desired tree
services:
  kometa:
    environment:
      PLEX_TOKEN: ${KOMETA_PLEX_TOKEN:?Kometa token missing}
```

Doco-CD v0.143.0 mechanics, source-verified:

- Pre-deploy resolves `external_secrets` from the provider and merges the
  values into the deployment environment before the deployment project hash is
  computed.
- The hash covers the interpolated launcher environment, so a provider-side
  rotation changes the hash and the deployment proceeds even with the same Git
  commit. The production launcher sets `force_recreate: true`, so the
  reconciler re-runs on every admitted deployment regardless.
- The resolved values reach the reconciler runtime as process environment
  variables, and the helper renders them into the stored Compose file with
  deploy-stable dollar escaping at invocation time (see the
  [entrypoint](entrypoint.md) contract).

A rotation with Git unchanged therefore converges through the ordinary change
path: new resolved value, changed rendered bytes, file re-write plus redeploy.
Repeated runs with the same values are verified zero-write no-ops.

Boundaries and requirements:

- Doco-CD delivers resolved values only into the containers it deploys
  (environment interpolation and compose secrets/configs). There is no
  host, dataset, or TrueNAS-middleware delivery, so app-level variables must
  be declared in the launcher service environment for Doco-CD to both detect
  value changes and forward them to the reconciler runtime.
- The helper interpolates from the reconciler's whole process environment, so
  any variable present at runtime is eligible for resolution, while only the
  variables a Compose file explicitly references are forwarded to the target.
  Treat that runtime environment as operator-trusted and do not place
  unrelated secrets in it that an app does not reference.
- The rendered file with resolved values persists in plaintext in the app
  dataset through the FULL_ADMIN transfer identity, and dataset permissions
  are the boundary. The apply-state sidecar keeps only the digest, and values
  are redacted from every outcome line.
- Reference a secret-bearing variable with `${VAR:?message}` so a missing value
  is a hard error naming the variable instead of silently blanking. A plain
  unset reference still resolves to empty with a warning, matching Compose, so
  the required form is the supported way to keep a secret from deploying unset,
  and moving a document onto it is additive rather than breaking. When the
  provider delivers no value the render fails: in single-app mode that is exit
  2 before any TrueNAS call, and in batch mode only that app is rejected, its
  last good file stays, and the run exits 1.
- The reconciler's own `TRUENAS_*` connection variables are reserved and may
  never be referenced from an app Compose file.

## Batch mapping (one reconciler per TrueNAS machine)

A machine with many apps keeps one app per standard Compose file in its own
directory, so Renovate or Dependabot still finds every image and there is no
second inventory to maintain. The directory name is the TrueNAS app name.

```
myapp-gitops/
├── docker/
│   └── .doco-cd.andromeda.yaml  # Doco CD deployment configuration
└── truenas/
    ├── compose.yaml             # the batch mapping Doco CD deploys
    └── apps/
        ├── peanut/compose.yaml  # one app, one standard Compose file
        └── plex/compose.yaml
```

Doco CD checks out one revision of the GitOps repo. Compose sends
`truenas/apps/` as the build context to the remote Docker builder, and
BuildKit adds the selected files to the published reconciler image with
`COPY --parents`. Doco CD runs that local image once; the process reads
`/desired`, talks to the TrueNAS API, writes one log stream, and exits. Keep
secrets and `.env` files out of the build context, inject credentials at
runtime, and let the runner write no local files. This mapping targets Doco
CD v0.143.0 behavior (remote build support); the single-app mapping above
targets v0.139.0.

```yaml
# truenas/compose.yaml
services:
  reconciler:
    build:
      context: ./apps
      dockerfile_inline: |
        # syntax=docker/dockerfile:1.20
        FROM ghcr.io/timothystewart6/truenas-app-reconciler:<batch-version>
        COPY --parents ./*/compose.yaml /desired/
    command: ["-apps-dir=/desired", "-destination-root=/mnt/apps"]
    restart: "no"
    user: "65532:65532"
    read_only: true
    cap_drop: [ALL]
    security_opt: ["no-new-privileges:true"]
    labels:
      cd.doco.deployment.one_shot: "true"
    environment:
      TRUENAS_URL: ${TRUENAS_URL}
      TRUENAS_USERNAME: ${TRUENAS_USERNAME}
      # App identity: APPS_READ, APPS_WRITE, and DOCKER_READ. The batch
      # inventory guard calls docker.status on this identity before any
      # inventory read, so a key without DOCKER_READ aborts the batch.
      TRUENAS_API_KEY: ${TRUENAS_API_KEY}
      TRUENAS_TRANSFER_USERNAME: ${TRUENAS_TRANSFER_USERNAME}
      TRUENAS_TRANSFER_API_KEY: ${TRUENAS_TRANSFER_API_KEY}
```

One poll entry triggers both changes and drift:

```yaml
# One entry in Doco-CD's poll configuration
- url: https://gitlab.example.com/team/home-ops.git
  reference: main
  target: andromeda
  interval: 15m
```

```yaml
# docker/.doco-cd.andromeda.yaml with DEPLOY_CONFIG_BASE_DIR=docker
name: truenas-andromeda-reconciler
context: remote-runner
working_dir: truenas
compose_files: [compose.yaml]
auto_discovery: false
force_recreate: true
prune_images: true
reconciliation: false
timeout: 20m
environment:
  TRUENAS_URL: https://nas.example.com
  TRUENAS_USERNAME: apps
  TRUENAS_TRANSFER_USERNAME: transfer
external_secrets:
  TRUENAS_API_KEY: op://Example/apps/credential
  TRUENAS_TRANSFER_API_KEY: op://Example/transfer/credential
```

Behavior and limits:

- A merge takes effect on the next poll. An unchanged poll still checks drift.
  `force_recreate` applies to the launcher; omit `cd.doco.job.*` labels
  because scheduled services stay idle at deployment.
- Doco CD waits for the one-shot exit code. Its stack lock covers normal runs
  in one controller. Keep one deployment and one writer per machine, don't
  overlap with legacy writers, and treat a timeout as an unknown outcome: the
  durable pending claim makes the next invocation recover safely.
- Use stock Doco CD and the existing builder. No Git client, archive
  download, Git credentials, Docker socket, SSH, shared mounts, new pipeline,
  or derived image push. Doco CD can prune replaced images after success; the
  current image and exited container can remain. Never delete `/desired` on
  exit or run a host-wide prune. BuildKit handles cache separately.
- Leave `DOCKER_HOST` unset and use a named context. If the Docker config is
  read-only, give Doco CD writable Buildx state such as
  `BUILDX_CONFIG=/tmp/buildx`. Keep credentials read-only.
- Use a candidate image tag for tests and pin the release digest for
  deployment. Published tags are never re-published by convention.

Rollback to single-app mode is a deployment-definition change: the same image
accepts `-app`/`-path`/`-compose`, so replace the batch service with one
declared app following the mapping above, with one active writer and no
scheduled overlap.
