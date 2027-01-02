package batch

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

// fakeBatchClient is an in-memory Client that reproduces the batch-relevant
// semantics of the middleware: an app table with custom-app status and
// stored config, a file table, auto-succeeding jobs, call recording with
// concurrency tracking, and failure injection. It is test-only.
type fakeBatchClient struct {
	mu    sync.Mutex
	apps  map[string]*fakeBatchApp
	files map[string][]byte
	calls []string

	// dockerStatus is the Docker service state reported by DockerStatus.
	dockerStatus string
	// dockerErr, when set, is returned by DockerStatus.
	dockerErr error
	// inventoryErr, when set, is returned by Inventory.
	inventoryErr error
	// inventoryOverride, when non-nil, replaces the derived inventory.
	inventoryOverride []truenas.InventoryEntry

	// dispatchErrs maps a WriteFile destination path to an error returned by
	// the dispatch (a per-app failure).
	dispatchErrs map[string]error
	// unauthorized, when set, makes FindAppByName fail with ErrUnauthorized,
	// reproducing a machine-wide authentication failure.
	unauthorized bool
	// queryErrs maps an app name to an error returned by FindAppByName.
	queryErrs map[string]error

	// mutationDelay is slept inside each mutation dispatch, before the job
	// handle returns, to exercise the serialization gate.
	mutationDelay time.Duration
	// waitDelay is slept by WaitJob.
	waitDelay time.Duration

	// dispatchInFlight and maxDispatch track concurrent mutation dispatches.
	dispatchInFlight int
	maxDispatch      int
	// allInFlight and maxAll track every client call in flight.
	allInFlight int
	maxAll      int

	// dispatchArrived, when non-nil, is signaled when a mutation dispatch
	// starts, so tests can synchronize with the first mutation.
	dispatchArrived chan struct{}
	// blockWrites, when present for a destination path, blocks that write
	// dispatch until the channel is closed or the context is done.
	blockWrites map[string]chan struct{}
	// blockCreates, when present for an app name, blocks that app's create
	// dispatch until the channel is closed or the context is done, so a test
	// can interrupt a run after the app's files are uploaded but before the
	// registration completes.
	blockCreates map[string]chan struct{}
	// createArrived, when non-nil, is signaled when a blocked create dispatch
	// starts.
	createArrived chan struct{}
	// redeployContainers, when non-nil, replaces an app's live containers on
	// a successful redeploy, modeling compose up reconciling the runtime.
	redeployContainers []truenas.ContainerInfo
}

type fakeBatchApp struct {
	state      truenas.AppEntryState
	customApp  bool
	config     map[string]any
	containers []truenas.ContainerInfo
}

func newFakeBatchClient() *fakeBatchClient {
	return &fakeBatchClient{
		apps:         map[string]*fakeBatchApp{},
		files:        map[string][]byte{},
		dockerStatus: "RUNNING",
		dispatchErrs: map[string]error{},
		queryErrs:    map[string]error{},
		blockWrites:  map[string]chan struct{}{},
		blockCreates: map[string]chan struct{}{},
	}
}

var _ Client = (*fakeBatchClient)(nil)

func (f *fakeBatchClient) addApp(name string, state truenas.AppEntryState, customApp bool, config map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.apps[name] = &fakeBatchApp{state: state, customApp: customApp, config: config}
}

func (f *fakeBatchClient) setFile(path string, content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = content
}

func (f *fakeBatchClient) getFile(path string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	content, ok := f.files[path]
	return content, ok
}

// hasApp reports whether an app is registered.
func (f *fakeBatchClient) hasApp(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.apps[name]
	return ok
}

// setContainers installs the live containers reported for an app.
func (f *fakeBatchClient) setContainers(name string, containers []truenas.ContainerInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if app, ok := f.apps[name]; ok {
		app.containers = containers
	}
}

// callLog returns a copy of the recorded method calls.
func (f *fakeBatchClient) callLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeBatchClient) countCalls(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == method {
			n++
		}
	}
	return n
}

func (f *fakeBatchClient) record(method string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, method)
}

func (f *fakeBatchClient) enter(method string, mutation bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, method)
	f.allInFlight++
	if f.allInFlight > f.maxAll {
		f.maxAll = f.allInFlight
	}
	if mutation {
		f.dispatchInFlight++
		if f.dispatchInFlight > f.maxDispatch {
			f.maxDispatch = f.dispatchInFlight
		}
		if f.dispatchArrived != nil {
			select {
			case f.dispatchArrived <- struct{}{}:
			default:
			}
		}
	}
}

func (f *fakeBatchClient) leave(mutation bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if mutation {
		f.dispatchInFlight--
	}
	f.allInFlight--
}

func (f *fakeBatchClient) concurrency() (maxDispatch, maxAll int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.maxDispatch, f.maxAll
}

func (f *fakeBatchClient) DockerStatus(ctx context.Context) (string, error) {
	f.enter("docker.status", false)
	defer f.leave(false)
	if f.dockerErr != nil {
		return "", f.dockerErr
	}
	return f.dockerStatus, nil
}

func (f *fakeBatchClient) Inventory(ctx context.Context) ([]truenas.InventoryEntry, error) {
	f.enter("app.query", false)
	defer f.leave(false)
	if f.inventoryErr != nil {
		return nil, f.inventoryErr
	}
	if f.inventoryOverride != nil {
		return f.inventoryOverride, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []truenas.InventoryEntry
	for name, app := range f.apps {
		out = append(out, truenas.InventoryEntry{
			Name:      name,
			State:     app.state,
			CustomApp: app.customApp,
			Config:    app.config,
		})
	}
	return out, nil
}

func (f *fakeBatchClient) FindAppByName(ctx context.Context, appName string) (*truenas.App, error) {
	f.enter("app.query.name "+appName, false)
	defer f.leave(false)
	if f.unauthorized {
		return nil, fmt.Errorf("auth: %w", truenas.ErrUnauthorized)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.queryErrs[appName]; ok {
		return nil, err
	}
	app, ok := f.apps[appName]
	if !ok {
		return nil, fmt.Errorf("app %q: %w", appName, truenas.ErrNotFound)
	}
	return &truenas.App{Name: appName, State: app.state, Workloads: truenas.AppWorkloads{Containers: len(app.containers), ContainerDetails: app.containers}}, nil
}

func (f *fakeBatchClient) AppConfig(ctx context.Context, appName string) (map[string]any, error) {
	f.enter("app.config "+appName, false)
	defer f.leave(false)
	f.mu.Lock()
	defer f.mu.Unlock()
	app, ok := f.apps[appName]
	if !ok {
		return nil, fmt.Errorf("app %q: %w", appName, truenas.ErrNotFound)
	}
	return app.config, nil
}

func (f *fakeBatchClient) ReadFile(ctx context.Context, path string) (io.ReadCloser, error) {
	f.enter("filesystem.get "+path, false)
	defer f.leave(false)
	f.mu.Lock()
	defer f.mu.Unlock()
	content, ok := f.files[path]
	if !ok {
		return nil, fmt.Errorf("%s is not a file: %w", path, truenas.ErrNotFound)
	}
	return io.NopCloser(bytes.NewReader(content)), nil
}

// Stat reproduces filesystem.stat: the batch fake reports seeded and
// pre-created destinations as protected (0600); missing paths map to
// ErrNotFound like the scoped ENOENT client mapping. A path that directly
// contains a stored file synthesizes its trusted 0755 root-owned parent-
// directory entry, so the protection flow's parent gate can be exercised.
func (f *fakeBatchClient) Stat(ctx context.Context, entryPath string) (*truenas.FileStat, error) {
	f.enter("filesystem.stat "+entryPath, false)
	defer f.leave(false)
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.files[entryPath]; !ok {
		for k := range f.files {
			if path.Dir(k) == entryPath {
				return &truenas.FileStat{Type: "DIRECTORY", Mode: 0o755, Realpath: entryPath}, nil
			}
		}
		return nil, fmt.Errorf("Path %s not found: %w", entryPath, truenas.ErrNotFound)
	}
	return &truenas.FileStat{Type: "FILE", Mode: 0o600, Realpath: entryPath}, nil
}

// MkdirProtected records the synchronous protected directory pre-creation.
func (f *fakeBatchClient) MkdirProtected(ctx context.Context, path string) error {
	f.enter("filesystem.mkdir "+path, true)
	defer f.leave(true)
	return nil
}

// ProtectFile reproduces the empty-body protected put that pre-creates a
// missing destination. The recorded name is deliberately distinct from
// filesystem.put so exact-match call assertions on content writes remain
// valid.
func (f *fakeBatchClient) ProtectFile(ctx context.Context, path string) (truenas.JobHandle, error) {
	f.enter("filesystem.put-protected "+path, true)
	defer f.leave(true)
	if f.mutationDelay > 0 {
		time.Sleep(f.mutationDelay)
	}
	// A dispatch failure aborts the protection before any file is created,
	// mirroring the reconciler core failing closed and never reaching the
	// content upload for that destination.
	if _, ok := f.dispatchErrs[path]; ok {
		return truenas.JobHandle{}, fmt.Errorf("dispatch failed for %s", path)
	}
	f.mu.Lock()
	f.files[path] = []byte{}
	f.mu.Unlock()
	return truenas.JobHandle{ID: 1}, nil
}

// SetPerm reproduces the supported filesystem.setperm chmod: it records a
// name distinct from the content put and honors dispatchErrs before touching
// the file's mode.
func (f *fakeBatchClient) SetPerm(ctx context.Context, path, mode string) (truenas.JobHandle, error) {
	f.enter("filesystem.setperm "+path+" "+mode, true)
	defer f.leave(true)
	if f.mutationDelay > 0 {
		time.Sleep(f.mutationDelay)
	}
	if _, ok := f.dispatchErrs[path]; ok {
		return truenas.JobHandle{}, fmt.Errorf("dispatch failed for %s", path)
	}
	return truenas.JobHandle{ID: 1}, nil
}

func (f *fakeBatchClient) WriteFile(ctx context.Context, path string, r io.Reader) (truenas.JobHandle, error) {
	f.enter("filesystem.put "+path, true)
	defer f.leave(true)
	if ch, ok := f.blockWrites[path]; ok {
		select {
		case <-ch:
		case <-ctx.Done():
			return truenas.JobHandle{}, ctx.Err()
		}
	}
	if f.mutationDelay > 0 {
		time.Sleep(f.mutationDelay)
	}
	if err, ok := f.dispatchErrs[path]; ok {
		return truenas.JobHandle{}, err
	}
	content, err := io.ReadAll(r)
	if err != nil {
		return truenas.JobHandle{}, err
	}
	f.mu.Lock()
	f.files[path] = content
	f.mu.Unlock()
	return truenas.JobHandle{ID: 1}, nil
}

// WriteFileOrdinary reproduces the no-mode content put: the same dispatch
// and storage behavior as the protected write, recorded under a distinct name
// so assertions can tell the flows apart.
func (f *fakeBatchClient) WriteFileOrdinary(ctx context.Context, path string, r io.Reader) (truenas.JobHandle, error) {
	f.enter("filesystem.put-ordinary "+path, true)
	defer f.leave(true)
	if ch, ok := f.blockWrites[path]; ok {
		select {
		case <-ch:
		case <-ctx.Done():
			return truenas.JobHandle{}, ctx.Err()
		}
	}
	if f.mutationDelay > 0 {
		time.Sleep(f.mutationDelay)
	}
	if err, ok := f.dispatchErrs[path]; ok {
		return truenas.JobHandle{}, err
	}
	content, err := io.ReadAll(r)
	if err != nil {
		return truenas.JobHandle{}, err
	}
	f.mu.Lock()
	f.files[path] = content
	f.mu.Unlock()
	return truenas.JobHandle{ID: 1}, nil
}

func (f *fakeBatchClient) CreateApp(ctx context.Context, req truenas.CreateAppRequest) (truenas.JobHandle, error) {
	f.enter("app.create "+req.Name, true)
	defer f.leave(true)
	if ch, ok := f.blockCreates[req.Name]; ok {
		if f.createArrived != nil {
			select {
			case f.createArrived <- struct{}{}:
			default:
			}
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return truenas.JobHandle{}, ctx.Err()
		}
	}
	if f.mutationDelay > 0 {
		time.Sleep(f.mutationDelay)
	}
	f.mu.Lock()
	config := req.ComposeConfig
	if config == nil {
		config = map[string]any{}
	}
	if len(req.Include) > 0 {
		merged := map[string]any{}
		for k, v := range config {
			merged[k] = v
		}
		merged["include"] = req.Include
		config = merged
	}
	f.apps[req.Name] = &fakeBatchApp{state: truenas.AppStateRunning, customApp: true, config: config}
	f.mu.Unlock()
	return truenas.JobHandle{ID: 2}, nil
}

func (f *fakeBatchClient) RedeployApp(ctx context.Context, appName string) (truenas.JobHandle, error) {
	f.enter("app.redeploy "+appName, true)
	defer f.leave(true)
	if f.mutationDelay > 0 {
		time.Sleep(f.mutationDelay)
	}
	f.mu.Lock()
	if app, ok := f.apps[appName]; ok {
		app.state = truenas.AppStateRunning
		if f.redeployContainers != nil {
			app.containers = f.redeployContainers
		}
	}
	f.mu.Unlock()
	return truenas.JobHandle{ID: 3}, nil
}

func (f *fakeBatchClient) WaitJob(ctx context.Context, h truenas.JobHandle) error {
	f.enter("core.get_jobs", false)
	defer f.leave(false)
	if f.waitDelay > 0 {
		time.Sleep(f.waitDelay)
	}
	return nil
}

// countWith counts recorded calls starting with the given prefix, such as
// "app.create plex" or "filesystem.put /mnt/pool/apps/plex/compose.yaml".
func countWith(log []string, prefix string) int {
	n := 0
	for _, c := range log {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}
