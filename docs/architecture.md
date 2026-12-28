# Architecture

Git defines the desired Compose file and explicitly managed non-secret configuration. Doco CD runs the helper on Git changes and periodically. The helper reconciles one app through the supported TrueNAS middleware API, verifies the result, and exits. TrueNAS owns app and container lifecycle.

The API client is implemented in `internal/truenas`. See the [API contract](contract.md) for verified endpoints, permissions, and limitations. The following describes the intended reconciliation behavior.

## Reconciliation

- Validate the specific TrueNAS target, app name, destination paths, and ownership before writing. Reject unsafe paths, ambiguous existing apps or files, and unsupported operations. File transfer requires `FULL_ADMIN`, so the helper must enforce its own scope. A failed read or `ErrNotFound` alone doesn't prove that a path is absent or safe to overwrite.
- Compare the desired files, app registration, and qualified runtime state. Distinguish intentionally stopped apps, one-shot services, and transient startup from actual drift.
- Restore missing or modified managed files, create a missing app, or redeploy only when needed. Wait for native jobs and verify applied configuration and applicable runtime state. A converged app should be a no-op.
- Prevent overlapping mutations of the same target. Track enough non-secret state to recover from interrupted or uncertain applies. Resolve pending jobs before repeating mutations, and record a revision as applied only after verification.
- Honor a maintenance pause before new mutations. Report useful outcomes to stdout/stderr and return nonzero on failure. Never prune apps, delete data, or change unmanaged resources to recover.

### Core implementation

The one-shot reconcile core is implemented in `internal/reconcile`. It takes one explicit target (app name and absolute destination path) plus one read-only desired Compose file, and it never mutates the desired bytes. It validates the app name against the middleware rules and the path as absolute, canonical, and, when a root is configured, under that root, before issuing any API call. A per-target lock serializes reconciles of the same target so overlapping mutations cannot interleave, while distinct targets run independently.

Each pass reads the actual file and app state first. It restores a missing or changed destination file, creates a missing custom app with the external include, and redeploys only when the file changed and the app is not intentionally stopped. An app that exists but does not already reference the destination path is refused rather than taken over. Every mutation is followed by a native job wait, the file write is verified by read-back, and the registration is verified after create. A transitional app state left by an interrupted run is settled before the reconciler decides, and an unsettled state is refused rather than stacked on. A converged target is a no-op.

The core is stateless across invocations: Doco CD schedules the helper and TrueNAS owns durable state, so every run converges from what the middleware reports. Two known limits follow from that and are left to later work: a redeploy that fails after the file is already converged is not retried on the next pass without a durable revision marker or runtime comparison, and runtime drift repair and the maintenance pause are separate concerns.

## Secrets

Git contains references, not secret values. An external secret provider delivers secrets to TrueNAS. Inject helper credentials at runtime, verify TLS, and use the narrowest available app permissions with a separate transfer identity where possible.

For external configuration or secret changes without a Git change, use a non-secret revision signal and confirm delivery before redeploying. Don't overwrite externally managed secret files or infer a rotation from a periodic invocation. Never log or persist secret values or raw secret hashes.

## Qualification

Before claiming support, verify safe no-op runs, file and registration drift, partial runtime drift, failed or interrupted jobs, concurrency, maintenance pause, and secret-only changes on an authorized disposable app. Confirm that unmanaged apps and data remain untouched. Keep actual operating instructions with the runnable helper when it exists.
