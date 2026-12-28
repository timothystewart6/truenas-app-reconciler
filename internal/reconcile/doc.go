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
// intentionally stopped app, and never takes over an app that does not already
// reference the declared destination path.
//
// The package is stateless across invocations by design: Doco CD schedules the
// helper and TrueNAS owns durable state, so every run re-reads the file, app
// registration, and app state from the middleware and converges from there.
// See docs/architecture.md and docs/contract.md for the wider design.
package reconcile
