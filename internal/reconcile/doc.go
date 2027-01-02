// Package reconcile implements the one-shot Compose reconciliation the
// TrueNAS app reconciler performs. A single invocation is given one explicit
// app name, one absolute destination dataset path, one read-only desired
// Compose file, and optionally additional explicitly managed non-secret files
// and a non-secret external revision signal. It compares the desired files
// and app registration against the actual state reported by the TrueNAS
// middleware API, repairs drift through supported API calls, waits for each
// native job to finish, and verifies the applied result before reporting
// success.
//
// The reconciler only ever restores the managed destination file and the
// additional managed files declared on the target (such as environment files
// referenced by the Compose document), creates a missing custom app with an
// external Compose include, and redeploys an owned app after a file change or
// an acknowledged external revision change. It never deletes apps or data,
// never starts an intentionally stopped app, and never takes over an app whose
// Compose include does not already reference the declared destination path.
// When a pass determines that a redeploy is required but the app is
// intentionally stopped, the apply is deferred: any managed files are still
// restored because they take effect at the next start, but the revision is not
// recorded as applied, the pending claim stays staged, and the pass reports
// the deferral instead of convergence, so a later pass completes the redeploy
// once the app is running. A create or redeploy that settles CRASHED is a
// failed apply reported as an actionable error and retried by a later pass,
// not a convergence.
//
// Periodic runtime health repair is also implemented: for an owned app on an
// otherwise converged path, the pass compares the services the desired Compose
// document declares (names and deploy.replicas counts, through a bounded
// fail-safe YAML subset) with the app's live containers and redeploys when a
// declared service is missing, short, or over its count, or a container
// crashed, verifying recovery by re-reading the containers after the job.
// An exited one-shot service is a normal state, undeclared containers are
// ignored, and a stopped app is never judged. A skipped check is reported as
// skipped, never as verified convergence: a CRASHED app no pass could judge
// fails closed with an actionable diagnostic and no mutation, and a healthy
// app whose detailed coverage was skipped discloses the skip. Runtime-only
// repair dispatches are bounded per unchanged desired revision: the durable
// ledger counts dispatches, a runtime-origin pending claim is recognized
// before generic pending handling, and a generic pending claim with current
// inputs is charged to the same budget when judged runtime drift is the sole
// concrete reason for a redeploy, while a necessary ordinary apply and a
// pending confirmation without judged drift stay unbound. The ledger clears
// only on proven health or a verified ordinary apply, and at the cap or on a
// malformed ledger the pass makes no mutation and reports the state, the
// reason, and the recovery. See
// docs/architecture.md for the full semantics.
// Every file not declared as managed, including externally managed secret
// files, is left untouched. Ownership is a bounded check of the top-level
// include of the stored Compose document that app.config returns verbatim, so
// a path appearing only elsewhere in the document cannot cause a
// false-positive takeover. Reconciles that share an app name or any managed
// path are serialized within a process. Cross-process exclusion is an explicit
// caller precondition: a caller that can run more than one process for the
// same target must serialize every shared app name and managed path itself,
// because the middleware exposes no atomic cross-process lock primitive and no
// scheduling system is assumed to provide that serialization.
//
// External configuration or secret revisions reach TrueNAS through a separate
// delivery mechanism that owns the values and their security. The target
// carries only the delivery's non-secret signal: an opaque revision identifier
// and a delivery acknowledgment. The reconciler treats the revision as a
// desired change only once delivery is acknowledged and the revision is
// non-empty, so an unacknowledged or incomplete signal never triggers a
// redeploy, and it redeploys an owned app when an acknowledged revision differs
// from the one recorded. The reconciler never ingests secret values or hashes
// of secret contents. Deployment-time variable injection is a caller-side
// concern: the packaged command resolves variable references into the desired
// Compose bytes before the call, so this library only ever sees the rendered
// document and its digest.
//
// Across invocations the reconciler keeps a small durable apply-state record in
// a sidecar file next to the destination. Each apply pass claims the revision
// and external revision as pending before its first mutation and records them
// as applied only after every job has completed and the result verified, so a
// failed or interrupted redeploy is retried by a later pass even when the file
// bytes already converged, while a fully applied target stays a no-op. The
// record holds a revision digest, the opaque external revision identifier as
// supplied, a pending flag, and the bounded runtime-repair ledger, never file
// content or secrets. The
// ".reconciler-state" suffix is reserved and validated: a destination path may
// never end in it, so one target's destination can never alias another target's
// apply-state sidecar. See docs/architecture.md and docs/contract.md for the
// wider design.
package reconcile
