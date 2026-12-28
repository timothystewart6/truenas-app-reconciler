// Package reconcile implements the one-shot Compose reconciliation the
// TrueNAS app reconciler performs. A single invocation is given one explicit
// app name, one absolute destination dataset path, and one read-only desired
// Compose file. It compares the desired file and app registration against the
// actual state reported by the TrueNAS middleware API, repairs drift through
// supported API calls, waits for each native job to finish, and verifies the
// applied result before reporting success.
//
// The reconciler only ever restores the managed destination file, creates a
// missing custom app with an external Compose include, and redeploys an owned
// app after a file change. It never deletes apps or data, never starts an
// intentionally stopped app, and never takes over an app whose Compose include
// does not already reference the declared destination path. Ownership is a
// bounded check of the top-level include of the stored Compose document that
// app.config returns verbatim, so a path appearing only elsewhere in the
// document cannot cause a false-positive takeover. Reconciles that share an
// app name or a destination path are serialized within a process. Cross-process
// exclusion is an explicit caller precondition: a caller that can run more than
// one process for the same target must serialize every shared app name and
// destination path itself, because the middleware exposes no atomic
// cross-process lock primitive and no scheduling system is assumed to provide
// that serialization.
//
// Across invocations the reconciler keeps a small durable apply-state record in
// a sidecar file next to the destination. Each apply pass claims the revision
// as pending before its first mutation and records it as applied only after
// every job has completed and the result verified, so a failed or interrupted
// redeploy is retried by a later pass even when the file bytes already
// converged, while a fully applied target stays a no-op. The record holds only
// a revision digest and a pending flag, never file content or secrets. The
// ".reconciler-state" suffix is reserved and validated: a destination path may
// never end in it, so one target's destination can never alias another target's
// apply-state sidecar. See docs/architecture.md and docs/contract.md for the
// wider design.
package reconcile
