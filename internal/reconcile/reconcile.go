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
	ReadFile(ctx context.Context, path string) (io.ReadCloser, error)
	WaitJob(ctx context.Context, h truenas.JobHandle) error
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
}

// stateFileSuffix is appended to the destination path to form the sidecar
// apply-state file. The reconciler owns the sidecar; operators manage only the
// Compose file itself. The suffix is reserved: no destination path may end in
// it, so one target's destination can never alias another target's apply-state
// sidecar.
const stateFileSuffix = ".reconciler-state"

// applyState is the durable record of the last reconcile pass over a target.
// It stores a revision digest of the desired Compose bytes and whether an
// apply is pending, so a later invocation can recover from a failed or
// interrupted redeploy. The record never contains file content or secrets.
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
}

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
		// Missing registration: claim the apply, restore the files first so the
		// include resolves at deploy time, then create the app with the external
		// include. The create deploy applies the current bytes, so the applied
		// record is written only after the create verifies and settles.
		if err := r.writeApplyState(ctx, target, applyState{Revision: rev, External: desiredExternal, Pending: true}); err != nil {
			return Result{}, err
		}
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

	// 5b. Runtime drift detection for an app that would otherwise be a no-op.
	// The declared services come from the desired Compose document, and the
	// actual containers come from the settled app entry's active workloads,
	// which the middleware derives from the live containers (see drift.go).
	// The check is deliberately narrow: it runs only for a RUNNING or CRASHED
	// app on an otherwise converged path, only when the document parses inside
	// the verified subset, and only when the app reports containers. A STOPPED
	// app is never judged, because removing every container of an app is
	// indistinguishable from an operator stop at the API level and the
	// reconciler never starts a stopped app. An indeterminate document or an
	// app reporting no containers skips the check rather than guessing.
	expected, runtimeFindings, err := r.runtimeDrift(desired, settledApp)
	if err != nil {
		return Result{}, err
	}
	runtimeRepair := len(runtimeFindings) > 0

	// 6. A verified-applied revision and external revision with converged files
	// and no runtime drift is a true no-op: no mutation and no state write.
	if applied && !needWrite && !runtimeRepair {
		res.Converged = true
		return res, nil
	}

	// 7. Apply pass. Claim the apply before the first mutation so an
	// interruption after any mutation leaves a durable pending record that a
	// later pass recovers from.
	if err := r.writeApplyState(ctx, target, applyState{Revision: rev, External: desiredExternal, Pending: true}); err != nil {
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
		return res, fmt.Errorf("reconcile: app %q is operator-stopped; the pending apply is deferred until the app is started and a later pass redeploys it", target.AppName)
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
			// is a failed repair: the pending claim stays staged and a later
			// pass retries it, and the findings are reported verbatim.
			if findings := runtimeDriftFindings(expected, finalApp.Workloads.ContainerDetails); len(findings) > 0 {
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
	return r.writeVerified(ctx, statePathOf(target), data)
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
	files = append(files, ManagedFile{Path: t.Path, Content: desired})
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
		if err := r.writeVerified(ctx, mf.Path, mf.Content); err != nil {
			return nil, err
		}
		actions = append(actions, Action{Kind: WriteFileAction, App: target.AppName, Path: mf.Path})
	}
	return actions, nil
}

// writeVerified writes content to path, waits for the native job, and confirms
// the bytes landed by reading them back rather than trusting the job result.
func (r *Reconciler) writeVerified(ctx context.Context, path string, content []byte) error {
	job, err := r.client.WriteFile(ctx, path, bytes.NewReader(content))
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
	return nil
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

// runtimeDrift compares the settled app's live containers with the services
// the desired Compose document declares. It returns the expected services and
// any findings; both are empty when the check does not apply, which is the
// case for an app that is not RUNNING or CRASHED, a document outside the
// verified subset, or an app that reports no containers. A RUNNING app always
// reports at least one container under the verified middleware semantics, so
// an empty container set means the reply shape is not one the detector
// understands and it refuses to judge rather than declare everything missing.
func (r *Reconciler) runtimeDrift(desired []byte, app *truenas.App) ([]expectedService, []string, error) {
	if app.State != truenas.AppStateRunning && app.State != truenas.AppStateCrashed {
		return nil, nil, nil
	}
	if len(app.Workloads.ContainerDetails) == 0 {
		return nil, nil, nil
	}
	expected, err := parseExpectedServices(desired)
	if err != nil {
		// Indeterminate: the document uses constructs outside the verified
		// subset, so the expected service set cannot be established. Skipping
		// the check defers repair; it never mutates or reports convergence of
		// a state that was never judged.
		return nil, nil, nil
	}
	return expected, runtimeDriftFindings(expected, app.Workloads.ContainerDetails), nil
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
