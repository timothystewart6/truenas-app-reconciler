# TrueNAS App Reconciler

A lightweight Go tool for reconciling Git-managed Docker Compose applications on TrueNAS.

## Why

TrueNAS custom apps can reference a Compose file stored on a user-managed dataset. We want to manage those files in Git, automate image updates with Dependabot, and deploy through Doco CD without bypassing TrueNAS app management.

A successful deployment isn't enough. If a Compose file, application registration, or managed container drifts from the declared state, it should be restored even when Git hasn't changed.

## How it works

Doco CD runs a small container on Git changes and periodically. Each invocation receives one desired Compose file and an explicit TrueNAS app and destination mapping. The reconciler compares actual and desired state, uses the native TrueNAS API to repair drift, waits for jobs to finish, and exits. A converged app is left alone.

Git owns desired configuration, Doco CD owns scheduling and deployment of the helper, and TrueNAS owns the application and container lifecycle. The helper doesn't need SSH, a mounted TrueNAS dataset, a Docker socket, or Docker-in-Docker.

## Initial scope

- Target TrueNAS SCALE 25.10 using the versioned JSON-RPC WebSocket API and supported file transfer endpoints.
- Restore missing or modified Compose files, create missing apps, and redeploy changed or drifted workloads.
- Make retries safe, verify job completion, avoid overlapping mutations, and report failures accurately.
- Ship a minimal non-root container with TLS verification, injected credentials, and a maintenance pause option.
- Never automatically delete apps or data, or modify unmanaged resources.

Validate API behavior, privileges, included-file redeployment, and runtime drift detection on a disposable app before claiming support.

## Documentation and development

- [Documentation](docs/README.md) covers the intended architecture, reconciliation behavior, development, and operations.
- [Roadmap](ROADMAP.md) describes the initial release scope and planned work.
- [Contributing](CONTRIBUTING.md) and [repository instructions](AGENTS.md) cover development and review.
- [Security policy](SECURITY.md) explains how to report vulnerabilities privately.

The project is in early development. These documents describe intended behavior, not a supported production deployment.
