package batch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/timothystewart6/truenas-app-reconciler/internal/reconcile"
	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

// Client is the inventory-capable client surface a batch run needs on top of
// the reconcile core's AppClient. *truenas.Client satisfies it; tests
// substitute an in-memory fake.
type Client interface {
	reconcile.AppClient
	// DockerStatus reports the Docker service state. The batch requires
	// RUNNING before it infers that a discovered app is missing.
	DockerStatus(ctx context.Context) (string, error)
	// Inventory returns the paged app inventory with registration config.
	Inventory(ctx context.Context) ([]truenas.InventoryEntry, error)
}

// compile-time proof that the real client satisfies the batch surface.
var _ Client = (*truenas.Client)(nil)

// DefaultReaders bounds how many per-app reconcile passes (their file and
// state reads) run at once. Mutations are serialized across the whole batch
// regardless of this bound.
const DefaultReaders = 4

// Options configures a batch Run.
type Options struct {
	// Readers bounds concurrent per-app passes. Zero or fewer uses
	// DefaultReaders.
	Readers int
}

// Status classifies one app outcome of a batch run.
type Status string

// The statuses a batch app outcome can carry. There is deliberately no
// deleted or pruned status: the batch never removes apps or data.
const (
	// StatusConverged is a no-op pass: the app already matches the desired
	// state. Unchanged detail stays out of the outcome log and is counted in
	// the summary.
	StatusConverged Status = "converged"
	// StatusApplied reconciled the app with at least one verified mutation.
	StatusApplied Status = "applied"
	// StatusDeferred did not complete because the app is intentionally
	// stopped; a later pass redeploys it once the app is started.
	StatusDeferred Status = "deferred"
	// StatusFailed failed against TrueNAS. Independent app failures never
	// stop the rest of the batch.
	StatusFailed Status = "failed"
	// StatusRejected is a per-app input or ownership rejection decided before
	// any mutation of that app: malformed or empty desired YAML, an invalid
	// app name, a catalog app, or an ambiguous ownership mismatch. The app's
	// last good file is untouched.
	StatusRejected Status = "rejected"
	// StatusUnattempted was never issued because the run stopped on
	// a preflight abort, cancellation, or a machine-wide failure.
	StatusUnattempted Status = "unattempted"
)

// Outcome is the classified result for one app.
type Outcome struct {
	// App is the TrueNAS app name.
	App string
	// Path is the managed destination Compose path.
	Path string
	// Status classifies the outcome.
	Status Status
	// Actions lists the mutations performed, in order. Empty unless Applied.
	Actions []reconcile.Action
	// FinalState is the app state observed after reconciliation.
	FinalState truenas.AppEntryState
	// RuntimeCheckSkipped discloses a skipped detailed runtime check on an
	// otherwise converged pass.
	RuntimeCheckSkipped string
	// Err carries the failure, deferral, or rejection reason.
	Err error
}

// Result is the one aggregate outcome of a batch run. Outcomes are in sorted
// app-name order, one per discovered or rejected app.
type Result struct {
	// Outcomes lists every app outcome, sorted by app name.
	Outcomes []Outcome
	// Elapsed is the wall time of the batch run.
	Elapsed time.Duration
}

// Counts reports how many outcomes carry each status.
func (r Result) Counts() map[Status]int {
	counts := map[Status]int{}
	for _, o := range r.Outcomes {
		counts[o.Status]++
	}
	return counts
}

// Outstanding reports whether any app is not converged or applied: an
// outstanding deferral, failure, rejection, or unattempted app keeps the
// batch from being a clean convergence.
func (r Result) Outstanding() bool {
	for _, o := range r.Outcomes {
		if o.Status != StatusConverged && o.Status != StatusApplied {
			return true
		}
	}
	return false
}

// dockerStateRunning is the only Docker service state under which an app
// inventory can be trusted for absence inference.
const dockerStateRunning = "RUNNING"

// Run executes one batch invocation over an offline Discovery. It fails as a
// whole, before any mutation, when the Docker service is not RUNNING or the
// inventory or authentication is unreliable, because an empty or short
// inventory from an unhealthy Docker service must never be read as missing
// apps. Every discovered app is recorded unattempted on such an abort, so the
// one aggregate outcome always accounts for the whole discovered set.
//
// Each accepted app runs through the ordinary reconcile core with its own
// fresh observation (missing confirmation, settle, post-mutation refresh, and
// the authoritative app.config ownership check), so per-app decisions and the
// durable pending-claim semantics are unchanged. Up to Options.Readers apps
// are read concurrently while every mutation dispatch is serialized across
// the batch. An independent app failure never stops the batch; cancellation
// and machine-wide failures (authentication or connection loss) stop issuing
// new work and mark the remaining apps unattempted.
func Run(ctx context.Context, client Client, disc Discovery, recOpts reconcile.Options, opts Options) (Result, error) {
	start := time.Now()
	if opts.Readers <= 0 {
		opts.Readers = DefaultReaders
	}
	result := Result{}
	// Rejected apps are decided offline, before any TrueNAS call.
	for _, rej := range disc.Rejected {
		result.Outcomes = append(result.Outcomes, Outcome{
			App:    rej.Name,
			Status: StatusRejected,
			Err:    rej.Err,
		})
	}
	if len(disc.Targets) == 0 {
		sortOutcomes(result.Outcomes)
		result.Elapsed = time.Since(start)
		return result, nil
	}

	// The inventory is only meaningful when the Docker service is RUNNING:
	// the middleware's app.query answers an empty list when its Docker state
	// validation fails, so checking the service state first is what makes a
	// missing-app inference safe. An unreliable Docker state, an inventory
	// failure, or an authentication failure aborts before any mutation, and
	// every discovered app is recorded unattempted so the aggregate counts
	// still represent the whole discovered set.
	status, err := client.DockerStatus(ctx)
	if err != nil {
		return abortBeforeWork(result, disc.Targets, fmt.Errorf("docker service status: %w", err), start)
	}
	if status != dockerStateRunning {
		return abortBeforeWork(result, disc.Targets, fmt.Errorf("docker service state is %q, not RUNNING; the app inventory is unreliable, so the batch aborts before any change instead of inferring missing apps", status), start)
	}
	inventory, err := client.Inventory(ctx)
	if err != nil {
		return abortBeforeWork(result, disc.Targets, fmt.Errorf("app inventory: %w", err), start)
	}
	index := make(map[string]truenas.InventoryEntry, len(inventory))
	for _, entry := range inventory {
		index[entry.Name] = entry
	}

	// Preflight from the inventory: refuse catalog apps and ambiguous
	// ownership before issuing per-app work. The core still re-checks
	// ownership authoritatively through app.config on every pass, so a stale
	// inventory can only refuse work, never take one over. A discovered app
	// absent from a RUNNING-docker inventory is genuinely missing and takes
	// the create path.
	var work []DiscoveredTarget
	for _, dt := range disc.Targets {
		entry, exists := index[dt.Target.AppName]
		if exists && !entry.CustomApp {
			result.Outcomes = append(result.Outcomes, Outcome{
				App:    dt.Target.AppName,
				Path:   dt.Target.Path,
				Status: StatusRejected,
				Err:    fmt.Errorf("batch: app %q exists as a catalog (non-custom) app; refusing to reconcile it", dt.Target.AppName),
			})
			continue
		}
		if exists && !reconcile.StoredConfigReferencesPath(entry.Config, dt.Target.Path) {
			result.Outcomes = append(result.Outcomes, Outcome{
				App:    dt.Target.AppName,
				Path:   dt.Target.Path,
				Status: StatusRejected,
				Err:    fmt.Errorf("batch: app %q exists but its registration does not reference destination %q; refusing to take over an ambiguous app", dt.Target.AppName, dt.Target.Path),
			})
			continue
		}
		work = append(work, dt)
	}

	// Run the accepted apps through the ordinary core. Mutations are
	// serialized across the batch by the gate; reads (including the core's
	// file, state, and app-state observations) run in at most Readers
	// concurrent passes.
	reconciler := reconcile.New(&mutationGate{inner: client}, recOpts)
	var (
		mu         sync.Mutex
		machineErr error
		wg         sync.WaitGroup
	)
	record := func(o Outcome) {
		mu.Lock()
		result.Outcomes = append(result.Outcomes, o)
		mu.Unlock()
	}
	outcomeCh := make(chan Outcome)
	collectDone := make(chan struct{})
	go func() {
		for o := range outcomeCh {
			record(o)
		}
		close(collectDone)
	}()
	sem := make(chan struct{}, opts.Readers)
	for _, dt := range work {
		mu.Lock()
		stopped := machineErr != nil || ctx.Err() != nil
		mu.Unlock()
		if stopped {
			record(unattemptedOutcome(dt, &mu, &machineErr, ctx))
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(dt DiscoveredTarget) {
			defer wg.Done()
			defer func() { <-sem }()
			outcomeCh <- outcomeFor(ctx, reconciler, dt, &mu, &machineErr)
		}(dt)
	}
	wg.Wait()
	close(outcomeCh)
	<-collectDone
	sortOutcomes(result.Outcomes)
	result.Elapsed = time.Since(start)
	mu.Lock()
	err = machineErr
	mu.Unlock()
	return result, err
}

// abortBeforeWork handles a preflight guard abort: no work has started and no
// mutation has been issued. It records one unattempted outcome per discovered
// app so the aggregate counts and the summary account for every discovered app
// exactly once, preserves the rejections already recorded, and returns the
// abort as the run error.
func abortBeforeWork(result Result, targets []DiscoveredTarget, cause error, start time.Time) (Result, error) {
	for _, dt := range targets {
		result.Outcomes = append(result.Outcomes, Outcome{
			App:    dt.Target.AppName,
			Path:   dt.Target.Path,
			Status: StatusUnattempted,
			Err:    fmt.Errorf("the batch aborted before any work: %w", cause),
		})
	}
	sortOutcomes(result.Outcomes)
	result.Elapsed = time.Since(start)
	return result, fmt.Errorf("batch: %w", cause)
}

// unattemptedOutcome marks an app the run never issued because the run had
// already stopped on cancellation or a machine-wide failure.
func unattemptedOutcome(dt DiscoveredTarget, mu *sync.Mutex, machineErr *error, ctx context.Context) Outcome {
	mu.Lock()
	defer mu.Unlock()
	if ctx.Err() != nil {
		return Outcome{App: dt.Target.AppName, Path: dt.Target.Path, Status: StatusUnattempted, Err: ctx.Err()}
	}
	if *machineErr != nil {
		return Outcome{App: dt.Target.AppName, Path: dt.Target.Path, Status: StatusUnattempted, Err: fmt.Errorf("the run stopped on a machine-wide failure: %w", *machineErr)}
	}
	return Outcome{App: dt.Target.AppName, Path: dt.Target.Path, Status: StatusUnattempted}
}

// outcomeFor runs one app pass and classifies its outcome, recording a
// machine-wide failure (authentication or connection loss) so the dispatcher
// stops issuing new work.
func outcomeFor(ctx context.Context, reconciler *reconcile.Reconciler, dt DiscoveredTarget, mu *sync.Mutex, machineErr *error) Outcome {
	out := Outcome{App: dt.Target.AppName, Path: dt.Target.Path}
	if ctx.Err() != nil {
		out.Status = StatusUnattempted
		out.Err = ctx.Err()
		return out
	}
	mu.Lock()
	machine := *machineErr != nil
	mu.Unlock()
	if machine {
		out.Status = StatusUnattempted
		out.Err = fmt.Errorf("the run stopped on a machine-wide failure: %w", *machineErr)
		return out
	}
	res, err := reconciler.Reconcile(ctx, dt.Target, dt.Desired)
	out.FinalState = res.FinalState
	out.RuntimeCheckSkipped = res.RuntimeCheckSkipped
	switch {
	case err == nil && len(res.Actions) == 0:
		out.Status = StatusConverged
	case err == nil:
		out.Status = StatusApplied
		out.Actions = res.Actions
	case errors.Is(err, reconcile.ErrDeferred):
		out.Status = StatusDeferred
		out.Err = err
	case errors.Is(err, truenas.ErrUnauthorized), errors.Is(err, truenas.ErrConnection):
		out.Status = StatusFailed
		out.Err = err
		mu.Lock()
		if *machineErr == nil {
			*machineErr = err
		}
		mu.Unlock()
	default:
		out.Status = StatusFailed
		out.Err = err
	}
	return out
}

// sortOutcomes orders outcomes by app name for a stable, readable log.
func sortOutcomes(outcomes []Outcome) {
	for i := 1; i < len(outcomes); i++ {
		for j := i; j > 0 && outcomes[j].App < outcomes[j-1].App; j-- {
			outcomes[j], outcomes[j-1] = outcomes[j-1], outcomes[j]
		}
	}
}

// mutationGate serializes every mutation dispatch across the batch: only one
// write, create, or redeploy is in flight at a time, and the gate holds the
// dispatch until its native job settles, so heavy operations never pile onto
// one TrueNAS machine. Reads pass through untouched, which is what lets the
// bounded reader pool observe apps concurrently. The core still calls
// WaitJob after each dispatch; on an already-settled job that is a single
// cheap poll.
type mutationGate struct {
	inner Client
	mu    sync.Mutex
}

var _ reconcile.AppClient = (*mutationGate)(nil)

func (g *mutationGate) FindAppByName(ctx context.Context, appName string) (*truenas.App, error) {
	return g.inner.FindAppByName(ctx, appName)
}

func (g *mutationGate) AppConfig(ctx context.Context, appName string) (map[string]any, error) {
	return g.inner.AppConfig(ctx, appName)
}

func (g *mutationGate) ReadFile(ctx context.Context, path string) (io.ReadCloser, error) {
	return g.inner.ReadFile(ctx, path)
}

func (g *mutationGate) WaitJob(ctx context.Context, h truenas.JobHandle) error {
	return g.inner.WaitJob(ctx, h)
}

func (g *mutationGate) WriteFile(ctx context.Context, path string, r io.Reader) (truenas.JobHandle, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dispatchAndWait(ctx, func() (truenas.JobHandle, error) { return g.inner.WriteFile(ctx, path, r) })
}

func (g *mutationGate) WriteFileOrdinary(ctx context.Context, path string, r io.Reader) (truenas.JobHandle, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dispatchAndWait(ctx, func() (truenas.JobHandle, error) { return g.inner.WriteFileOrdinary(ctx, path, r) })
}

func (g *mutationGate) ProtectFile(ctx context.Context, path string) (truenas.JobHandle, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dispatchAndWait(ctx, func() (truenas.JobHandle, error) { return g.inner.ProtectFile(ctx, path) })
}

func (g *mutationGate) SetPerm(ctx context.Context, path, mode string) (truenas.JobHandle, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dispatchAndWait(ctx, func() (truenas.JobHandle, error) {
		return g.inner.SetPerm(ctx, path, mode)
	})
}

// MkdirProtected is a synchronous middleware call (no job), so the gate
// serializes it directly instead of dispatching a job handle.
func (g *mutationGate) MkdirProtected(ctx context.Context, path string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inner.MkdirProtected(ctx, path)
}

// Stat is a read: it passes through untouched, like the other reads.
func (g *mutationGate) Stat(ctx context.Context, path string) (*truenas.FileStat, error) {
	return g.inner.Stat(ctx, path)
}

func (g *mutationGate) CreateApp(ctx context.Context, req truenas.CreateAppRequest) (truenas.JobHandle, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dispatchAndWait(ctx, func() (truenas.JobHandle, error) { return g.inner.CreateApp(ctx, req) })
}

func (g *mutationGate) RedeployApp(ctx context.Context, appName string) (truenas.JobHandle, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dispatchAndWait(ctx, func() (truenas.JobHandle, error) { return g.inner.RedeployApp(ctx, appName) })
}

// dispatchAndWait dispatches one mutation and holds the caller's lock until
// the native job settles, so no second mutation dispatches before the first
// completes. A dispatch or wait failure is returned to the core, which
// reports it as a per-app failure and leaves the durable claim recoverable.
func (g *mutationGate) dispatchAndWait(ctx context.Context, dispatch func() (truenas.JobHandle, error)) (truenas.JobHandle, error) {
	job, err := dispatch()
	if err != nil {
		return job, err
	}
	if err := g.inner.WaitJob(ctx, job); err != nil {
		return job, err
	}
	return job, nil
}
