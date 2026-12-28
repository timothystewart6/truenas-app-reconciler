# Architecture

Git defines the desired Compose file and explicitly managed non-secret configuration. Doco CD runs the helper on Git changes and periodically. The helper reconciles one app through the supported TrueNAS middleware API, verifies the result, and exits. TrueNAS owns app and container lifecycle.

The API client is implemented in `internal/truenas`. See the [API contract](contract.md) for verified endpoints, permissions, and limitations. The following describes the intended reconciliation behavior.

## Reconciliation

- Validate the specific TrueNAS target, app name, destination paths, and ownership before writing. Reject unsafe paths, ambiguous existing apps or files, and unsupported operations. File transfer requires `FULL_ADMIN`, so the helper must enforce its own scope. A failed read or `ErrNotFound` alone doesn't prove that a path is absent or safe to overwrite.
- Compare the desired files, app registration, and qualified runtime state. Distinguish intentionally stopped apps, one-shot services, and transient startup from actual drift.
- Restore missing or modified managed files, create a missing app, or redeploy only when needed. Wait for native jobs and verify applied configuration and applicable runtime state. A converged app should be a no-op.
- Prevent overlapping mutations of the same target. Track enough non-secret state to recover from interrupted or uncertain applies. Resolve pending jobs before repeating mutations, and record a revision as applied only after verification.
- Honor a maintenance pause before new mutations. Report useful outcomes to stdout/stderr and return nonzero on failure. Never prune apps, delete data, or change unmanaged resources to recover.

## Secrets

Git contains references, not secret values. An external secret provider delivers secrets to TrueNAS. Inject helper credentials at runtime, verify TLS, and use the narrowest available app permissions with a separate transfer identity where possible.

For external configuration or secret changes without a Git change, use a non-secret revision signal and confirm delivery before redeploying. Don't overwrite externally managed secret files or infer a rotation from a periodic invocation. Never log or persist secret values or raw secret hashes.

## Qualification

Before claiming support, verify safe no-op runs, file and registration drift, partial runtime drift, failed or interrupted jobs, concurrency, maintenance pause, and secret-only changes on an authorized disposable app. Confirm that unmanaged apps and data remain untouched. Keep actual operating instructions with the runnable helper when it exists.
