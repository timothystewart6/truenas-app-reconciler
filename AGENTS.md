# Repository instructions

- Keep the helper one-shot. Git owns desired configuration, Doco CD schedules runs, and TrueNAS middleware manages apps. No SSH, Docker socket, Docker-in-Docker, mounted TrueNAS dataset, or Git polling.
- Read [architecture.md](docs/architecture.md) before changing reconciliation behavior and [contract.md](docs/contract.md) before changing API calls. Validate current code and version-matched API behavior rather than assuming the planned design is implemented.
- Reconcile only explicitly owned apps and paths. Never prune apps, delete application data, bypass TLS verification, or treat an uncertain query or job as success.
- Add focused tests for new behavior and fixes, preserve existing coverage, and pass `./scripts/ci.sh` locally before opening or updating a PR. Follow [CONTRIBUTING.md](CONTRIBUTING.md) for test requirements and disposable test ownership. Use synthetic data by default. Live tests require explicit authorization for the target and resources.
- Don't expose credentials, secret values, private endpoints, or operator data. Preserve configuration and API compatibility, and update affected docs and tests with behavior changes.
