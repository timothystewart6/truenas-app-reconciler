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
