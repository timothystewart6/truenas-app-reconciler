# Reconciliation contract

This is the intended contract for the one-shot helper. Verify each signal and mutation against the supported TrueNAS version before relying on it.

## Desired and observed state

Desired state consists of one explicit TrueNAS target, an app name, an approved destination, a read-only Compose source, any explicitly managed non-secret configuration, and any externally supplied non-secret revision signal.

Observe the destination files, exact application registration and include reference, relevant managed runtime state, and prior or pending apply revision. Distinguish a confirmed absence from a failed or incomplete query. An uncertain observation is not permission to create, replace, or redeploy.

## Decide and apply

| Condition | Intended outcome |
| --- | --- |
| Paused | No mutation |
| App and managed files match, runtime is converged, and no apply is pending | No mutation |
| Managed file is missing or differs | Restore only that file and request the necessary native apply |
| Explicitly mapped custom app is absent | Create it through TrueNAS after proving target and path ownership |
| A qualified runtime or configuration drift is observed | Request the necessary native redeploy |
| An external non-secret revision changes and delivery is confirmed | Redeploy and verify before recording the new revision |
| State or ownership is ambiguous, a query fails, or a required operation is unsupported | Stop and report failure without speculative mutation |

Confirm how TrueNAS rereads external includes, how managed files can be safely replaced, and how to determine expected runtime state. Missing replicas, intentionally stopped apps, profiles, one-shot services, health status, and transient startup do not necessarily have the same meaning.

## Retry, concurrency, and verification

Serialize conflicting operations on the same target across overlapping invocations. Recheck relevant actual state under that protection. Use bounded requests and waits. Track pending changes before reporting an apply as successful so a lost response, interrupted job wait, or partial apply cannot be mistaken for a completed deployment.

After a mutation, observe the TrueNAS job result and verify the resulting app, configuration, and applicable runtime state. If a job may still be running or its outcome is uncertain, re-observe and resolve that uncertainty before another conflicting mutation. A changed file alone is not proof that TrueNAS consumed it.

Only record an applied revision after the required verification succeeds. A retry should continue toward the same desired state without unnecessary redeployment. Return nonzero for failure and never automatically prune apps or data to recover.

Relevant qualification should cover a converged repeat, missing and modified files, missing registration, partial runtime drift, overlap, interrupted apply, failed jobs, ownership conflicts, pause, and a secret-only revision change. Preserve existing data and leave unrelated resources untouched in every case.
