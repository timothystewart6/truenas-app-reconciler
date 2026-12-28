# TrueNAS App Reconciler roadmap

## Vision

Make Git-managed TrueNAS custom Compose apps converge on their declared configuration without bypassing TrueNAS app management or touching unrelated applications.

## Initial release

- Qualify the TrueNAS SCALE 25.10 API client, including authentication, TLS, file transfer, app queries, job completion, and required permissions ([#7](https://github.com/timothystewart6/truenas-app-reconciler/issues/7)).
- Reconcile an explicit Compose file and custom app registration. Restore missing or changed files, create missing apps, and redeploy safely without pruning ([#8](https://github.com/timothystewart6/truenas-app-reconciler/issues/8)).
- Detect and repair qualified runtime drift, including partial multi-container drift, while leaving converged apps alone ([#9](https://github.com/timothystewart6/truenas-app-reconciler/issues/9)).
- Package a minimal non-root one-shot container and qualify periodic and change-triggered Doco CD deployments against a disposable app ([#10](https://github.com/timothystewart6/truenas-app-reconciler/issues/10)).
- Reconcile explicitly owned non-secret configuration and react to an externally supplied non-secret revision signal for configuration and secret changes. Leave actual secret delivery to the existing provider ([#11](https://github.com/timothystewart6/truenas-app-reconciler/issues/11)).

The initial release should demonstrate safe recovery from interruption, no-op convergence, maintenance pause, preservation of application data, and useful failure reporting. Document the qualified versions, limitations, and operating procedure before claiming support.

## Outside the initial scope

- General TrueNAS administration, app pruning, dataset management, and automated data deletion.
- Running Docker or Docker Compose directly on TrueNAS, managing unrelated apps, or replacing TrueNAS app lifecycle management.
- Git polling, scheduling, and implementing a separate secret manager or transport.

The roadmap describes planned outcomes. The [README](README.md) and verified implementation establish current capabilities.
