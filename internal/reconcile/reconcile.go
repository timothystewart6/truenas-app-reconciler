package reconcile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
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

// Reconciler repairs one app target toward a read-only desired Compose file.
// It is safe for concurrent use; reconciles for the same target are serialized
// so overlapping mutations of one target cannot interleave.
type Reconciler struct {
	client AppClient
	opts   Options

	mu    sync.Mutex
	locks map[string]*sync.Mutex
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
		client: client,
		opts:   opts,
		locks:  map[string]*sync.Mutex{},
	}
}

// targetKey returns the lock key for a target.
func targetKey(t Target) string {
	return t.AppName + "\x00" + t.Path
}

// lock acquires the per-target mutex and returns its release function.
func (r *Reconciler) lock(t Target) func() {
	key := targetKey(t)
	r.mu.Lock()
	mu, ok := r.locks[key]
	if !ok {
		mu = &sync.Mutex{}
		r.locks[key] = mu
	}
	r.mu.Unlock()
	mu.Lock()
	return mu.Unlock
}

// Reconcile drives one app target toward the desired Compose file. It validates
// the target, reads the actual file and app state, performs only the mutations
// needed to converge, waits for each native job, and verifies the applied
// result. The desired bytes are treated as strictly read-only.
func (r *Reconciler) Reconcile(ctx context.Context, target Target, desired []byte) (Result, error) {
	if err := target.validate(r.opts); err != nil {
		return Result{}, err
	}
	release := r.lock(target)
	defer release()

	res := Result{}

	// 1. Determine the file state before touching anything. A read that fails
	// for any reason other than "not found" is treated as unknown and aborts:
	// a failed read never proves a path is absent or safe to overwrite.
	fileMissing, fileDrift, err := r.fileState(ctx, target.Path, desired)
	if err != nil {
		return Result{}, err
	}
	needWrite := fileMissing || fileDrift

	// 2. Determine the app registration.
	app, err := r.client.FindAppByName(ctx, target.AppName)
	if err != nil && !errors.Is(err, truenas.ErrNotFound) {
		return Result{}, fmt.Errorf("reconcile: look up app %q: %w", target.AppName, err)
	}

	if app == nil {
		// Missing registration: restore the file first so the include resolves
		// at deploy time, then create the app with the external include.
		if needWrite {
			if err := r.writeAndVerify(ctx, target, desired); err != nil {
				return Result{}, err
			}
			res.Actions = append(res.Actions, Action{Kind: WriteFileAction, App: target.AppName, Path: target.Path})
		}
		createdState, err := r.createAndVerify(ctx, target)
		if err != nil {
			return Result{}, err
		}
		res.Actions = append(res.Actions, Action{Kind: CreateAppAction, App: target.AppName, Path: target.Path})
		res.Converged = true
		res.FinalState = createdState
		return res, nil
	}

	// 3. Existing app: resolve any transitional state left by an earlier
	// interrupted run before deciding, so a pending deploy is not stacked on.
	settled, err := r.settle(ctx, target.AppName)
	if err != nil {
		return Result{}, err
	}
	res.FinalState = settled

	// 4. Ownership: only reconcile an app that already references the declared
	// destination path. An app that exists but points elsewhere is ambiguous and
	// is refused rather than taken over.
	owned, err := r.owned(ctx, target)
	if err != nil {
		return Result{}, err
	}
	if !owned {
		return Result{}, fmt.Errorf("reconcile: app %q exists but does not reference destination %q; refusing to take over an ambiguous app", target.AppName, target.Path)
	}

	// 5. Repair file drift. A stopped app is left stopped: the restored file
	// takes effect on its next start, and the reconciler never starts an app
	// the operator intentionally stopped.
	if needWrite {
		if err := r.writeAndVerify(ctx, target, desired); err != nil {
			return Result{}, err
		}
		res.Actions = append(res.Actions, Action{Kind: WriteFileAction, App: target.AppName, Path: target.Path})

		if settled != truenas.AppStateStopped {
			if err := r.redeployAndVerify(ctx, target); err != nil {
				return Result{}, err
			}
			res.Actions = append(res.Actions, Action{Kind: RedeployAction, App: target.AppName, Path: target.Path})
			if state, err := r.client.FindAppByName(ctx, target.AppName); err == nil {
				res.FinalState = state.State
			}
		}
	}

	res.Converged = true
	return res, nil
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

// writeAndVerify writes the desired file and confirms the write landed by
// reading it back. It returns the job handle so callers can record the action.
func (r *Reconciler) writeAndVerify(ctx context.Context, target Target, desired []byte) error {
	job, err := r.client.WriteFile(ctx, target.Path, bytes.NewReader(desired))
	if err != nil {
		return fmt.Errorf("reconcile: write destination %q: %w", target.Path, err)
	}
	if err := r.client.WaitJob(ctx, job); err != nil {
		return fmt.Errorf("reconcile: write destination %q: %w", target.Path, err)
	}
	// Verify by reading the content back rather than trusting the job result.
	rc, err := r.client.ReadFile(ctx, target.Path)
	if err != nil {
		return fmt.Errorf("reconcile: verify destination %q: %w", target.Path, err)
	}
	defer rc.Close()
	actual, err := io.ReadAll(rc)
	if err != nil {
		return fmt.Errorf("reconcile: verify destination %q: %w", target.Path, err)
	}
	if !bytes.Equal(actual, desired) {
		return fmt.Errorf("reconcile: destination %q did not converge after write", target.Path)
	}
	return nil
}

// createAndVerify creates the missing custom app with the external include and
// confirms the registration references the destination path.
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
	state, err := r.settle(ctx, target.AppName)
	if err != nil {
		return "", fmt.Errorf("reconcile: app %q did not settle after create: %w", target.AppName, err)
	}
	return state, nil
}

// redeployAndVerify redeploys the app so it re-reads the restored include, and
// confirms the app settled afterward.
func (r *Reconciler) redeployAndVerify(ctx context.Context, target Target) error {
	job, err := r.client.RedeployApp(ctx, target.AppName)
	if err != nil {
		return fmt.Errorf("reconcile: redeploy app %q: %w", target.AppName, err)
	}
	if err := r.client.WaitJob(ctx, job); err != nil {
		return fmt.Errorf("reconcile: redeploy app %q: %w", target.AppName, err)
	}
	if _, err := r.settle(ctx, target.AppName); err != nil {
		return fmt.Errorf("reconcile: app %q did not settle after redeploy: %w", target.AppName, err)
	}
	return nil
}

// settle waits for an app to reach a settled state (RUNNING, STOPPED, or
// CRASHED), bounded by the settle timeout. It returns the settled state or an
// error if the app remains transitional, which the reconciler treats as an
// uncertain apply it will not mutate on top of.
func (r *Reconciler) settle(ctx context.Context, appName string) (truenas.AppEntryState, error) {
	deadline := time.Now().Add(r.opts.SettleTimeout)
	for {
		app, err := r.client.FindAppByName(ctx, appName)
		if err != nil {
			return "", fmt.Errorf("reconcile: settle app %q: %w", appName, err)
		}
		switch app.State {
		case truenas.AppStateRunning, truenas.AppStateStopped, truenas.AppStateCrashed:
			return app.State, nil
		case truenas.AppStateDeploying, truenas.AppStateStopping:
			// Transitional; keep waiting.
		default:
			return app.State, nil
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("reconcile: app %q remained in state %q past the settle timeout", appName, app.State)
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(r.opts.PollInterval):
		}
	}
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

// configReferencesPath reports whether a stored app config references the given
// path. It checks the standard custom_compose_config.include location first and
// falls back to a scan for the path as a complete string value anywhere in the
// config, so an ownership signal is not missed when the config is stored under
// a different key. The exact app.config shape is source-derived; live
// qualification confirms it.
func configReferencesPath(cfg map[string]any, target string) bool {
	if v, ok := cfg["custom_compose_config"]; ok {
		if m, ok := v.(map[string]any); ok {
			if include, ok := m["include"]; ok {
				if list, ok := include.([]any); ok {
					for _, item := range list {
						if s, ok := item.(string); ok && pathsEqual(s, target) {
							return true
						}
					}
				}
			}
		}
	}
	return configContainsPath(cfg, target)
}

// configContainsPath scans a decoded config for the target path as a complete
// string value.
func configContainsPath(v any, target string) bool {
	switch node := v.(type) {
	case string:
		return pathsEqual(node, target)
	case map[string]any:
		for _, child := range node {
			if configContainsPath(child, target) {
				return true
			}
		}
	case []any:
		for _, child := range node {
			if configContainsPath(child, target) {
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
