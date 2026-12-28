# Repository instructions

TrueNAS App Reconciler is a lightweight Go helper for Git-managed TrueNAS SCALE custom Compose apps.

## Safety and architecture

- Git owns desired configuration, Doco CD owns scheduling, and TrueNAS owns the app and container lifecycle. Keep the helper one-shot and use supported, versioned TrueNAS middleware APIs. Do not add SSH, direct Docker access, a mounted TrueNAS dataset, Docker-in-Docker, Git polling, or a separate scheduler.
- Reconcile only the explicit app and allowed destination paths. Validate identity, ownership, and paths before writing. Never prune apps, delete application data, modify unmanaged files, or infer permission from an app name, path, or failed lookup.
- Preserve TLS verification, injected credentials, bounded waits, job completion checks, maintenance pause, per-target concurrency protection, and safe retries. A failed or uncertain operation is not convergence. Never skip verification or weaken safety checks to make a test pass.
- Keep real credentials, private infrastructure details, secret values, and raw secret hashes out of Git, logs, and reconciliation state. Do not take over external secret delivery or overwrite externally managed secret files.
- Offline synthetic fixtures are the default. Within authorized work, contributors may create, mutate, fault-test, and remove their own positively identified disposable fixtures and exclusively owned test apps on an explicitly authorized test target. This does not authorize production access, shared app changes, real data or credentials in fixtures, or cleanup of unidentified resources. Follow the [development guide](docs/development.md#test-environment-ownership).

## Development and validation

- Read the [documentation index](docs/README.md) and relevant guides. The [architecture](docs/architecture.md) and [reconciliation contract](docs/idempotency.md) describe intended boundaries; verify actual behavior against code, tests, and version-matched API evidence.
- Follow [CONTRIBUTING.md](CONTRIBUTING.md) for branches, naming, and review, and [SECURITY.md](SECURITY.md) for private vulnerability reporting. Keep docs, examples, and configuration references consistent with the change.
- Once the Go module exists, run the applicable offline checks in the [development guide](docs/development.md#offline-checks). Qualify middleware changes against an authorized disposable app when fixtures cannot prove the contract. Documentation-only changes need content, link, and metadata checks, not a live deployment.
- Keep review proportionate. For changes that can mutate TrueNAS state, seek independent review of ownership, failure behavior, and recovery, and verify the final revision. This file grants no production, publication, or merge authority.
