# One-shot invocation contract

`cmd/truenas-app-reconciler` is the minimal one-shot executable for the reconciler library. One invocation reconciles one explicitly declared app, or in batch mode every app discovered under one desired Compose directory tree for one TrueNAS machine, and exits. The container packaging and the Doco CD mapping that schedule it live in [packaging.md](packaging.md) and [dococd.md](dococd.md); the invocation and marker contract below is what they build on.

## Invocation

Single-app mode:

```sh
truenas-app-reconciler -app NAME -path DEST -compose FILE \
  [-managed-file DEST=SOURCE]... [-allowed-root ROOT] [-maintenance-pause] \
  [-lock-dir DIR] \
  [-external-revision-marker MARKER] [-settle-timeout D]
```

Batch mode (mutually exclusive with the single-app flags):

```sh
truenas-app-reconciler -apps-dir DIR -destination-root ROOT \
  [-maintenance-pause] [-lock-dir DIR] [-settle-timeout D]
```

| Flag | Meaning |
| --- | --- |
| `-app` | TrueNAS app name to reconcile (required). |
| `-path` | Absolute dataset path of the managed Compose file (required). |
| `-compose` | Local path of the desired Compose file (required). Variable references are resolved at invocation time (see [Deployment-time variable injection](#deployment-time-variable-injection)); everything else is preserved verbatim, so native include references and comments survive to the target. |
| `-managed-file` | Additionally managed non-secret file as `DEST=SOURCE`, where DEST is an absolute dataset path and SOURCE a local file. Repeatable. Only declared files are ever written. |
| `-allowed-root` | Optional dataset root every managed path must live under. Single-app mode only. |
| `-apps-dir` | Batch mode: directory of per-app desired Compose files, one `<name>/compose.yaml` per app. Required with `-destination-root`. |
| `-destination-root` | Batch mode: absolute dataset root each discovered app's Compose file maps under, `<destination-root>/<name>/compose.yaml`. Required with `-apps-dir`. |
| `-maintenance-pause` | Operator maintenance hold. The pass performs no mutations of any kind: no managed file writes, no app create, no redeploy, and no app state reads. It prints a `paused ...` line on stdout and exits 0. The line is deliberately distinct from the `converged ... no changes` line, so logs can tell a deliberate pause from a converged no-op. Invocation validation still applies, so an invalid invocation exits 2 as usual. |
| `-lock-dir` | Optional runner-local directory for cross-process exclusion. When set, the invocation takes an advisory `flock(2)` `LOCK_EX` on one lock file per app name (`app-NAME.lock`) and one per managed destination path (`path-<sha256-hex>.lock`), app lock first and path locks in sorted order, matching the library's in-process lock order. The locks are held for the whole run and the kernel releases them when the process exits or dies. `DIR` must be a filesystem every invocation of one runner shares, for example a directory bind-mounted writeable into each container invocation on that runner; `flock(2)` is host-local and cannot exclude across multiple runners. Lock errors exit 2 before any TrueNAS call, and a cancelled lock wait exits 1 as a cancellation. |
| `-external-revision-marker` | Optional path of the atomic external revision marker published by the delivery process. |
| `-settle-timeout` | Optional bound on waiting for a transitional app to settle. |

## Batch mode

Batch mode reconciles every app under `-apps-dir` in one invocation for one TrueNAS machine. The two modes are exclusive: mixing single-app flags (`-app`, `-path`, `-compose`, `-managed-file`, `-external-revision-marker`) with batch flags, passing only one of `-apps-dir`/`-destination-root`, or passing `-allowed-root` in batch mode is a usage error that exits 2 before any TrueNAS call. Batch mode enforces the canonical destination root through the library's own target validation, so `-allowed-root` would be redundant.

### Discovery

Discovery is fully offline and reads exactly one level: every `<apps-dir>/<name>/compose.yaml` becomes app `<name>` with destination `<destination-root>/<name>/compose.yaml`, in sorted app-name order. Each desired document is rendered with deployment-time variable injection (see below) before validation; comments and line endings survive to the target, and the rendered form is what gets stored and digested. Stray files at the top level and directories without a `compose.yaml` are ignored.

Unsafe or incomplete input aborts the whole run before any TrueNAS call (exit 2): relative paths, an unreadable scan, a symlinked app directory or compose file, a non-regular file, duplicate destinations, or zero candidate directories.

Per-app input problems reject only that app and keep its last good file on the target, while the rest of the scan continues (each rejection is reported on stderr and the run exits 1 because the app is outstanding): an invalid app name, an empty or whitespace-only file, malformed YAML, a non-mapping top level, a missing or non-mapping `services` key, or an invalid variable expression. Malformed-YAML messages are generic and never quote file content, and render errors never carry resolved values.

### Run

After discovery and optional locks, the invocation creates one `truenas.Client` and runs one batch pass: it checks `docker.status` is `RUNNING`, takes one paged inventory scan (with registration configs), prefilters every app against the inventory (catalog apps and existing apps that do not reference the destination through their top-level include are rejected as unmanaged or ambiguous), then runs the ordinary one-shot reconcile core per app with up to four concurrent readers and fully serialized mutations. Per-app semantics are unchanged from single-app mode: pending claims before writes, verified read-back, native job waits, settled-state confirmation, durable apply-state records, stopped-app deferral, skipped runtime checks, and acknowledged external revisions. A machine-wide failure (`ErrUnauthorized` or a transport failure) stops issuing new work and marks the remaining apps not attempted; an operator-stopped app defers; an independent app failure does not affect the others.

`-lock-dir` works the same way: one `flock(2)` per app name and per managed path across every discovered target, taken in one globally sorted, de-duplicated order before any TrueNAS call.

### Output

The batch prints one line per app that was applied, deferred, failed, rejected, or never attempted, and one final summary line: `batch: N apps in <elapsed>: <converged> converged, <applied> applied, <deferred> deferred, <rejected> rejected, <failed> failed, <not attempted> not attempted`. Converged apps are counted in the summary and never logged individually, so a steady-state batch stays quiet. No line includes file content, credentials, or resolved variable values.

## Connection settings

Credentials are injected at runtime through the environment and are never accepted as flags.

| Variable | Meaning |
| --- | --- |
| `TRUENAS_URL` | TrueNAS base URL, for example `https://truenas.example` (required). |
| `TRUENAS_USERNAME` | Account the app API key belongs to (required). |
| `TRUENAS_API_KEY` | App identity API key with APPS_READ and APPS_WRITE (required). Batch mode additionally requires DOCKER_READ on the same identity, because the inventory guard calls `docker.status` before any inventory read; single-app mode never calls it. |
| `TRUENAS_TRANSFER_API_KEY` | Optional FULL_ADMIN transfer identity key. Defaults to the app key, which only works if that identity is FULL_ADMIN. |
| `TRUENAS_TRANSFER_USERNAME` | Optional transfer account. Defaults to `TRUENAS_USERNAME`. |
| `TRUENAS_API_VERSION` | Optional pinned API version, for example `25.10.5`. Defaults to `current`. |

## Deployment-time variable injection

The desired Compose file may reference environment variables with Docker Compose interpolation. The command resolves every reference from the process environment at invocation time and stores the rendered form. Managed files (`-managed-file`) are managed verbatim and never interpolated, matching Compose `env_file` content semantics.

| Form | Behavior |
| --- | --- |
| `$VAR`, `${VAR}` | The resolved value. An unset variable resolves to the empty value and prints one warning naming it on stderr. |
| `${VAR:-word}`, `${VAR-word}` | `word` when unset; `:-` also substitutes when the variable is set to the empty value, `-` does not. |
| `${VAR:?msg}`, `${VAR?msg}` | The resolved value, or exit 2 before any TrueNAS call. `:?` also errors when the variable is set to the empty value, `?` does not. `msg` is document-authored guidance and may appear in the error. |
| `${VAR:+word}`, `${VAR+word}` | `word` when set (and non-empty for `:+`), otherwise empty. |
| `$$` | A literal `$`. |

Resolution is single pass. Resolved values are never rescanned, so a value containing `$VAR` or `${OTHER}` stays literal text, and a nested `${...}` inside a default, alternative, or required word is rejected with a clear error instead of diverging from Compose's nesting rules.

Because TrueNAS re-parses the stored Compose file with docker compose on every up and redeploy, every dollar sign in the rendered output is doubled. Deploy-time interpolation is then an exact identity: the running containers see exactly the resolved values regardless of the target's own environment or `.env` file. The dataset file is the rendered form, not the authored form, and the recorded revision is the digest of the rendered bytes. The first run after the upgrade re-applies any document whose rendered form differs from the stored bytes through the ordinary change path, then later runs are stable no-ops.

The reconciler's own connection variables (`TRUENAS_URL`, `TRUENAS_USERNAME`, `TRUENAS_API_KEY`, `TRUENAS_TRANSFER_API_KEY`, `TRUENAS_TRANSFER_USERNAME`, `TRUENAS_API_VERSION`) are reserved. Referencing one from a Compose document exits 2 before any TrueNAS call, so a credential can never be interpolated into a stored file. In batch mode a render failure rejects only that app, keeping its last good file, while the rest of the batch continues.

The resolved values of referenced variables join the credentials in the redaction set, so an upstream error that echoed one cannot leak it into outcome output.

## External revision marker

The operator's delivery process owns externally managed configuration and secret values. After it has confirmed a new revision's values reached the TrueNAS target, it publishes an opaque non-secret revision by atomically replacing the marker file (write-to-temp-then-rename) with the revision string as its whole content. The marker never carries secret values or hashes of secret contents. See the delivery protocol in the [architecture](architecture.md).

The invocation boundary maps the marker onto the reconciler's external signal: the trimmed marker content is the revision, and the signal is complete (acknowledged) exactly when the marker exists and carries a non-empty trimmed revision. An absent, unreadable, or empty marker is no signal, so it can never trigger an apply. An unreadable but present marker is reported on stderr and treated as no signal. The library itself never reads the marker.

## Output and exit codes

Success prints a human-readable outcome on stdout: `converged ... no changes` for a converged no-op, otherwise one `applied: <kind> <target>` line per mutation followed by the converged line with the final app state. A `-maintenance-pause` run prints a `paused ...` line instead and changes nothing. Failure prints `reconcile: failed: ...` or `reconcile: cancelled: ...` on stderr and prints no outcome on stdout. A target rejected by the library's own validation (`Target.Validate`, whose errors wrap `ErrInvalidTarget`) is printed as-is and exits 2 before any TrueNAS call.

| Exit code | Meaning |
| --- | --- |
| 0 | The target (or in batch mode every discovered app) is verified converged or applied, or a `-maintenance-pause` run reported its pause without changing anything. |
| 1 | The reconcile failed against TrueNAS, an app was deferred, rejected, failed, or never attempted, or the run was cancelled (SIGINT or SIGTERM). The applied state was not claimed and a later invocation recovers through the durable pending claim. |
| 2 | The invocation was invalid: bad flags, missing configuration, an unreadable local input file, unsafe or incomplete batch input, a missing required variable, a reserved variable reference, or a malformed variable expression in a desired Compose file, a lock directory that cannot host lock files, or a target rejected by library validation, before any TrueNAS call. |

## Secret handling

Credential values and resolved deployment-time variable values are redacted from every error message before it is printed, so even an upstream error that echoed one cannot leak it into operator output. Nothing on stdout or stderr includes file content. The command never logs credentials and never accepts them as flags, so they cannot leak through process arguments.

Deployment-time injection has an honest persistence boundary. The rendered Compose file, including resolved variable values, is stored in plaintext in the app dataset through the transfer identity, and dataset permissions are the boundary protecting it. The apply-state sidecar keeps only the digest of the rendered bytes, never the content. Treat any variable interpolated into a Compose file as dataset-visible configuration. Values that must never land on disk belong in externally managed secret files delivered by the operator's own mechanism and signaled through the external revision marker above.
