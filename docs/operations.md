# Operations

These are operating requirements for the planned helper. There is not yet a released container or documented command-line or environment-variable contract. Use only the interfaces and TrueNAS versions verified by the implementation.

## Deployment model

Use one helper invocation per explicit app mapping. Doco CD provides the desired Compose file and runs the helper on changes and periodically. The helper uses supported TrueNAS SCALE middleware and file transfer APIs to reconcile the managed app. Do not mount a TrueNAS dataset or Docker socket, and do not grant privileged container access to work around the API.

The deployment configuration must identify the TrueNAS API endpoint, credentials, app name, desired source file, approved destination, any owned non-secret configuration, and maintenance pause. Use a minimal non-root image with CA certificates and TLS verification. Use the least-privileged credentials supported by the verified API, documenting when an endpoint needs elevated privileges.

Do not treat a periodic invocation as a reason to redeploy. Keep app data outside the helper's write scope. Verify representative behavior on a disposable app before enabling a live deployment.

## Configuration and secrets

Git stores desired configuration and secret references, not actual secret values. A secret injected into the helper by Doco CD does not automatically exist on TrueNAS. The operator's existing secret mechanism delivers it to the correct location.

The reconciler should not overwrite externally managed secret files or implement secret transport. An explicitly supplied non-secret revision signal and evidence of delivery are required to apply external changes without a Git change. A repeated invocation with the same verified revision should be a no-op. Do not persist raw secret hashes or values or include them in logs.

## Maintenance and failure

Pause reconciliation before intentional manual maintenance affecting the managed app. Confirm an already-running operation has finished or is otherwise safely resolved. A pause must prevent new mutations, not imply that an existing TrueNAS job was cancelled.

If an apply fails or its outcome is unknown, inspect scoped and sanitized logs and TrueNAS job state. Do not immediately redeploy or delete resources to force convergence. Resolve errors and ownership conflicts before resuming. If there was an unintended mutation, leave reconciliation paused, preserve relevant evidence, and use the operator's established recovery and backup procedures.

The helper must verify successful jobs and relevant final state, report useful outcomes on stdout/stderr, and exit nonzero on failure. See [reconciliation and retry behavior](idempotency.md) and [evidence hygiene](evidence-hygiene.md).
