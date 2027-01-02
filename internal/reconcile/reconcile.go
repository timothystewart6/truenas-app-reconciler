package reconcile

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

// AppClient is the subset of the TrueNAS middleware client the reconciler
// uses. *truenas.Client satisfies it; tests substitute an in-memory fake.
// Keeping the surface small makes the reconcile logic testable without a
// WebSocket and documents exactly which API operations a reconcile may issue.
type AppClient interface {
	FindAppByName(ctx context.Context, appName string) (*truenas.App, error)
	AppConfig(ctx context.Context, appName string) (map[string]any, error)
	CreateApp(ctx context.Context, req truenas.CreateAppRequest) (truenas.JobHandle, error)
	RedeployApp(ctx context.Context, appName string) (truenas.JobHandle, error)
	WriteFile(ctx context.Context, path string, r io.Reader) (truenas.JobHandle, error)
	// WriteFileOrdinary uploads content without requesting a mode, so the
	// middleware skips its post-write chmod: an existing file keeps its mode
	// (a protected file is never relaxed by a rewrite) and a new file lands
	// at the umask default. It is the ordinary write for managed content
	// with no evidence of secret capability.
	WriteFileOrdinary(ctx context.Context, path string, r io.Reader) (truenas.JobHandle, error)
	ReadFile(ctx context.Context, path string) (io.ReadCloser, error)
	WaitJob(ctx context.Context, h truenas.JobHandle) error
	// Stat returns filesystem metadata for a path (type, mode, realpath, ACL
	// presence) without reading its content. A missing path maps to
	// truenas.ErrNotFound.
	Stat(ctx context.Context, path string) (*truenas.FileStat, error)
	// MkdirProtected creates a directory with mode 0700 and server-side
	// chmod-error removal, so it either exists protected or not at all. An
	// already-existing path is tolerated and left unchanged.
	MkdirProtected(ctx context.Context, path string) error
	// ProtectFile writes an empty body with mode 0600 to pre-create a missing
	// destination protected, before secret content is uploaded. It creates
	// the file only when absent; existing destinations are tightened through
	// SetPerm instead, which never rewrites content.
	ProtectFile(ctx context.Context, path string) (truenas.JobHandle, error)
	// SetPerm tightens an existing destination's permissions through the
	// supported filesystem.setperm API without touching its content. It is a
	// job: the caller waits, then re-stats to confirm the mode landed.
	SetPerm(ctx context.Context, path, mode string) (truenas.JobHandle, error)
}

// compile-time proof that the real client satisfies the interface.
var _ AppClient = (*truenas.Client)(nil)

// ActionKind names a mutation a reconcile pass performed.
type ActionKind string

// The mutations the reconciler is allowed to perform. There is deliberately no
// delete, prune, stop, or start action: the reconciler never removes apps or
// data and never changes an app's intended running state.
const (
	// WriteFileAction restored the managed destination Compose file.
	WriteFileAction ActionKind = "write-file"
	// CreateAppAction created the missing custom app with the external include.
	CreateAppAction ActionKind = "create-app"
	// RedeployAction re-read the include and redeployed an owned app.
	RedeployAction ActionKind = "redeploy"
	// RepairRuntimeAction redeploys an owned app to repair runtime drift:
	// a declared service is missing or short of its declared container count,
	// or a container crashed, while the app was otherwise converged.
	RepairRuntimeAction ActionKind = "repair-runtime"
	// ProtectAction tightened the permissions of a content-converged
	// secret-capable destination with the dedicated filesystem.setperm
	// chmod. It carries no content write and no lifecycle action: the bytes
	// were already the desired ones, and only the mode changed.
	ProtectAction ActionKind = "protect"
)

// Action records one mutation performed during a reconcile.
type Action struct {
	Kind ActionKind
	App  string
	Path string
}

// Result reports the outcome of a reconcile pass. Converged is true only when
// every required mutation completed, its job reached a success terminal state,
// and the applied result was verified. A non-converged result is returned with
// an error and must not be treated as applied.
type Result struct {
	// Converged reports whether the target is fully reconciled and verified.
	Converged bool

	// Actions lists the mutations performed, in order. Empty for a no-op.
	Actions []Action

	// FinalState is the app state observed after reconciliation. Empty when
	// the app does not exist.
	FinalState truenas.AppEntryState

	// RuntimeCheckSkipped explains why the detailed runtime container
	// verification was skipped on a pass that still claims file-level
	// convergence. It is empty when the check ran or never applied, so a
	// converged outcome discloses unverified runtime coverage instead of
	// implying a detailed verification that never happened.
	RuntimeCheckSkipped string
}

// ErrDeferred identifies an apply the reconciler deliberately did not
// complete because the app is intentionally stopped: the apply is deferred
// until the app is started and a later pass redeploys it. Errors returned by
// a deferred pass wrap it, so a batch caller can report a deferral distinctly
// from a failure without parsing messages.
var ErrDeferred = errors.New("reconcile: deferred")

// stateFileSuffix is appended to the destination path to form the sidecar
// apply-state file. The reconciler owns the sidecar; operators manage only the
// Compose file itself. The suffix is reserved: no destination path may end in
// it, so one target's destination can never alias another target's apply-state
// sidecar.
const stateFileSuffix = ".reconciler-state"

// applyState is the durable record of the last reconcile pass over a target.
// It stores a revision digest of the desired Compose bytes, whether an apply
// is pending, and the bounded runtime-repair ledger, so a later invocation can
// recover from a failed or interrupted redeploy without re-creating an app
// whose runtime condition never changes. The record never contains file
// content or secrets.
type applyState struct {
	// Revision is the hex sha256 digest of the desired Compose bytes whose
	// apply was recorded.
	Revision string `json:"revision"`
	// External is the opaque non-secret external revision the acknowledged
	// apply recorded. It is empty when no external revision has been applied,
	// and it is recorded as supplied by the delivery mechanism; the reconciler
	// cannot verify that it is non-secret.
	External string `json:"external,omitempty"`
	// Pending is true from before the first mutation of an apply pass until
	// the pass has verified convergence. A pending record means the apply was
	// interrupted or unverified and must be redone.
	Pending bool `json:"pending"`
	// RuntimePending marks a pending claim whose only outstanding work is a
	// bounded runtime-repair dispatch: the managed files and the external
	// revision were already converged when the claim was staged. A later pass
	// recognizes it before the generic pending handling, so an interrupted
	// repair cannot bypass the attempt cap through the normal retry path.
	RuntimePending bool `json:"runtimePending,omitempty"`
	// RuntimeRepairs is the bounded ledger of runtime-only repair dispatches
	// spent on a desired revision.
	RuntimeRepairs runtimeRepairs `json:"runtimeRepairs,omitempty"`
}

// runtimeRepairs is the bounded runtime-repair ledger inside the apply
// record. Attempts are persisted with the pending claim before each dispatch,
// so an interrupted dispatch still spends its attempt.
type runtimeRepairs struct {
	// Revision is the digest of the desired bytes the counted attempts belong
	// to. The budget is per desired revision: a material new desired state
	// starts a new budget, and an entry keyed to a different revision never
	// counts against the current one.
	Revision string `json:"revision,omitempty"`
	// Attempts is the number of runtime-only repair dispatches spent on
	// Revision.
	Attempts int `json:"attempts"`
}

// runtimeRepairAttemptLimit is the number of runtime-only repair dispatches
// allowed per unchanged desired revision. After a pass that still observes the
// same drift, further automatic redeploys stop until the runtime is proven
// healthy, the desired state changes materially, or an operator resets the
// apply record as documented in docs/contract.md.
const runtimeRepairAttemptLimit = 3

// revisionOf returns the revision digest recorded for a set of desired bytes.
func revisionOf(desired []byte) string {
	sum := sha256.Sum256(desired)
	return hex.EncodeToString(sum[:])
}

// statePathOf returns the sidecar apply-state path for a target. It is derived
// from the validated destination path, so it inherits the target's scope.
func statePathOf(t Target) string {
	return t.Path + stateFileSuffix
}

// encodeApplyState serializes a state record.
func encodeApplyState(st applyState) ([]byte, error) {
	return json.Marshal(st)
}

// runtimeLedgerError reports why the durable runtime-repair ledger cannot be
// trusted alongside the record's claimed revision. A malformed ledger must
// never silently refill the repair budget, so callers treat a malformed ledger
// as a stop condition rather than a fresh budget.
func (st applyState) runtimeLedgerError(rev string) error {
	lr := st.RuntimeRepairs
	switch {
	case lr.Attempts < 0:
		return fmt.Errorf("negative attempt count %d", lr.Attempts)
	case lr.Attempts > runtimeRepairAttemptLimit:
		return fmt.Errorf("attempt count %d exceeds the limit %d", lr.Attempts, runtimeRepairAttemptLimit)
	case lr.Attempts > 0 && lr.Revision == "":
		return fmt.Errorf("attempt count %d without a ledger revision", lr.Attempts)
	case st.RuntimePending && (lr.Attempts == 0 || lr.Revision != rev):
		return fmt.Errorf("runtime claim with attempts %d keyed to %q, want the claimed revision %q", lr.Attempts, lr.Revision, rev)
	}
	return nil
}

// runtimeAttempts reports how many runtime-only repair dispatches the record
// shows as spent on the given desired revision. An entry keyed to a different
// revision is a stale one that does not count against this revision. A
// malformed ledger is an error and is never read as a fresh budget.
func (st applyState) runtimeAttempts(rev string) (int, error) {
	if err := st.runtimeLedgerError(rev); err != nil {
		return 0, err
	}
	if st.RuntimeRepairs.Revision != rev {
		return 0, nil
	}
	return st.RuntimeRepairs.Attempts, nil
}

// claimRecord builds the pending claim for an apply pass. An ordinary apply
// carries the existing ledger over untouched, because the ledger is cleared
// only by a verified recordApplied or replaced by a runtime dispatch claim, so
// an interrupted ordinary apply never loses the count. A runtime-repair
// dispatch replaces the ledger with the incremented budget for the claimed
// revision and marks the claim runtime-origin.
func claimRecord(st applyState, rev, external string, runtimeDispatch bool, attempts int) applyState {
	claim := applyState{Revision: rev, External: external, Pending: true, RuntimeRepairs: st.RuntimeRepairs}
	if runtimeDispatch {
		claim.RuntimePending = true
		claim.RuntimeRepairs = runtimeRepairs{Revision: rev, Attempts: attempts}
	}
	return claim
}

// runtimeExhaustedError reports a persistently unrecoverable unchanged runtime
// condition after the attempt cap. It makes no mutation claim and states the
// observed state, the reason, and the safe operator recovery.
func runtimeExhaustedError(target Target, state truenas.AppEntryState, attempts int, findings []string) error {
	return fmt.Errorf("reconcile: app %q still shows runtime drift after %d repair attempts on the unchanged desired revision and further automatic redeploys are stopped: %s. Observed state: %s. No changes were made. Recovery: deliver a material new desired revision, or reset the apply record by deleting the reconciler-owned sidecar %s with scheduling paused and no invocation active, which resets the entire apply record",
		target.AppName, attempts, strings.Join(findings, "; "), state, statePathOf(target))
}

// runtimeMalformedLedgerError reports runtime drift that cannot be dispatched
// because the durable ledger is malformed.
func runtimeMalformedLedgerError(target Target, err error) error {
	return fmt.Errorf("reconcile: app %q shows runtime drift but its durable runtime-repair ledger is malformed (%v); automatic runtime repair is stopped and no changes were made. Recovery: deliver a material new desired revision, or reset the apply record by deleting the reconciler-owned sidecar %s with scheduling paused and no invocation active",
		target.AppName, err, statePathOf(target))
}

// Reconciler repairs one app target toward a read-only desired Compose file.
// It is safe for concurrent use; reconciles whose app name or destination path
// overlap are serialized so their mutations of one app or one file cannot
// interleave, while targets that share neither run in parallel.
type Reconciler struct {
	client AppClient
	opts   Options

	mu        sync.Mutex
	appLocks  map[string]*sync.Mutex
	pathLocks map[string]*sync.Mutex
}

// New returns a Reconciler backed by client. The client is used as-is; its
// lifecycle (Close) is owned by the caller.
func New(client AppClient, opts Options) *Reconciler {
	if opts.SettleTimeout <= 0 {
		opts.SettleTimeout = DefaultSettleTimeout
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPollInterval
	}
	return &Reconciler{
		client:    client,
		opts:      opts,
		appLocks:  map[string]*sync.Mutex{},
		pathLocks: map[string]*sync.Mutex{},
	}
}

// lockExclusive acquires the exclusion locks for a target and returns their
// release function. Two targets conflict when they share an app name (their
// create, redeploy, and settle all act on one app) or any managed destination
// path (their file and state writes and the state they read all act on those
// paths). It acquires the app lock first, then the managed destination paths in
// sorted order, so conflicting targets serialize, targets that share neither
// run in parallel, and no lock cycle can form even when two targets manage the
// same set of paths in different declaration orders. The locks bound in-process
// concurrency only; cross-process exclusion is the caller's scheduling
// guarantee, because the middleware exposes no exclusive-create or
// compare-and-swap primitive.
func (r *Reconciler) lockExclusive(t Target) func() {
	releaseApp := r.acquireKey(r.appLocks, t.AppName)
	paths := make([]string, 0, len(t.Files)+1)
	paths = append(paths, t.Path)
	for _, mf := range t.Files {
		paths = append(paths, mf.Path)
	}
	sort.Strings(paths)
	releases := make([]func(), 0, len(paths))
	for _, p := range paths {
		releases = append(releases, r.acquireKey(r.pathLocks, p))
	}
	return func() {
		for i := len(releases) - 1; i >= 0; i-- {
			releases[i]()
		}
		releaseApp()
	}
}

// acquireKey returns the release function for the per-key mutex.
func (r *Reconciler) acquireKey(locks map[string]*sync.Mutex, key string) func() {
	r.mu.Lock()
	mu, ok := locks[key]
	if !ok {
		mu = &sync.Mutex{}
		locks[key] = mu
	}
	r.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// Reconcile drives one app target toward its desired state: the Compose file,
// every additional managed file, and the acknowledged external revision. It
// validates the target, reads the actual files, apply state, and app state,
// performs only the mutations needed to converge, waits for each native job,
// and verifies the applied result before recording it. The desired bytes are
// treated as strictly read-only.
func (r *Reconciler) Reconcile(ctx context.Context, target Target, desired []byte) (Result, error) {
	if err := target.Validate(r.opts); err != nil {
		return Result{}, err
	}
	release := r.lockExclusive(target)
	defer release()

	res := Result{}

	// 1. Determine the file state for the Compose file and every additional
	// managed file before touching anything. A read that fails for any reason
	// other than "not found" is treated as unknown and aborts: a failed read
	// never proves a path is absent or safe to overwrite.
	drifted, err := r.driftedFiles(ctx, target, desired)
	if err != nil {
		return Result{}, err
	}
	needWrite := len(drifted) > 0

	// 2. Read the durable apply state. A missing record means this target has
	// never been applied by the reconciler. An unparseable record cannot prove
	// anything and is treated as an uncertain (pending) apply, because a prior
	// pass may have been interrupted mid-write. Any other read failure is
	// unknown and aborts.
	rev := revisionOf(desired)
	st, stateExists, err := r.readApplyState(ctx, target)
	if err != nil {
		return Result{}, err
	}
	// The desired external revision is only meaningful once delivery is
	// acknowledged, and an acknowledgment without a revision is an incomplete
	// signal. Until both are present the reconciler treats the external revision
	// as unchanged, so a periodic run carrying an unacknowledged or incomplete
	// revision stays a no-op while converged instead of redeploying for a change
	// it cannot yet confirm. A revision that matches the recorded one is also
	// unchanged, so an already-applied revision is never re-applied. Together
	// these keep absent, stale, and mismatched signals from triggering an apply.
	desiredExternal := st.External
	if target.External.Delivered && target.External.Revision != "" {
		desiredExternal = target.External.Revision
	}
	externalChanged := desiredExternal != st.External

	// applied: a verified pass already recorded this exact revision and external
	// revision. uncertain: a pending or corrupt record cannot prove convergence,
	// so the apply must be redone. stale: a verified pass recorded different
	// desired state, so the current state is not known to be applied.
	applied := stateExists && !st.Pending && st.Revision == rev && st.External == desiredExternal
	uncertain := st.Pending
	stale := stateExists && !st.Pending && !applied

	// 3. Determine the app registration.
	app, err := r.client.FindAppByName(ctx, target.AppName)
	if err != nil && !errors.Is(err, truenas.ErrNotFound) {
		return Result{}, fmt.Errorf("reconcile: look up app %q: %w", target.AppName, err)
	}

	if app == nil {
		// Missing registration: verify the protection of any content-converged
		// secret-capable file first (fail closed before the claim), then claim
		// the apply, restore the files first so the include resolves at deploy
		// time, and create the app with the external include. The create deploy
		// applies the current bytes, so the applied record is written only
		// after the create verifies and settles.
		protectActions, err := r.protectConvergedFiles(ctx, target, drifted)
		if err != nil {
			return Result{}, err
		}
		if err := r.writeApplyState(ctx, target, claimRecord(st, rev, desiredExternal, false, 0)); err != nil {
			return Result{}, err
		}
		res.Actions = append(res.Actions, protectActions...)
		if needWrite {
			actions, err := r.writeDrifted(ctx, target, drifted)
			if err != nil {
				return Result{}, err
			}
			res.Actions = append(res.Actions, actions...)
		}
		createdState, err := r.createAndVerify(ctx, target)
		if err != nil {
			return Result{}, err
		}
		res.Actions = append(res.Actions, Action{Kind: CreateAppAction, App: target.AppName, Path: target.Path})
		if err := r.recordApplied(ctx, target, rev, desiredExternal); err != nil {
			return Result{}, err
		}
		res.Converged = true
		res.FinalState = createdState
		return res, nil
	}

	// 4. Existing app: resolve any transitional state left by an earlier
	// interrupted run before deciding, so a pending deploy is not stacked on.
	settledApp, err := r.settle(ctx, target.AppName)
	if err != nil {
		return Result{}, err
	}
	settled := settledApp.State
	res.FinalState = settled

	// 5. Ownership: only reconcile an app that already references the declared
	// destination path. An app that exists but points elsewhere is ambiguous and
	// is refused rather than taken over.
	owned, err := r.owned(ctx, target)
	if err != nil {
		return Result{}, err
	}
	if !owned {
		return Result{}, fmt.Errorf("reconcile: app %q exists but does not reference destination %q; refusing to take over an ambiguous app", target.AppName, target.Path)
	}

	// 5a. Content-converged secret-capable destinations must still be
	// protected. Drift detection is content-only, so a mode changed
	// out-of-band on a converged destination is visible only here: exposed
	// destinations are tightened with setperm (no content write, no
	// lifecycle action) and missing evidence fails the pass closed before
	// any other mutation. Already-protected destinations cost one Stat and
	// keep the pass a zero-write no-op.
	protectActions, err := r.protectConvergedFiles(ctx, target, drifted)
	if err != nil {
		return res, err
	}
	res.Actions = append(res.Actions, protectActions...)

	// 5b. Runtime drift detection for an app that would otherwise be a no-op.
	// The declared services come from the desired Compose document, and the
	// actual containers come from the settled app entry's active workloads,
	// which the middleware derives from the live containers (see drift.go).
	// The check is deliberately narrow: it runs only for a RUNNING or CRASHED
	// app that reports containers and only when the document parses inside
	// the verified subset. A stopped app is never judged, because removing
	// every container of an app is indistinguishable from an operator stop at
	// the API level and the reconciler never starts a stopped app. A skipped
	// check is reported as skipped, never read as verified convergence.
	coverage := r.runtimeDrift(desired, settledApp)
	runtimeRepair := coverage.Judged && len(coverage.Findings) > 0

	// A healthy app whose detailed runtime coverage was skipped discloses the
	// skip on the result, so the converged outcome never implies a detailed
	// verification that did not happen. A deliberately stopped app is an
	// intentional state, not skipped verification, and its state is visible
	// in FinalState instead.
	if settled == truenas.AppStateRunning && !coverage.Judged && coverage.Skipped != "" {
		res.RuntimeCheckSkipped = coverage.Skipped
	}

	// runtimeOnly marks a pass whose only possible work is runtime repair: no
	// file drift, no external change, and no pending or stale apply. Changed
	// input and interrupted applies recover through the ordinary apply path
	// and are never bound by the runtime budget.
	runtimeOnly := !needWrite && !externalChanged && !uncertain && !stale

	// 5c. Recognize a valid runtime-origin pending claim before the generic
	// pending handling, so an interrupted or failed repair resumes under the
	// attempt cap instead of retrying without bound through the normal path.
	if st.Pending && st.RuntimePending && st.Revision == rev && st.External == desiredExternal && !needWrite && !externalChanged {
		return r.resumeRuntimeRepair(ctx, target, rev, desiredExternal, settledApp, coverage, st, res)
	}

	// 5d. Fail closed on an explicitly unhealthy native state the runtime
	// comparison did not judge. A pass with nothing else to do against a
	// CRASHED app and no judged drift findings reports a failure with an
	// actionable diagnostic and makes no write and no redeploy: the reconciler
	// never claims runtime convergence of a known unhealthy state.
	if runtimeOnly && settled == truenas.AppStateCrashed && !runtimeRepair {
		reason := coverage.Skipped
		if reason == "" {
			reason = fmt.Sprintf("the app reports state %q but its containers show no drift", settled)
		}
		return res, fmt.Errorf("reconcile: app %q is CRASHED and runtime coverage was not judged (%s); refusing to claim convergence and making no changes. Inspect the app's containers, and provide a desired Compose document inside the supported subset so a later pass can judge and repair it", target.AppName, reason)
	}

	// replayPending marks a generic pending claim for exactly the current
	// desired revision and external revision with converged inputs: the only
	// outstanding obligation is confirming the previously claimed apply. When
	// judged runtime drift is present, that drift is the sole concrete reason
	// for an additional redeploy, so the replay is charged to the per-revision
	// budget like any other runtime dispatch, no matter that the pending
	// record's provenance is ordinary.
	replayPending := st.Pending && !st.RuntimePending && st.Revision == rev && st.External == desiredExternal && !needWrite && !externalChanged

	// 5e. Bound runtime dispatches: a persistently unrecoverable unchanged
	// runtime condition stops further automatic redeploys once the cap is
	// reached, and a malformed ledger fails closed the same way instead of
	// silently refilling the budget. The bound covers a runtime-only pass and
	// a generic pending replay with current inputs alike, so an ordinary apply
	// interruption or a legacy sidecar cannot re-arm an unbounded loop. A
	// genuinely necessary ordinary apply (changed desired or external state,
	// file drift, or a missing registration) is never bound by the budget, and
	// a pending replay without judged drift keeps its confirmation retry,
	// because a healthy observation alone does not prove the claimed
	// configuration change was loaded.
	var repairAttempts int
	if runtimeRepair && !needWrite && !externalChanged && (runtimeOnly || replayPending) {
		attempts, err := st.runtimeAttempts(rev)
		if err != nil {
			return res, runtimeMalformedLedgerError(target, err)
		}
		if attempts >= runtimeRepairAttemptLimit {
			return res, runtimeExhaustedError(target, settled, attempts, coverage.Findings)
		}
		repairAttempts = attempts
	}

	// 6. A verified-applied revision and external revision with converged files
	// and no runtime drift is a true no-op: no mutation and no state write.
	if applied && !needWrite && !runtimeRepair {
		res.Converged = true
		return res, nil
	}

	// 7. Apply pass. Claim the apply before the first mutation so an
	// interruption after any mutation leaves a durable pending record that a
	// later pass recovers from. A runtime-repair dispatch, including a generic
	// pending replay charged to the budget, increments and persists its budget
	// before the redeploy, so a claim write failure never dispatches and an
	// interrupted dispatch still spends its attempt.
	runtimeDispatch := runtimeRepair && !needWrite && !externalChanged && (runtimeOnly || replayPending)
	claim := claimRecord(st, rev, desiredExternal, runtimeDispatch, repairAttempts+1)
	if err := r.writeApplyState(ctx, target, claim); err != nil {
		return Result{}, err
	}

	// 8. Repair file drift. A stopped app is left stopped: the restored files
	// take effect on their next start, and the reconciler never starts an app
	// the operator intentionally stopped.
	if needWrite {
		actions, err := r.writeDrifted(ctx, target, drifted)
		if err != nil {
			return Result{}, err
		}
		res.Actions = append(res.Actions, actions...)
	}

	// 9. Redeploy so the app re-reads the include and picks up any acknowledged
	// external revision. It is required when a managed file changed in this
	// pass, when an acknowledged external revision differs from the recorded
	// one, or when the durable record shows the apply was not verified: a
	// pending or stale record means a failed or interrupted redeploy must be
	// retried even when the file bytes already converged. A converged target
	// with no apply record and no external change is adopted by recording the
	// revision without a redundant redeploy, because no mutation was ever
	// claimed for it.
	//
	// An operator-stopped app is never started, stopped, or redeployed. When a
	// redeploy is required but the app is stopped, the apply is deferred: the
	// managed files (if any) were already restored above and take effect at the
	// next start, but the revision is deliberately not recorded as applied,
	// because that would claim running containers carry a state they never
	// received. The pending claim from step 7 stays staged, so a later pass
	// completes the redeploy and records the apply once the app is running.
	// Steady-state converged targets remain no-ops.
	needRedeploy := needWrite || externalChanged || uncertain || stale || runtimeRepair
	if needRedeploy && settled == truenas.AppStateStopped {
		return res, fmt.Errorf("%w: app %q is operator-stopped; the pending apply is deferred until the app is started and a later pass redeploys it", ErrDeferred, target.AppName)
	}
	if needRedeploy {
		finalApp, err := r.redeployAndVerify(ctx, target)
		if err != nil {
			return Result{}, err
		}
		if runtimeRepair {
			// The redeploy was triggered by runtime drift, so recovery is only
			// claimed once the live containers actually match the declared
			// services. A redeploy that settles but leaves the drift in place
			// is a failed repair: the runtime-origin pending claim and its
			// spent attempt stay staged, a later pass resumes it under the
			// cap, and the findings are reported verbatim.
			if findings := runtimeDriftFindings(coverage.Expected, finalApp.Workloads.ContainerDetails); len(findings) > 0 {
				return res, fmt.Errorf("reconcile: app %q still shows runtime drift after redeploy: %s", target.AppName, strings.Join(findings, "; "))
			}
		}
		// The repair kind names a redeploy whose only trigger was runtime
		// drift; an apply that also restores files, applies an external
		// revision, or retries a pending claim stays a plain redeploy.
		kind := RedeployAction
		if runtimeRepair && !needWrite && !externalChanged && !uncertain && !stale {
			kind = RepairRuntimeAction
		}
		res.Actions = append(res.Actions, Action{Kind: kind, App: target.AppName, Path: target.Path})
		res.FinalState = finalApp.State
	}

	// 10. Record the revision and external revision as applied only after every
	// mutation and job has completed and verified. A failure to record leaves
	// the pending claim in place so the next pass retries instead of reporting a
	// false no-op.
	if err := r.recordApplied(ctx, target, rev, desiredExternal); err != nil {
		return Result{}, err
	}

	res.Converged = true
	return res, nil
}

// readApplyState reads the target's durable apply-state record. It reports
// whether a record exists; an unparseable record is returned as a pending apply
// with an empty revision, because an interrupted state write cannot prove
// convergence. Any other read failure is returned as an error.
func (r *Reconciler) readApplyState(ctx context.Context, target Target) (applyState, bool, error) {
	rc, err := r.client.ReadFile(ctx, statePathOf(target))
	if err != nil {
		if errors.Is(err, truenas.ErrNotFound) {
			return applyState{}, false, nil
		}
		return applyState{}, false, fmt.Errorf("reconcile: read apply state %q: %w", statePathOf(target), err)
	}
	defer rc.Close()
	data, err := io.ReadAll(rc)
	if err != nil {
		return applyState{}, false, fmt.Errorf("reconcile: read apply state %q: %w", statePathOf(target), err)
	}
	var st applyState
	if err := json.Unmarshal(data, &st); err != nil {
		// Corrupt or truncated record: treat as an uncertain apply so the next
		// pass re-applies rather than trusting an unverifiable record.
		return applyState{Pending: true}, true, nil
	}
	return st, true, nil
}

// writeApplyState writes the target's apply-state record and verifies it by
// read-back, so a claimed apply survives an interruption.
func (r *Reconciler) writeApplyState(ctx context.Context, target Target, st applyState) error {
	data, err := encodeApplyState(st)
	if err != nil {
		return fmt.Errorf("reconcile: encode apply state: %w", err)
	}
	// The apply-state sidecar is an ordinary file: a revision digest and
	// ledger record, never secret content, so it takes the ordinary write
	// path that never changes a mode.
	return r.writeVerified(ctx, statePathOf(target), data, false)
}

// recordApplied writes the final applied record for a verified revision and
// the acknowledged external revision it was applied against.
func (r *Reconciler) recordApplied(ctx context.Context, target Target, rev string, external string) error {
	return r.writeApplyState(ctx, target, applyState{Revision: rev, External: external})
}

// fileState reports whether the destination file is missing or differs from
// desired. It returns ErrNotFound propagated only through fileMissing; any
// other read failure is returned as an error so the caller aborts.
func (r *Reconciler) fileState(ctx context.Context, path string, desired []byte) (missing, drift bool, err error) {
	rc, err := r.client.ReadFile(ctx, path)
	if err != nil {
		if errors.Is(err, truenas.ErrNotFound) {
			return true, false, nil
		}
		return false, false, fmt.Errorf("reconcile: read destination %q: %w", path, err)
	}
	defer rc.Close()
	actual, err := io.ReadAll(rc)
	if err != nil {
		return false, false, fmt.Errorf("reconcile: read destination %q: %w", path, err)
	}
	return false, !bytes.Equal(actual, desired), nil
}

// managedFiles returns the full set of files the reconciler owns for a target:
// the desired Compose file at Path, followed by every additional managed file.
// The Compose file is always present and reconciled; a target with no extra
// managed files yields the single-Compose-file set, preserving prior behavior.
func (t Target) managedFiles(desired []byte) []ManagedFile {
	files := make([]ManagedFile, 0, len(t.Files)+1)
	files = append(files, ManagedFile{Path: t.Path, Content: desired, SecretCapable: t.SecretCapable})
	files = append(files, t.Files...)
	return files
}

// driftedFiles reports which of the target's managed files are missing or
// differ from their desired content, in declaration order. A read that fails
// for any reason other than not-found is returned as an error so the caller
// aborts; a failed read never proves a file is absent or safe to overwrite.
func (r *Reconciler) driftedFiles(ctx context.Context, target Target, desired []byte) ([]ManagedFile, error) {
	var drifted []ManagedFile
	for _, mf := range target.managedFiles(desired) {
		missing, drift, err := r.fileState(ctx, mf.Path, mf.Content)
		if err != nil {
			return nil, err
		}
		if missing || drift {
			drifted = append(drifted, mf)
		}
	}
	return drifted, nil
}

// writeDrifted restores each drifted managed file, verifying every write by
// read-back, and returns one action per file for the result record. It writes
// only files declared as managed; externally managed files, including secret
// files, are never touched here.
func (r *Reconciler) writeDrifted(ctx context.Context, target Target, drifted []ManagedFile) ([]Action, error) {
	var actions []Action
	for _, mf := range drifted {
		if err := r.writeVerified(ctx, mf.Path, mf.Content, mf.SecretCapable); err != nil {
			return nil, err
		}
		actions = append(actions, Action{Kind: WriteFileAction, App: target.AppName, Path: mf.Path})
	}
	return actions, nil
}

// writeVerified writes content to path, waits for the native job, and
// confirms the bytes landed by reading them back rather than trusting the job
// result. secretCapable selects the flow: a secret-capable destination is
// protected before the upload (trusted parent, verified ownership, protected
// mode) and Stat-verified again after it, because rendered Compose can
// contain resolved secret bytes; an ordinary destination takes the ordinary
// write, which requests no mode and therefore never changes one (see
// docs/contract.md). Both flows verify the read-back.
func (r *Reconciler) writeVerified(ctx context.Context, path string, content []byte, secretCapable bool) error {
	if secretCapable {
		if err := r.protectDestination(ctx, path); err != nil {
			return err
		}
	}
	var (
		job truenas.JobHandle
		err error
	)
	if secretCapable {
		job, err = r.client.WriteFile(ctx, path, bytes.NewReader(content))
	} else {
		job, err = r.client.WriteFileOrdinary(ctx, path, bytes.NewReader(content))
	}
	if err != nil {
		return fmt.Errorf("reconcile: write %q: %w", path, err)
	}
	if err := r.client.WaitJob(ctx, job); err != nil {
		return fmt.Errorf("reconcile: write %q: %w", path, err)
	}
	rc, err := r.client.ReadFile(ctx, path)
	if err != nil {
		return fmt.Errorf("reconcile: verify %q: %w", path, err)
	}
	defer rc.Close()
	actual, err := io.ReadAll(rc)
	if err != nil {
		return fmt.Errorf("reconcile: verify %q: %w", path, err)
	}
	if !bytes.Equal(actual, content) {
		return fmt.Errorf("reconcile: %q did not converge after write", path)
	}
	if secretCapable {
		return r.verifyPrivate(ctx, path)
	}
	return nil
}

// protectDestination establishes a destination protected from the first byte
// of secret content before WriteFile uploads it. The middleware's filesystem
// .put creates new files at 0666&~umask and applies the requested mode only
// after the body is on disk (verified against TS-25.10.10; see
// docs/contract.md), so a plain write can never be mode-atomic. An existing
// destination is Stat-verified and, when its POSIX mode exposes bits beyond
// the owner, pre-tightened with the dedicated filesystem.setperm chmod — a
// pre-write permission change that never touches content — before any
// payload is uploaded. A missing destination gets its parent directory
// pre-created at 0700 and an empty-body protected file pre-created, so the
// only window in which the path can be world-readable carries no secret
// bytes. Every fail-closed check aborts before content leaves the process.
func (r *Reconciler) protectDestination(ctx context.Context, path string) error {
	st, err := r.client.Stat(ctx, path)
	if err != nil {
		if errors.Is(err, truenas.ErrNotFound) {
			return r.protectMissingDestination(ctx, path)
		}
		return fmt.Errorf("reconcile: stat destination %q before write: %w", path, err)
	}
	if err := checkDestStat(path, st); err != nil {
		return err
	}
	if err := r.checkParent(ctx, path); err != nil {
		return err
	}
	if st.Mode&0o077 == 0 {
		return nil
	}
	// The trusted-parent gate above must hold for the setperm as well as the
	// upload: the mode change is a secret-capable mutation too.
	if err := r.tightenToPrivate(ctx, path, "destination"); err != nil {
		return err
	}
	return nil
}

// tightenToPrivate applies the owner-only POSIX mode to an existing
// secret-capable destination through the dedicated filesystem.setperm chmod,
// which never touches content, and Stat-verifies the landed mode so a chmod
// that did not land fails the pass instead of reporting success. stripacl is
// never requested, so a non-trivial ACL fails the call closed. noun selects
// the caller's diagnostic wording ("destination" or "converged destination").
// Every caller must have passed the trusted-parent gate first: the
// setperm-before-content argument only holds while no non-root process can
// interpose with the directory the destination lives in.
func (r *Reconciler) tightenToPrivate(ctx context.Context, destPath, noun string) error {
	job, err := r.client.SetPerm(ctx, destPath, "0600")
	if err != nil {
		return fmt.Errorf("reconcile: protect %s %q: %w", noun, destPath, err)
	}
	if err := r.client.WaitJob(ctx, job); err != nil {
		return fmt.Errorf("reconcile: protect %s %q: %w", noun, destPath, err)
	}
	st, err := r.client.Stat(ctx, destPath)
	if err != nil {
		return fmt.Errorf("reconcile: stat %s %q after protect: %w", noun, destPath, err)
	}
	if err := checkDestStat(destPath, st); err != nil {
		return err
	}
	if st.Mode&0o077 != 0 {
		return fmt.Errorf("reconcile: %s %q did not converge to a protected mode", noun, destPath)
	}
	return nil
}

// protectMissingDestination pre-creates a missing destination protected: the
// parent directory at 0700 (an existing directory keeps its mode), the parent
// Stat-gated as trusted before any mutation, and the file itself as an empty
// body at mode 0600, verified before any content is uploaded.
func (r *Reconciler) protectMissingDestination(ctx context.Context, destPath string) error {
	if err := r.client.MkdirProtected(ctx, path.Dir(destPath)); err != nil {
		return fmt.Errorf("reconcile: pre-create destination directory for %q: %w", destPath, err)
	}
	if err := r.checkParent(ctx, destPath); err != nil {
		return err
	}
	job, err := r.client.ProtectFile(ctx, destPath)
	if err != nil {
		return fmt.Errorf("reconcile: pre-create protected destination %q: %w", destPath, err)
	}
	if err := r.client.WaitJob(ctx, job); err != nil {
		return fmt.Errorf("reconcile: pre-create protected destination %q: %w", destPath, err)
	}
	st, err := r.client.Stat(ctx, destPath)
	if err != nil {
		return fmt.Errorf("reconcile: stat pre-created destination %q: %w", destPath, err)
	}
	if err := checkDestStat(destPath, st); err != nil {
		return err
	}
	if st.Mode&0o077 != 0 {
		return fmt.Errorf("reconcile: pre-created destination %q did not converge to a protected mode; refusing to upload content", destPath)
	}
	return nil
}

// checkDestStat rejects destinations the protection policy cannot trust:
// anything that is not a regular file, any path whose realpath differs from
// the requested path (symlink indirection), any entry not owned by root
// (TrueNAS middleware file operations run as root, so a foreign owner means
// the ownership evidence contradicts the expected write path), and any entry
// carrying an extended ACL, where POSIX mode alone is not a reliable boundary
// and no ACL-stripping is ever requested.
func checkDestStat(path string, st *truenas.FileStat) error {
	if st.Type != "FILE" {
		return fmt.Errorf("reconcile: destination %q is not a regular file; refusing to write", path)
	}
	if st.Realpath != path {
		return fmt.Errorf("reconcile: destination %q resolves elsewhere (symlink indirection); refusing to write", path)
	}
	if st.UID != 0 {
		return fmt.Errorf("reconcile: destination %q is not root-owned (uid %d); refusing to rely on foreign ownership", path, st.UID)
	}
	if st.ACL {
		return fmt.Errorf("reconcile: destination %q carries an extended ACL; refusing to rely on POSIX mode alone", path)
	}
	return nil
}

// checkParent Stats the destination's parent directory and applies the
// trusted-parent gate before any secret-capable mutation. Every protection
// branch relies on the parent: the empty pre-create keeps the middleware's
// new-file window free of secret bytes only while no non-root process can
// reach into the directory, and both setperm tightening paths (pre-write and
// converged-pass) only hold while the parent cannot interpose with the
// metadata change. A parent that is not a directory,
// resolves by realpath elsewhere (a symlinked parent, which the file-level
// realpath check cannot see because middleware stat reports the requested
// absolute path for regular files), is not root-owned, carries an extended
// ACL, or is group- or other-writable, fails the pass closed. Newly created
// parents are 0700 root-owned by MkdirProtected; existing 0755 root app
// directories pass. The gate bounds, not closes, the race: the stat and the
// put are separate calls, and the residual window stays inside the root
// trust boundary (see docs/contract.md).
func (r *Reconciler) checkParent(ctx context.Context, destPath string) error {
	parent := path.Dir(destPath)
	st, err := r.client.Stat(ctx, parent)
	if err != nil {
		return fmt.Errorf("reconcile: stat parent directory of %q: %w", destPath, err)
	}
	if err := checkTrustedParent(parent, st); err != nil {
		return err
	}
	return nil
}

// checkTrustedParent rejects parent directories the protection policy cannot
// trust. The checks are the directory analog of checkDestStat plus the
// writable-by-others bound: mode 0755 passes, 0775 and 0777 fail.
func checkTrustedParent(parent string, st *truenas.FileStat) error {
	if st.Type != "DIRECTORY" {
		return fmt.Errorf("reconcile: parent directory %q is not a directory; refusing to write", parent)
	}
	if st.Realpath != parent {
		return fmt.Errorf("reconcile: parent directory %q resolves elsewhere (symlinked parent); refusing to write", parent)
	}
	if st.UID != 0 {
		return fmt.Errorf("reconcile: parent directory %q is not root-owned (uid %d); refusing to rely on a foreign parent", parent, st.UID)
	}
	if st.ACL {
		return fmt.Errorf("reconcile: parent directory %q carries an extended ACL; refusing to rely on POSIX mode alone", parent)
	}
	if st.Mode&0o022 != 0 {
		return fmt.Errorf("reconcile: parent directory %q is group- or other-writable (mode %03o); refusing to write", parent, st.Mode)
	}
	return nil
}

// verifyPrivate confirms a written destination ended as a regular, root-owned,
// realpath-canonical, ACL-free file with a protected POSIX mode, so a
// post-write chmod that failed to land fails the pass instead of leaving
// secret bytes world-readable. The Stat reply itself is required-metadata
// validated by the client before any of these gates read it.
func (r *Reconciler) verifyPrivate(ctx context.Context, path string) error {
	st, err := r.client.Stat(ctx, path)
	if err != nil {
		return fmt.Errorf("reconcile: stat written destination %q: %w", path, err)
	}
	if err := checkDestStat(path, st); err != nil {
		return err
	}
	if st.Mode&0o077 != 0 {
		return fmt.Errorf("reconcile: destination %q is not protected after write", path)
	}
	return nil
}

// protectConvergedFiles verifies the protection of every secret-capable
// managed file whose content already matches the desired state. Drift
// detection is content-only, so a mode changed out-of-band on a converged
// destination is invisible to it; this pass closes that hole on every run.
// An exposed destination is tightened with the dedicated filesystem.setperm
// chmod (no content write, no lifecycle action); missing evidence, a
// refusal, or a mode that does not land fails the pass closed before any
// other mutation. Drifted and missing files are skipped: their writes carry
// the full protection flow. A destination that is already protected costs
// one Stat and yields no action, so a converged target stays a zero-write
// no-op and a stable follow-up records nothing.
func (r *Reconciler) protectConvergedFiles(ctx context.Context, target Target, drifted []ManagedFile) ([]Action, error) {
	driftedPaths := make(map[string]bool, len(drifted))
	for _, mf := range drifted {
		driftedPaths[mf.Path] = true
	}
	var actions []Action
	check := func(mf ManagedFile) error {
		if !mf.SecretCapable || driftedPaths[mf.Path] {
			return nil
		}
		tightened, err := r.protectEqualFile(ctx, mf.Path)
		if err != nil {
			return err
		}
		if tightened {
			actions = append(actions, Action{Kind: ProtectAction, App: target.AppName, Path: mf.Path})
		}
		return nil
	}
	if err := check(ManagedFile{Path: target.Path, SecretCapable: target.SecretCapable}); err != nil {
		return nil, err
	}
	for _, mf := range target.Files {
		if err := check(mf); err != nil {
			return nil, err
		}
	}
	return actions, nil
}

// protectEqualFile verifies one content-converged secret-capable destination
// is still protected, tightening it with setperm when its mode exposes bits
// beyond the owner, after the same trusted-parent gate every other
// secret-capable mutation passes. It returns whether a tightening was
// performed. Any stat failure is unknown state and fails closed, including a
// path that vanished after its content was just observed to match: a
// concurrent change is not evidence of anything.
func (r *Reconciler) protectEqualFile(ctx context.Context, destPath string) (bool, error) {
	st, err := r.client.Stat(ctx, destPath)
	if err != nil {
		return false, fmt.Errorf("reconcile: stat converged destination %q: %w", destPath, err)
	}
	if err := checkDestStat(destPath, st); err != nil {
		return false, err
	}
	if st.Mode&0o077 == 0 {
		return false, nil
	}
	// The tightening setperm is a secret-capable mutation and passes the same
	// trusted-parent gate as every other one before it runs.
	if err := r.checkParent(ctx, destPath); err != nil {
		return false, err
	}
	if err := r.tightenToPrivate(ctx, destPath, "converged destination"); err != nil {
		return false, err
	}
	return true, nil
}

// createAndVerify creates the missing custom app with the external include,
// confirms the registration references the destination path, and confirms the
// app settled afterward. A create whose app settles CRASHED is a failed apply:
// it returns an actionable error so the caller does not record the revision as
// applied and a later pass retries it, matching the redeploy policy. A stopped
// settle is not a failure; the app was never operator-stopped and nothing is
// redeployed for it here.
func (r *Reconciler) createAndVerify(ctx context.Context, target Target) (truenas.AppEntryState, error) {
	req := truenas.CreateAppRequest{
		Name:          target.AppName,
		ComposeConfig: map[string]any{"services": map[string]any{}},
		Include:       []string{target.Path},
		Train:         "stable",
		Version:       "latest",
	}
	job, err := r.client.CreateApp(ctx, req)
	if err != nil {
		return "", fmt.Errorf("reconcile: create app %q: %w", target.AppName, err)
	}
	if err := r.client.WaitJob(ctx, job); err != nil {
		return "", fmt.Errorf("reconcile: create app %q: %w", target.AppName, err)
	}
	// Verify the registration exists and references the destination.
	owned, err := r.owned(ctx, target)
	if err != nil {
		return "", fmt.Errorf("reconcile: verify app %q after create: %w", target.AppName, err)
	}
	if !owned {
		return "", fmt.Errorf("reconcile: app %q was created but does not reference destination %q", target.AppName, target.Path)
	}
	// Wait for the deploy to leave a transitional state.
	app, err := r.settle(ctx, target.AppName)
	if err != nil {
		return "", fmt.Errorf("reconcile: app %q did not settle after create: %w", target.AppName, err)
	}
	state := app.State
	if state == truenas.AppStateCrashed {
		return "", fmt.Errorf("reconcile: app %q settled CRASHED after create; the apply was not recorded and a later pass retries it", target.AppName)
	}
	return state, nil
}

// redeployAndVerify redeploys the app so it re-reads the restored include, and
// confirms the app settled afterward, returning the settled app entry so the
// caller can verify runtime state. A redeploy that settles CRASHED is a
// failed apply: it returns an actionable error so the caller does not record
// the revision as applied and a later pass retries it.
func (r *Reconciler) redeployAndVerify(ctx context.Context, target Target) (*truenas.App, error) {
	job, err := r.client.RedeployApp(ctx, target.AppName)
	if err != nil {
		return nil, fmt.Errorf("reconcile: redeploy app %q: %w", target.AppName, err)
	}
	if err := r.client.WaitJob(ctx, job); err != nil {
		return nil, fmt.Errorf("reconcile: redeploy app %q: %w", target.AppName, err)
	}
	app, err := r.settle(ctx, target.AppName)
	if err != nil {
		return nil, fmt.Errorf("reconcile: app %q did not settle after redeploy: %w", target.AppName, err)
	}
	if app.State == truenas.AppStateCrashed {
		return nil, fmt.Errorf("reconcile: app %q settled CRASHED after redeploy; the apply was not recorded and a later pass retries it", target.AppName)
	}
	return app, nil
}

// settle waits for an app to reach a settled state (RUNNING, STOPPED, or
// CRASHED), bounded by the settle timeout. It returns the settled app entry,
// whose active workloads carry the live container state, or an error if the
// app remains transitional, which the reconciler treats as an uncertain apply
// it will not mutate on top of.
func (r *Reconciler) settle(ctx context.Context, appName string) (*truenas.App, error) {
	deadline := time.Now().Add(r.opts.SettleTimeout)
	for {
		app, err := r.client.FindAppByName(ctx, appName)
		if err != nil {
			return nil, fmt.Errorf("reconcile: settle app %q: %w", appName, err)
		}
		switch app.State {
		case truenas.AppStateRunning, truenas.AppStateStopped, truenas.AppStateCrashed:
			return app, nil
		case truenas.AppStateDeploying, truenas.AppStateStopping:
			// Transitional; keep waiting.
		default:
			return app, nil
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("reconcile: app %q remained in state %q past the settle timeout", appName, app.State)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(r.opts.PollInterval):
		}
	}
}

// runtimeCoverage reports what the runtime drift check could judge for a
// settled app.
type runtimeCoverage struct {
	// Judged is true when the comparison ran; Findings is then complete for
	// the declared services.
	Judged bool
	// Expected is the parsed set of declared services and container counts.
	// Only meaningful when Judged.
	Expected []expectedService
	// Findings are the drift discrepancies. Only meaningful when Judged.
	Findings []string
	// Skipped explains why the check could not judge the app. Empty when
	// Judged. A skipped check must never be read as verified convergence.
	Skipped string
}

// runtimeDrift compares the settled app's live containers with the services
// the desired Compose document declares. It never mutates. A check that does
// not apply is reported as skipped with a reason, never as an empty result:
// the caller distinguishes a judged app from one whose coverage was skipped,
// so an unjudged unhealthy app fails closed and a healthy app discloses the
// skip instead of implying detailed verification.
func (r *Reconciler) runtimeDrift(desired []byte, app *truenas.App) runtimeCoverage {
	if app.State != truenas.AppStateRunning && app.State != truenas.AppStateCrashed {
		return runtimeCoverage{Skipped: fmt.Sprintf("the app is in state %q, which the drift check never judges", app.State)}
	}
	if len(app.Workloads.ContainerDetails) == 0 {
		// A RUNNING app always reports at least one container under the
		// verified middleware semantics, so an empty container set means the
		// reply shape is not one the detector understands and it refuses to
		// judge rather than declare everything missing.
		return runtimeCoverage{Skipped: "the app reports no live containers"}
	}
	expected, err := parseExpectedServices(desired)
	if err != nil {
		// Indeterminate: the document uses constructs outside the verified
		// subset, so the expected service set cannot be established without
		// guessing. Skipping defers repair; it never mutates.
		return runtimeCoverage{Skipped: "the desired Compose document is outside the supported subset"}
	}
	return runtimeCoverage{Judged: true, Expected: expected, Findings: runtimeDriftFindings(expected, app.Workloads.ContainerDetails)}
}

// resumeRuntimeRepair resumes a runtime-origin pending claim: an interrupted
// or failed runtime-repair dispatch whose managed files and external revision
// were already converged when the claim was staged. It runs before the
// generic pending handling, so the attempt cap cannot be bypassed through the
// normal retry path. A proven-healthy runtime clears the claim and the ledger
// without a redeploy. Remaining drift spends one more attempt only within the
// cap, persisting the incremented claim before the dispatch. A pass that
// cannot judge the runtime neither clears the ledger nor spends an attempt and
// reports that the claim could not be verified.
func (r *Reconciler) resumeRuntimeRepair(ctx context.Context, target Target, rev, desiredExternal string, settledApp *truenas.App, coverage runtimeCoverage, st applyState, res Result) (Result, error) {
	if !coverage.Judged {
		return res, fmt.Errorf("reconcile: app %q has an interrupted runtime-repair claim that this pass cannot judge (%s); no changes were made, no attempt was spent, and the claim is kept for a later pass or operator review", target.AppName, coverage.Skipped)
	}
	if len(coverage.Findings) == 0 {
		if settledApp.State == truenas.AppStateCrashed {
			return res, fmt.Errorf("reconcile: app %q reports state CRASHED but its containers show no drift; refusing to claim convergence and making no changes", target.AppName)
		}
		// Proof of health: the settled runtime matches every declared service,
		// so the interrupted repair's outcome is proven converged. Recording
		// the apply clears the claim and the ledger.
		if err := r.recordApplied(ctx, target, rev, desiredExternal); err != nil {
			return res, err
		}
		res.Converged = true
		return res, nil
	}
	attempts, err := st.runtimeAttempts(rev)
	if err != nil {
		return res, runtimeMalformedLedgerError(target, err)
	}
	if attempts >= runtimeRepairAttemptLimit {
		return res, runtimeExhaustedError(target, settledApp.State, attempts, coverage.Findings)
	}
	// Persist the incremented claim before dispatching, so an interrupted
	// dispatch still spends its attempt.
	claim := applyState{Revision: rev, External: desiredExternal, Pending: true, RuntimePending: true, RuntimeRepairs: runtimeRepairs{Revision: rev, Attempts: attempts + 1}}
	if err := r.writeApplyState(ctx, target, claim); err != nil {
		return res, err
	}
	finalApp, err := r.redeployAndVerify(ctx, target)
	if err != nil {
		return res, err
	}
	if findings := runtimeDriftFindings(coverage.Expected, finalApp.Workloads.ContainerDetails); len(findings) > 0 {
		return res, fmt.Errorf("reconcile: app %q still shows runtime drift after redeploy: %s", target.AppName, strings.Join(findings, "; "))
	}
	if err := r.recordApplied(ctx, target, rev, desiredExternal); err != nil {
		return res, err
	}
	res.Actions = append(res.Actions, Action{Kind: RepairRuntimeAction, App: target.AppName, Path: target.Path})
	res.Converged = true
	res.FinalState = finalApp.State
	return res, nil
}

// owned reports whether the app's stored configuration already references the
// destination path, which is the reconciler's ownership signal.
func (r *Reconciler) owned(ctx context.Context, target Target) (bool, error) {
	cfg, err := r.client.AppConfig(ctx, target.AppName)
	if err != nil {
		return false, fmt.Errorf("reconcile: read app config %q: %w", target.AppName, err)
	}
	return configReferencesPath(cfg, target.Path), nil
}

// StoredConfigReferencesPath reports whether a stored Compose configuration
// references the given destination path through its top-level Compose include
// list. It is the same bounded ownership check Reconcile runs through
// app.config, exposed so a batch caller can make the ownership decision from
// an inventory entry's retrieved registration config before issuing per-app
// work. The authoritative check still runs on every pass against app.config,
// so a stale inventory can only refuse work, never take one over.
func StoredConfigReferencesPath(cfg map[string]any, dest string) bool {
	return configReferencesPath(cfg, dest)
}

// configReferencesPath reports whether a stored Compose document references
// the given destination path through its top-level Compose include list.
// app.config returns the stored compose document verbatim: for custom apps
// the middleware unwraps custom_compose_config at create time and stores the
// raw dict, so include sits at the TOP LEVEL of the reply (source-verified
// against TS-25.10.10; see docs/contract.md). The check is bounded to that
// single field: a path that merely appears elsewhere in the document (a
// label, an environment value, a volume, a comment) or under any other key
// is not mistaken for an include and cannot cause a false-positive takeover.
// Shapes the supported contract does not prove, including the app.create
// request envelope (a custom_compose_config wrapper) and scalar or
// string-form includes, are not owned; the reconciler refuses them as
// ambiguous rather than guessing. The include is matched as a complete,
// canonicalized dataset path, so a shape mismatch fails safe by refusing the
// app rather than taking it over.
func configReferencesPath(cfg map[string]any, target string) bool {
	include, ok := cfg["include"]
	if !ok {
		return false
	}
	return includeReferencesPath(include, target)
}

// includeReferencesPath reports whether a Compose include value references the
// destination path. The include is a list of dataset paths, matched as
// complete canonicalized paths. Both the []any shape produced by JSON decoding
// and a native []string shape are accepted.
func includeReferencesPath(include any, target string) bool {
	switch list := include.(type) {
	case []any:
		for _, item := range list {
			if s, ok := item.(string); ok && pathsEqual(s, target) {
				return true
			}
		}
	case []string:
		for _, s := range list {
			if pathsEqual(s, target) {
				return true
			}
		}
	}
	return false
}

// pathsEqual compares two dataset paths after canonicalization.
func pathsEqual(a, b string) bool {
	return path.Clean(a) == path.Clean(b)
}
