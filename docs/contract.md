# TrueNAS middleware API contract

Target: TrueNAS SCALE 25.10 (Goldeye). Source-verified against pinned upstream
tags TS-25.10.10 in `truenas/middleware` and `truenas/webui`, plus
`tns-project/api_client` commit 7c60e7b. Part of the contract has been
confirmed against a live TrueNAS SCALE 25.10.10 system (OS build
TrueNAS-25.10.10, API current advertising schema v25.10.5) under strict TLS
with read-only and disposable-app tests. See the verification status and open
items below for the remaining limitations.

## Endpoint and protocol

- Connect at `wss://<host>/api/current`, or pin `wss://<host>/api/v25.10.5`
  for deterministic behavior. `GET /api/versions` is unauthenticated.
- The legacy `wss://<host>/websocket` protocol with a `{"msg":"connect"}`
  handshake is 24.10 and earlier only. This client does not implement it and
  provides no fallback transport.
- There is no per-message version field. The API version is chosen by the URL
  path (`/api/<version>`) or the `/api/current` alias.
- Wire format is JSON-RPC 2.0 over WebSocket with no handshake and no auth
  message:

  ```json
  {"jsonrpc":"2.0","id":1,"method":"system.version","params":[]}
  ```

  Success: `{"jsonrpc":"2.0","id":1,"result":"TrueNAS-25.10.1"}`
  Error: `{"jsonrpc":"2.0","id":1,"error":{"code":-32602,"message":"...","data":{...}}}`

- Server notifications (`collection_update`, `notify_unsubscribed`) carry no
  id and are ignored by this client.
- Message limits (utils/limits.py) are enforced on messages the client
  sends to the server: unauthenticated messages are capped at 8 KiB
  (connection closed with INVALID_TEXT), authenticated at 64 KiB. The 2 MiB
  file-transfer cap applies only to whitelisted methods classified as file
  transfer (`filesystem.file_receive`, `failover.datastore.sql`,
  `failover.jobs_copy.receive_job`); `filesystem.file_receive` is private and
  not callable by clients. It is not an HTTP upload limit. These caps apply
  to incoming requests from the client, not to the replies the server sends
  back, so they do not bound reply sizes; query and list calls are bounded
  at the source instead (see the app.query call notes below). `POST /_upload`
  runs behind nginx with
  `client_max_body_size 0`, so the middleware job handles size.
- Method concurrency semaphore is 10/20; exceeding it yields -32000.
  Unauthenticated connections are rate-limited.

## Authentication

- After connecting, the first call is `auth.login_ex`, discriminated by
  mechanism:

  ```json
  {"jsonrpc":"2.0","id":1,"method":"auth.login_ex","params":[{"mechanism":"API_KEY_PLAIN","username":"reconciler","api_key":"<key>","login_options":{"user_info":true}}]}
  ```

  Mechanisms: `API_KEY_PLAIN` {username, api_key, login_options},
  `PASSWORD_PLAIN`, `TOKEN_PLAIN`.
- The result is discriminated by `response_type`: `SUCCESS` (carries
  `user_info` and `authenticator`), `AUTH_ERR`, `EXPIRED`, `OTP_REQUIRED`,
  `REDIRECT`. This client supports `API_KEY_PLAIN` only and maps `AUTH_ERR`
  to `ErrUnauthorized`.
- HTTP endpoints accept `Authorization: Bearer <api_key>`. Token, Basic, and
  `?auth_token=` query parameters are also supported upstream.
- API keys are persistent, user-bound, inherit roles, and authorization is
  always enforced regardless of key. An invalid API key is not a JSON-RPC
  error: `auth.login_ex` returns an `AUTH_ERR` result and the middleware
  writes an audit entry plus a lockout delay.
- File IO URLs returned by `core.download` carry a short-lived session token.

## Split identity model (least privilege)

`filesystem.put` and `filesystem.get` both require FULL_ADMIN, and there is
no client-callable scoped write or download method in 25.10
(`filesystem.file_receive` is private). `core.download` is declared
`authorization_required=False`, but the underlying `filesystem.get` job still
enforces FULL_ADMIN.

The client therefore models two identities:

- `Config.App`: scoped identity with APPS_READ/APPS_WRITE for app operations.
  Batch mode additionally needs DOCKER_READ on this identity, because the
  inventory guard calls `docker.status` on the app session; single-app mode
  never calls it.
- `Config.Transfer`: FULL_ADMIN identity for file write and readback. When
  empty it falls back to the app identity, which only works if that identity
  is FULL_ADMIN.

Do not bake FULL_ADMIN into the reconciler's primary identity. Other relevant
privileges: `filesystem.mkdir` needs FILESYSTEM_DATA_WRITE; metadata-only
`filesystem.listdir`, `filesystem.stat`, `filesystem.statfs` need
FILESYSTEM_ATTRS_READ; status-only accounts can use READONLY_ADMIN; catalog
listing needs CATALOG_READ.

## App lifecycle (APPS_WRITE unless noted)

- `app.create` returns an integer job id under the default legacy_jobs=true
  connection behavior:

  ```json
  {"jsonrpc":"2.0","id":1,"method":"app.create","params":[{"custom_app":true,"app_name":"reconciler-test","custom_compose_config_string":"services:\n  web:\n    image: nginx:alpine\n","train":"stable","version":"latest"}]}
  ```

  `custom_compose_config` (structured dict) and
  `custom_compose_config_string` (YAML string) are mutually exclusive.
  `app_name` must match `^[a-z]([-a-z0-9]*[a-z0-9])?$`, max 40 chars. `train`
  defaults to `stable`, `version` defaults to `latest`.
- `app.update` takes `[app_name, {custom_compose_config_string:"..."}]`; the
  config key sits directly on positional argument 2. An earlier
  `{update:{custom_compose_config_string:"..."}}` nesting was inferred from
  `plugins/apps/crud.py` `do_update` but rejected by the live SCALE 25.10.10
  service (API schema v25.10.5), whose official schema puts it directly. The
  payload is validated, the config rewritten, `app.query` CHANGED emitted,
  then
  `docker compose up --force-recreate --remove-orphans` runs unless the app
  is STOPPED. Update on a running app is effectively a redeploy.
- `app.redeploy [app_name]` re-renders the stored config and runs the same
  compose up. It takes the string app name, not a job id, and does not accept
  a new config; config changes go through `app.update`.
- `app.stop` and `app.start` take `[app_name]` and return jobs. stop is
  compose down, start is compose up --force-recreate.
- `app.delete` exists upstream but is deliberately not exposed by this
  client: the reconciler never prunes apps.
- Read side under APPS_READ: `app.query`, `app.config [app_name]` returning
  the full config dict, and `app.container_ids [app_name, {alive_only:...}]`.
- `app.query` takes `[filters, options]` positionally (QueryArgs: filters,
  options); a filter is a `[field, op, value]` triple and one filters
  argument is live-verified as `app.query([["name", "=", "app"]])`. This
  client uses a server-side exact-name filter for `FindAppByName` so the
  lookup does not depend on the full-list response size, and `Apps` fetches
  bounded pages via the supported `limit`/`offset` options (page size 20,
  looped until exhausted, no silent truncation). Both carry a `select`
  projection of the native fields the client models (name, state,
  active_workloads) to keep responses far below the WebSocket message bound;
  an unfiltered query on a populated system exceeded that bound before this
  was fixed.

  The batch inventory (`Inventory`) uses the same bounded paging with a
  wider `select` (name, state, active_workloads, custom_app, config) plus
  the supported `extra: {retrieve_config: true}` query option, so one paged
  scan indexes every app's registration configuration instead of one
  `app.config` call per app. Source-verified against TS-25.10.10
  `plugins/apps/ix_apps/query.py`: `retrieve_config` attaches the stored
  compose document verbatim (the same shape `app.config` returns) to each
  custom app entry, `custom_app` comes from the app metadata, and an app
  query answers an empty list when the middleware's Docker state validation
  fails. The last point is why batch callers must check `docker.status`
  before inferring that an app is missing from an inventory.
- Catalog listing is `app.available` and `app.latest` (CATALOG_READ), which
  replace the old `available_apps`.

### App and container state

- AppEntry states: CRASHED, DEPLOYING, RUNNING, STOPPED, STOPPING.
- The pinned TS-25.10.10 AppEntry models `active_workloads` as an object
  (AppActiveWorkloads: containers, used_ports, used_host_ips,
  container_details, volumes, images, networks), not an array. This client
  models `container_details` per container as {id, service_name, image,
  state} and ignores the other native fields; container states are crashed,
  created, exited, running, starting.
- `app.container_ids` returns a dict keyed by Docker container ID with
  {id, service_name, image, state}. The `alive_only` option defaults to true,
  so only RUNNING containers come back by default. Pass `{alive_only: false}`
  for drift detection to also see crashed, created, exited, and starting
  containers. Identity is the Docker container ID string, not the app name.
- Change events: `app.query` emits ADDED, CHANGED, REMOVED. Subscribe with
  `core.subscribe [event]` or consume `collection_update` notifications.
- The `docker.*` namespace in 25.10 has no raw container API; `docker.status`
  returns {description, status} (DOCKER_READ). Per-container health is not
  exposed via the API. Runtime drift detection must account for this
  limitation. The reconciler does not use SSH. Batch callers use
  `docker.status` as an inventory guard: only RUNNING makes the inventory
  trustworthy for absence inference, because `app.query` returns an empty
  list when the middleware's Docker state validation fails.
- `docker.status` declares `roles=[DOCKER_READ]`, and `APPS_READ` does not
  include `DOCKER_READ` (source-verified against TS-25.10.10 `role.py`), and
  API keys always enforce authorization. A batch identity without DOCKER_READ
  is therefore refused at the guard and the batch aborts before any mutation.
- Source-verified against TS-25.10.10 `plugins/apps/ix_apps/query.py`: the app
  state is derived from the live containers per app query, not stored. Any
  crashed container makes the app CRASHED; any created or starting container
  makes it DEPLOYING; at least one running container with nothing worse makes
  it RUNNING; anything else, including an app whose containers were all
  removed, reports STOPPED. A container that exited nonzero maps to crashed;
  one that exited 0 (a completed one-shot service) maps to exited; a running
  container with a health check that is not healthy maps to starting, so an
  app with an unhealthy container reports DEPLOYING until it settles.
- Source-verified: `active_workloads` is reset to empty default values for a
  STOPPED app, so `container_details` is populated only for non-stopped apps.
  `app.container_ids` is derived from the same `active_workloads`, so it
  reports nothing for a stopped app.
- Source-verified removal semantics: removing every container of an app leaves
  the registration, and the app reports STOPPED with zero containers, which is
  indistinguishable from an operator stop. Removing the registration (the app
  config directory) makes the app disappear from the query entirely. Partial
  container removal, with at least one container left, leaves the app RUNNING
  with only the surviving containers in `container_details`, so the missing
  containers are only detectable against the declared services.
- Source-verified: `service_name` is the Compose service label
  (`com.docker.compose.service`), so scaled replicas share one service name.
  Compose creates one container per `deploy.replicas`; a service-level
  `replicas` key is not a valid Compose field.
- Probed locally with Docker Compose v5.8.1 (not the compose version bundled
  with TrueNAS SCALE 25.10; the live qualification below confirms the same
  semantics on the bundled plugin):
  `deploy.replicas: 2` creates indexed containers sharing the service label;
  profiled services start only when the profile is enabled, which Compose
  reads from `COMPOSE_PROFILES` in the environment or the project-directory
  `.env` (the middleware sets neither); `docker compose up -d
  --force-recreate --remove-orphans`, the sequence `app.redeploy` runs after
  `down --remove-orphans`, recreates a removed replica and removes an orphan
  container carrying the project label; and a completed one-shot container
  reports `Exited (0)`.
- Source-verified: the native API cannot distinguish an operator's clean stop
  of a long-running service from a completed one-shot service. The middleware
  maps every exited container to the five-value `ContainerState` from the
  Docker status and exit code only, and `container_details` exposes just
  {service_name, image, state, id} plus ports and mounts: no exit code, no
  stop reason, no intent. An exited-0 container is therefore normal for a
  one-shot service and indistinguishable from a cleanly stopped one, and the
  reconciler counts an exited container as present and never flags it, which
  is the deliberate no-churn boundary. Only extra intent beyond the current
  contract, such as reading the desired document's restart policy, could
  disambiguate, and that is not implemented.
- Source-verified distribution detail: the middleware invokes the
  `docker compose` plugin (`plugins/apps/compose_utils.py` runs `docker
  --config /etc/docker compose ...`) and the TrueNAS SCALE 25.10 package
  depends on `docker-compose-plugin` from Docker's official apt repository
  without a version pin (`debian/debian/control` in truenas/middleware).
  `deploy.replicas` is Compose Specification behavior implemented across the
  compose v2 line, and the local v5.8.1 probe confirms current semantics, but
  the exact plugin version installed on a target is not determinable from
  public sources, so the live qualification settled it: the SCALE 25.10.10
  target bundles docker compose plugin v2.38.1, and `deploy.replicas` and
  completed one-shot behavior were confirmed on that bundled version.

### External compose includes (live-verified)

- A custom app can reference an external dataset file, e.g. `custom_compose_config
  {"include":["<abs dataset path>"],"services":{}}`.
- Source-verified chain: the config is stored, rendered via yaml dump to
  `docker-compose.yaml` under the installed app directory, and re-parsed by
  docker compose on every up and redeploy. Confirmed live: redeploy on a
  disposable app re-read the external include file after it changed.
- `app.redeploy` does not accept a new config and does not read arbitrary
  dataset files as the app config.
- The `app.config` reply for a custom app is the stored compose document
  verbatim, so `include` sits at the TOP LEVEL of the reply. Source-verified
  against TS-25.10.10: `app.create` unwraps `custom_compose_config`
  (`custom_app_utils.py` `validate_payload`), writes the raw dict to the app
  version's `user_config.yaml` (`lifecycle.py` `update_app_config` /
  `write_new_app_config`), and `app.config` returns that file verbatim
  (`crud.py` `get_current_app_config`; the result is a plain dict). The webui
  corroborates: the custom-app form renders `app.config` directly as the
  compose document. The wrapped `custom_compose_config` form is the create
  REQUEST envelope only. Live-verified on SCALE 25.10.10: an include-based
  custom app created through that request envelope returns this top-level
  `include` shape on `app.config` readback. The reconciler still fails safe
  (refuses as ambiguous) on any shape mismatch.

## Jobs

- The default connection has legacy_jobs=true, so create/update/delete/
  redeploy/stop/start return an integer job id. `core.set_options
  {legacy_jobs:false}` opts out and makes these methods return results
  directly.
- Poll with `core.get_jobs [[["id","=",<job_id>]]]`. States: WAITING,
  RUNNING, SUCCESS, FAILED, ABORTED. `progress` is {percent, description,
  extra}. Failures carry `error` and `exc_info`. Non-FULL_ADMIN callers only
  see their own jobs.
- `core.job_wait` is itself a `@job` method under the default
  legacy_jobs=true connection, so it returns a wrapper job id immediately
  instead of waiting (source-verified, `api/base/server/method.py`). This
  client does not use it; `WaitJob` polls `core.get_jobs` on the original job
  id to a terminal state instead.
- `core.job_abort [job_id]` is a plain api_method, not a `@job` method, and
  returns null. Aborting is fire-and-request; job-level access is still
  enforced server-side. `core.bulk [method, params_list, description]` runs
  sequentially and returns per-item results while the wrapping job is always
  SUCCESS.
- Client semantics: job handles carry their owning session (app or transfer),
  and `Job`, `WaitJob`, and `Abort` route to that session, so callers never
  guess the owner and a scoped session never touches another identity's job.
  `WaitJob` returns a `*JobError` carrying the final job entry on a FAILED or
  ABORTED terminal state, and `ctx.Err()` when the caller's context expires;
  the job keeps running on the server in that case and `Abort` stops it.
  A transient transport drop during polling surfaces as `ErrConnection` only
  if it outlives the caller's context; otherwise `WaitJob` reconnects and
  retries the poll, since the job keeps running server-side.

## File transfer

- Write: `POST https://<host>/_upload` multipart/form-data with at most 5
  parts. Part 1 is named `data` and contains JSON
  `{"method":"filesystem.put","params":["/path/to/file",{"mode":384}]}`.
  Part 2 is named `file` and contains raw bytes. Auth is
  `Authorization: Bearer <key>`. Response is `{"job_id":<n>}`.
  `filesystem.put` requires FULL_ADMIN and creates parent directories.
  Mode 0o600 is requested only on secret-capable writes; the middleware
  applies it with a post-write chmod (see Write protection below).
  `WriteFileOrdinary` omits the mode option entirely, so the middleware
  skips the chmod: an existing file keeps its current mode (a protected
  0600 file is never relaxed by a rewrite) and a new file lands at the
  umask default. Neither write ever carries an `append` option, and a
  non-200 upload response is reported by its status code only because the
  raw body is never echoed. No checksum travels on the wire; compute
  sha256 client-side and verify by reading the file back if integrity
  matters. `ProtectFile` issues the same put with an empty body at mode
  0600 to pre-create a missing destination protected; it never rewrites
  an existing path, since existing destinations are tightened through
  `filesystem.setperm` instead.
- Read: `core.download ["filesystem.get",["/path"],"<filename>",false]`
  returns `[job_id, "/_download/<id>?auth_token=<tok>"]` with a single-use
  token. Fetch the URL after the job completes.
- Missing files: `filesystem.get` is `@job(pipes=["output"])` and raises
  `CallError("{path} is not a file")` in the job; `core.download` returns
  `[job_id, url]` without waiting, so the failure surfaces only when the job
  is polled to a terminal state. `CallError` defaults its errno to EFAULT,
  so this client maps a filesystem.get job error containing "is not a file"
  to `ErrNotFound` inside `ReadFile`, scoped to that job rather than mapped
  globally (a blanket EFAULT mapping could also catch permission errors).
  The only synchronous raise in `core.download` is the EACCES authorization
  precheck before the job starts.
- `ReadFile` is the supported content-comparison path for callers that must
  detect same-size changes; stat alone is not sufficient.
- There is no client-callable scoped write path. Use the transfer identity.

## Error codes

| Code | Meaning |
| --- | --- |
| -32700 | INVALID_JSON |
| -32600 | INVALID_REQUEST |
| -32601 | METHOD_NOT_FOUND |
| -32602 | INVALID_PARAMS (ValidationErrors arrive as EINVAL with extra details) |
| -32603 | INTERNAL |
| -32000 | TOO_MANY (method concurrency semaphore) |
| -32001 | TRUENAS_CALL_ERROR, data {error, errname, reason, trace, extra} |

ENOTAUTHENTICATED means auth is required; EACCES means the session expired.
Both map to `ErrUnauthorized`. `ErrNotFound` is never mapped from a global
errname: `ReadFile` detects missing files from the scoped filesystem.get job
error, and `Stat` maps `filesystem.stat`'s ENOENT errname to `ErrNotFound`
only when the structured errname matches, so unrelated failures never read as
absent.

## Write protection

The reconciler never writes a destination without establishing it is
protected before any secret-capable content reaches it. Protection is
scoped by render evidence, not applied to every write: a target is
secret-capable only when its rendered Compose carries variable references
(the conservative classification counts references that warned unset too),
because rendered Compose is the only managed content that can contain
resolved secret bytes. Declared extra managed files and the apply-state
sidecar are contractually non-secret and take the ordinary write, which
requests no mode and therefore never changes one, never relaxes a
protected file, and never rejects a foreign-owned destination. The
protection flow for secret-capable destinations in `internal/reconcile`
is built on source-verified TS-25.10.10 middleware behavior:

- `filesystem.put` creates a new file at `0666 & ~umask` and applies the
  requested mode with `os.chmod` only AFTER the body is on disk, so no put
  can be mode-atomic. `middlewared` runs with systemd's default `UMask=0022`
  (confirmed live with `systemctl show middlewared -p UMask`), so the new-file
  window lands at 0644. A requested mode is also applied after the write, so
  it RELAXES a pre-existing 0600 file back to 0644; `mode: null` would skip
  the chmod entirely and preserve an existing mode.
- The base `filesystem` plugin has no chmod/chown method, but the deployed
  ACL plugin (`filesystem_/acl.py`) exposes stable API methods that fill the
  pre-write gate: `filesystem.setperm` (FILESYSTEM_ATTRS_WRITE, `@job` under
  the serialized `perm_change` lock) applies `os.chmod` directly to an
  existing path and never touches content; it takes an octal-string `mode`,
  leaves ownership unchanged when `uid`/`gid`/`user`/`group` stay unset,
  fails closed when a non-trivial ACL is present unless `stripacl` is
  requested (this client never requests it), rejects mode 0, and restricts
  paths to `/mnt/` by realpath (excluding `.zfs` control dirs, pool
  mountpoints, locked datasets, and read-only datasets).
  `filesystem.getacl` (FILESYSTEM_ATTRS_READ) returns the ACL type, a
  `trivial` flag, and the entries for detailed ACL inspection;
  `filesystem.chown` (FILESYSTEM_ATTRS_WRITE) exists but this client never
  changes ownership. `filesystem.file_receive` remains private and unused.
- Directory-level pre-establishment: `filesystem.mkdir` accepts an octal
  `mode`, creates the directory with `raise_chmod_error`, and removes a new
  directory whose chmod failed, so the directory either exists protected or
  not at all. It also restricts creation to `/mnt/` by realpath. The
  reconciler never chmods an EXISTING app directory: tightening whole app
  dirs to 0700 can break workloads, so existing directories keep their mode
  and the file itself carries the protection.
- The reconciler's flow per secret-capable write is the scoped two-step
  file approach, `Stat`-gated at every step: `Stat` the destination (fail
  closed on any non-ENOENT error); when missing, `MkdirProtected` the parent
  at 0700 and `ProtectFile` an empty 0600 file, both Stat-verified before
  any payload; when present, refuse anything that is not a regular file,
  resolves by realpath to elsewhere, is not root-owned (middleware file
  operations run as root, so a foreign owner contradicts the expected write
  path), or carries an extended ACL (put never touches ACLs, no stripping is
  ever requested, and inherited ACEs can expose beyond POSIX mode); both
  branches Stat-gate the parent directory as trusted (see the trusted-parent
  gate below) before any mutation; then tighten with
  `SetPerm` (`filesystem.setperm`, mode "0600", content untouched) when the
  existing mode exposes bits beyond the owner, re-Stat-verify the landed
  mode, and only then upload the content and Stat-verify the post-write mode.
  A chmod that did not land fails the pass instead of reporting success.
- Evidence and gates: `filesystem.stat` provides every gate input — `type`,
  `mode`, `uid`, `acl` (extended-ACL presence), and `realpath`. The `acl`
  flag is the effective-ACL evidence the policy consumes; `getacl` remains
  available for detailed verification but the policy refuses on ANY ACL
  presence rather than judging triviality. When stat evidence is unavailable
  the flow fails closed and never claims the destination secure.
- Preserved behavior: a converged, already-protected destination is a true
  no-op beyond the one Stat of the equal-content pass below, an
  already-protected file is left byte- and mode-identical across retries and
  ordinary rewrites, and a rollback to a different desired version reuses the
  same verified flow. Unmanaged and externally managed files are never
  touched.

Trusted-parent gate: every secret-capable mutation Stats the parent
directory first and refuses it unless it is a real DIRECTORY that resolves by
realpath to itself, is root-owned, carries no extended ACL, and is not
group- or other-writable. The gate covers all three mutation sites: before
tightening an existing destination, after creating a missing one, and before
the equal-content pass's setperm tightening of an already-converged
destination, because the chmod is a metadata mutation with the same
interpose argument. A symlinked, foreign-owned, ACL-bearing, or
group-writable parent fails the flow closed before any content leaves the
process or any permission change lands, so no non-root process can swap or
write the destination during the put window. The gate bounds but does not
close the stat-to-put race: the residual TOCTOU lies inside the root trust
boundary, where a compromised root process could still interpose and no
public API can make put itself mode-atomic.

Trusted-ancestor prerequisite: the runtime gate checks the immediate parent
only. The full prerequisite for the argument above is that EVERY ancestor
directory of a secret-capable destination, up to the pool mount root, is
root-owned and not group- or other-writable, because a non-root-writable
ancestor would let a member of that group rename or replace the trusted
parent itself and defeat the gate. Verifying the real app path ancestry is
an adoption preflight: before an app is enrolled under the reconciler, a
read-only stat sweep over each destination's ancestor chain must confirm the
prerequisite for every enrolled path. The runtime cannot prove ancestry per
write, and this repository's synthetic tests do not stand in for that host
check.

Equal-content protection pass: drift detection is content-only, so a mode
changed out-of-band on a converged destination is invisible to it. Every run
therefore Stats each secret-capable content-converged file once and tightens
an exposed one through `filesystem.setperm` after the same trusted-parent
gate (recorded as a `protect` action: no content write, no lifecycle
action), failing closed on any missing evidence, refusal, or mode that does
not land. A file already protected costs
one Stat and records nothing, so a converged target stays a zero-write no-op
and a stable follow-up records no action.

Residual: a brand-new destination still has the middleware's new-file window
(0644 content-on-disk before the post-write chmod). The empty pre-create and
the 0700 parent mean that window carries no secret bytes and is unreachable
by non-root processes, but it is not closable through the public API.

`filesystem.stat` replies carry `type`, `mode` (POSIX st_mode, including the
file-type bits), `uid`, `gid`, `acl`, and `realpath`. The client exposes only
the permission bits (`st_mode & 0o777`) plus `UID` in `FileStat`. Every gate
input is required metadata: the client rejects a reply that omits or corrupts
`type`, `mode`, `uid`, `realpath`, or `acl`, or that carries an out-of-range
mode or uid, instead of decoding a missing value as zero, because a
fabricated mode 0 would read as protected and uid 0 would read as
root-owned.

`filesystem.mkdir` is single-arguments on this middleware (`{"path": ...,
"options": {"mode": "0700", "raise_chmod_error": true}}`) and returns EEXIST
for an already-existing path, which the client tolerates without touching
existing directories.

Live ACL probe on the deployment datasets (25.10.10): `aclmode=discard`,
`aclinherit=discard` on the app datasets, and seeded compose files measured
644 root:root with no ACL, confirming the ACL caveat is theoretical there and
the protection checks remain defense-in-depth.

## Client surface

Package `internal/truenas`:

- `New(Config) (*Client, error)`, `Client.Close()`
- `Version(ctx) (string, error)`, `Ping(ctx) (string, error)`
- `Apps(ctx)`, `FindAppByName(ctx, name)`, `AppConfig(ctx, name)`,
  `ContainerIDs(ctx, name, aliveOnly)`, `Containers(ctx, name)`
- `Inventory(ctx) ([]InventoryEntry, error)`, `DockerStatus(ctx) (string, error)`
- `CreateApp(ctx, CreateAppRequest)`, `UpdateApp(ctx, name, yaml)`,
  `RedeployApp(ctx, name)`, `StartApp(ctx, name)`, `StopApp(ctx, name)`
- `Job(ctx, handle)`, `WaitJob(ctx, handle)`, `Abort(ctx, handle)`
- `WriteFile(ctx, path, reader)`, `WriteFileOrdinary(ctx, path, reader)`,
  `ReadFile(ctx, path)`, `Stat(ctx, path)`
  (`*FileStat{Type, Mode, UID, Realpath, ACL}`), `MkdirProtected(ctx, path)`,
  `ProtectFile(ctx, path)`, `SetPerm(ctx, path, mode)`

Credentials are injected by the caller, never logged. TLS verification is on
by default for both HTTPS and WSS; `Config.TLSConfig` applies to both. One
WebSocket session per identity is created lazily and closed with `Close`.
Each session raises the WebSocket read limit to 128 KiB as a defensive
ceiling on a single inbound message. The server's 8 KiB/64 KiB caps apply to
incoming requests and therefore do not bound outgoing replies, so app query
and list calls are bounded at the source instead, with server-side filter
and paged listing. In-flight calls that fail on transport loss are returned
wrapped in `ErrConnection` for `errors.Is`.
Concurrent first calls on one session share a single `auth.login_ex`
handshake: later callers wait for the in-flight login instead of issuing
duplicate logins on the fresh connection, which the batch reconciler's
concurrent readers rely on.
`Client.Close` is permanent: pending calls and later calls on a closed
session fail with `ErrConnection`, and a `WaitJob` poll in flight when the
client is closed returns immediately with that error instead of retrying, so
shutdown ordering does not need to cancel waits.

## Verification status

- Unit tests in `internal/truenas` exercise the contract with an httptest
  WebSocket mock server and JSON fixtures in `testdata/`: login SUCCESS and
  AUTH_ERR, version, app query/find with the server-side exact-name filter
  and bounded pagination, container_ids with alive_only, create payload
  shape and mutual exclusion, update/redeploy string-name identity and the
  direct app.update payload shape, job polling to terminal state (including
  reproduction of the legacy core.job_wait wrapper trap, which the client
  must never call), identity-aware job routing, context cancellation vs
  abort, multipart upload with transfer identity, download read flow and
  missing-file mapping, the pinned `/api/v25.10.5` route, in-flight
  connection failure wrapping, error mapping, concurrent call correlation,
  close semantics, the batch inventory paged scan with `extra.retrieve_config`
  and `custom_app` entries, `docker.status` success and error mapping, and one
  shared `auth.login_ex` handshake for concurrent first calls, `filesystem`
  metadata semantics (stat ENOENT mapping scoped to the errname, EPERM never
  mapped, put mode 384 with no append on secret writes, ordinary put without
  a mode option, empty-body create-only ProtectFile, required-metadata stat
  validation rejecting missing or corrupt gate inputs, upload failures never
  echoing the response body, mkdir 0700 with EEXIST tolerance and EPERM
  propagation).
- The write-protection flow is covered by fixture tests in `internal/reconcile`
  (pre-tighten before write, no redundant protect, missing-destination
  pre-creation ordering, chmod-not-landed refusal, ACL/symlink/non-file/
  foreign-owner refusal, trusted-parent refusals for group-writable,
  foreign-owned, symlinked, and absent parents, post-write mode gate,
  mkdir-failure refusal, ordinary targets skipping protection entirely,
  ordinary writes never relaxing a protected file, and the equal-content pass
  tightening an exposed converged destination with a stable zero-write
  follow-up) and by end-to-end entry-point tests in
  `cmd/truenas-app-reconciler` against a fake middleware that speaks the
  protection calls, including the ordinary-target and converged-exposed
  scenarios. `internal/batch` covers the secret-capable classification, and
  `internal/reconcile` plus `internal/batch` cover both write variants in
  ledger and drift accounting.
- The app and container state derivation above is source-verified against the
  pinned TS-25.10.10 middleware (`plugins/apps/ix_apps/query.py`,
  `resources.py`, `compose_utils.py`) and probed locally with Docker Compose
  v5.8.1 on synthetic throwaway containers. Live qualification of the runtime
  drift repair is complete on an authorized disposable app under operator
  authorization: a crashed container was repaired by the drift-repair
  redeploy, a deleted registration was positively confirmed absent before the
  create path recreated the app with its synthetic data preserved
  byte-for-byte, the bundled compose v2.38.1 honored `deploy.replicas` and a
  completed one-shot service, an unmanaged control app and its data were
  untouched, and every disposable resource was verified removed. Literal
  partial replica removal could not be exercised live because the supported
  remote API has no selective-removal operation, so that case is covered by
  the fixture tests and the local Compose probe.
- Exercised live against a TrueNAS SCALE 25.10.10 system
  (OS build TrueNAS-25.10.10, API current advertising v25.10.5) over strict
  TLS with an API-key identity, read-only or on an authorized disposable app:
  app-query exact-name lookup and bounded paged listing (complete listing
  without duplicate results, filters for existing and missing apps,
  `active_workloads` returned as an object), job completion status via WaitJob polling to
  terminal states, HTTPS file transfer, external Compose include transfer
  and redeploy re-read, and the corrected direct app.update payload.
- Not yet exercised: `app.update` on a STOPPED app, transfer sizes at the
  real middleware size boundary, and negative least-privilege tests for the
  scoped write path. These remain in the open items below.

## Open items (not yet exercised live)

1. Whether `app.update` on a STOPPED app leaves the config changed without
   redeploying (expected from trigger_compose logic).
2. Exact job payload shape and timing under legacy_jobs=true.
3. Transfer sizes at the real middleware size boundary.
4. Negative least-privilege tests, including whether a scoped account can
   write files through any supported non-FULL_ADMIN path (source review says
   no), and live confirmation that a batch identity without DOCKER_READ is
   refused at `docker.status`. The fake API does not model authorization
   roles, so no test exercises this path.
