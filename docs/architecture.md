# Architecture

## Responsibilities

The intended design is a small Go executable in a one-shot container. Each invocation handles one explicit application mapping. It compares declared state with actual state, reconciles qualified differences, verifies the outcome, and exits.

| Component | Owns |
| --- | --- |
| Git | Desired Compose file, explicitly managed non-secret configuration, and secret references |
| Dependabot | Proposed dependency and image updates in Git |
| Doco CD | Deploying the helper on Git changes and at a configured interval |
| Reconciler | Comparing desired and actual state, applying scoped changes, and reporting verified convergence |
| TrueNAS middleware | File operations through supported transfer endpoints, custom app registration, redeploy jobs, and managed container lifecycle |
| External secret mechanism | Delivering and securing actual secret values on TrueNAS |

The helper does not need SSH, a Docker socket, Docker-in-Docker, a mounted TrueNAS dataset, Git credentials, or its own scheduler.

## Logical boundaries

- The runtime entry point loads explicit configuration and injected credentials, validates inputs, and honors maintenance pause.
- The reconciliation workflow makes decisions using the desired files, observed state, and apply revision. It must not depend on middleware transport or container runtime internals.
- The TrueNAS client owns authentication, versioned JSON-RPC over WebSocket, supported HTTPS file transfer, app queries and mutations, job handling, and error classification.
- A state mechanism must retain enough non-secret applied revision and pending-operation information to recover from an interrupted or uncertain apply and prevent overlapping mutations against the same target. The mechanism and storage location must be validated during implementation.
- Logging and exit status report outcomes without exposing sensitive configuration.

Exact package names, method payloads, privileges, and drift signals belong in implementation and verified API contract documentation. Do not turn unverified design assumptions into supported behavior.

## Safety boundary

Only the explicitly mapped app and positively identified managed files are eligible for reconciliation. Paths must be confined to the approved destination and safe against traversal, symlinks, or other aliasing. Refuse uncertain ownership, conflicting registration, unsafe or unsupported operations, and targets outside the mapping.

An already-converged app must not be redeployed because the helper ran. A missing app is not authority to delete or recreate unrelated resources. App data and external secrets must not be automatically deleted or overwritten. Follow the [reconciliation contract](idempotency.md) for failure and retry behavior.
