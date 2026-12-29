# One-shot invocation contract

`cmd/truenas-app-reconciler` is the minimal one-shot executable for the reconciler library. One invocation reconciles one explicitly declared app and exits. The container packaging and the Doco CD mapping that schedule it live in [packaging.md](packaging.md) and [dococd.md](dococd.md); the invocation and marker contract below is what they build on.

## Invocation

```sh
truenas-app-reconciler -app NAME -path DEST -compose FILE \
  [-managed-file DEST=SOURCE]... [-allowed-root ROOT] [-maintenance-pause] \
  [-lock-dir DIR] \
  [-external-revision-marker MARKER] [-settle-timeout D]
```

| Flag | Meaning |
| --- | --- |
| `-app` | TrueNAS app name to reconcile (required). |
| `-path` | Absolute dataset path of the managed Compose file (required). |
| `-compose` | Local path of the desired Compose file (required). The bytes are used verbatim, so native include references and interpolation are preserved. |
| `-managed-file` | Additionally managed non-secret file as `DEST=SOURCE`, where DEST is an absolute dataset path and SOURCE a local file. Repeatable. Only declared files are ever written. |
| `-allowed-root` | Optional dataset root every managed path must live under. |
| `-maintenance-pause` | Operator maintenance hold. The pass performs no mutations of any kind: no managed file writes, no app create, no redeploy, and no app state reads. It prints a `paused ...` line on stdout and exits 0. The line is deliberately distinct from the `converged ... no changes` line, so logs can tell a deliberate pause from a converged no-op. Invocation validation still applies, so an invalid invocation exits 2 as usual. |
| `-lock-dir` | Optional runner-local directory for cross-process exclusion. When set, the invocation takes an advisory `flock(2)` `LOCK_EX` on one lock file per app name (`app-NAME.lock`) and one per managed destination path (`path-<sha256-hex>.lock`), app lock first and path locks in sorted order, matching the library's in-process lock order. The locks are held for the whole run and the kernel releases them when the process exits or dies. `DIR` must be a filesystem every invocation of one runner shares, for example a directory bind-mounted writeable into each container invocation on that runner; `flock(2)` is host-local and cannot exclude across multiple runners. Lock errors exit 2 before any TrueNAS call, and a cancelled lock wait exits 1 as a cancellation. |
| `-external-revision-marker` | Optional path of the atomic external revision marker published by the delivery process. |
| `-settle-timeout` | Optional bound on waiting for a transitional app to settle. |

## Connection settings

Credentials are injected at runtime through the environment and are never accepted as flags.

| Variable | Meaning |
| --- | --- |
| `TRUENAS_URL` | TrueNAS base URL, for example `https://truenas.example` (required). |
| `TRUENAS_USERNAME` | Account the app API key belongs to (required). |
| `TRUENAS_API_KEY` | App identity API key with APPS_READ and APPS_WRITE (required). |
| `TRUENAS_TRANSFER_API_KEY` | Optional FULL_ADMIN transfer identity key. Defaults to the app key, which only works if that identity is FULL_ADMIN. |
| `TRUENAS_TRANSFER_USERNAME` | Optional transfer account. Defaults to `TRUENAS_USERNAME`. |
| `TRUENAS_API_VERSION` | Optional pinned API version, for example `25.10.5`. Defaults to `current`. |

## External revision marker

The operator's delivery process owns externally managed configuration and secret values. After it has confirmed a new revision's values reached the TrueNAS target, it publishes an opaque non-secret revision by atomically replacing the marker file (write-to-temp-then-rename) with the revision string as its whole content. The marker never carries secret values or hashes of secret contents. See the delivery protocol in the [architecture](architecture.md).

The invocation boundary maps the marker onto the reconciler's external signal: the trimmed marker content is the revision, and the signal is complete (acknowledged) exactly when the marker exists and carries a non-empty trimmed revision. An absent, unreadable, or empty marker is no signal, so it can never trigger an apply. An unreadable but present marker is reported on stderr and treated as no signal. The library itself never reads the marker.

## Output and exit codes

Success prints a human-readable outcome on stdout: `converged ... no changes` for a converged no-op, otherwise one `applied: <kind> <target>` line per mutation followed by the converged line with the final app state. A `-maintenance-pause` run prints a `paused ...` line instead and changes nothing. Failure prints `reconcile: failed: ...` or `reconcile: cancelled: ...` on stderr and prints no outcome on stdout. A target rejected by the library's own validation (`Target.Validate`, whose errors wrap `ErrInvalidTarget`) is printed as-is and exits 2 before any TrueNAS call.

| Exit code | Meaning |
| --- | --- |
| 0 | The target is verified converged, or a `-maintenance-pause` run reported its pause without changing anything. |
| 1 | The reconcile failed against TrueNAS or the run was cancelled (SIGINT or SIGTERM). The applied state was not claimed and a later invocation recovers through the durable pending claim. |
| 2 | The invocation was invalid: bad flags, missing configuration, an unreadable local input file, a lock directory that cannot host lock files, or a target rejected by library validation, before any TrueNAS call. |

## Secret handling

The command never reads or writes secret values. Credential values are redacted from every error message before it is printed, so even an upstream error that echoed a credential cannot leak it into operator output. Nothing on stdout or stderr includes file content. The command never logs credentials and never accepts them as flags, so they cannot leak through process arguments.
