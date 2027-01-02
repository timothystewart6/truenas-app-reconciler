package reconcile

import (
	"context"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/timothystewart6/truenas-app-reconciler/internal/truenas"
)

// fakeClient is an in-memory AppClient that reproduces the reconcile-relevant
// semantics of the TrueNAS middleware: a table of apps, a table of files,
// job handles that WaitJob polls, and failure and concurrency injection. It
// records every call so tests can assert which mutations were or were not
// performed. CreateApp mirrors the middleware envelope for custom apps: the
// request carries the config wrapped in custom_compose_config, the middleware
// unwraps it and stores the raw compose document, and AppConfig returns that
// stored document verbatim, with include at the top level (source-verified
// against TS-25.10.10; see docs/contract.md).
type fakeClient struct {
	mu    sync.Mutex
	apps  map[string]*fakeApp
	files map[string][]byte
	jobs  map[int]*fakeJob

	nextJob int
	calls   []string

	// readErrs forces a specific error for a path on ReadFile.
	readErrs map[string]error

	// fileModes tracks POSIX permission bits (S_IMODE) per stored file,
	// mirroring the middleware mode semantics for the write-protection
	// policy. Files not in the map default to 0600 (already protected);
	// tests set 0644 to reproduce legacy world-readable destinations.
	fileModes map[string]uint32

	// statErrs forces a specific error for a path on Stat.
	statErrs map[string]error
	// statRealpaths overrides the realpath Stat reports for a path,
	// modeling symlink indirection.
	statRealpaths map[string]string
	// statTypes overrides the type Stat reports for a path.
	statTypes map[string]string
	// statACLs marks paths whose Stat reply carries an NFSv4 ACL.
	statACLs map[string]bool

	// mkdirErr, when set, is returned by MkdirProtected.
	mkdirErr error
	// setPermErr, when set, is returned by SetPerm.
	setPermErr error
	// protectNoStick paths leave the file mode unchanged on ProtectFile,
	// reproducing a chmod that did not land.
	protectNoStick map[string]bool
	// setPermNoStick paths leave the file mode unchanged on SetPerm.
	setPermNoStick map[string]bool
	// statUIDs overrides the owner uid Stat reports for a path, modeling a
	// foreign-owned destination. The default is 0 (root-owned).
	statUIDs map[string]uint32
	// writeMode overrides the mode WriteFile leaves behind (default 0600,
	// the middleware's post-write chmod), so tests can reproduce a write
	// whose protection did not stick.
	writeMode map[string]uint32
	// dirModes tracks POSIX permission bits per synthesized parent directory
	// (default 0755, root-owned), so tests can reproduce a group-writable
	// parent. The statUIDs, statTypes, statRealpaths, and statACLs overrides
	// apply to synthesized directories too.
	dirModes map[string]uint32

	// failWrite, failCreate, failRedeploy make the matching mutation return a
	// failed job instead of applying.
	failWrite       bool
	failCreate      bool
	failRedeploy    bool
	readBackDiffers bool

	// failCreateAfterWrite registers the app as created but returns a failed
	// create job, reproducing a partial apply: the registration exists but the
	// deploy never succeeded.
	failCreateAfterWrite bool

	// createState and redeployState set the app state applied on success.
	createState   truenas.AppEntryState
	redeployState truenas.AppEntryState

	// redeployContainers, when non-nil, replaces an app's containers on a
	// successful redeploy, modeling compose up recreating the containers.
	redeployContainers []truenas.ContainerInfo

	// flipAfter makes FindAppByName flip DEPLOYING to RUNNING after that many
	// calls, to exercise the settle loop deterministically.
	flipAfter int

	// gate, when non-nil, blocks mutations until it is closed.
	gate             chan struct{}
	gateArrived      chan struct{}
	gateSignaled     bool
	arrivedMutations int

	lastCreate *truenas.CreateAppRequest

	waitPoll time.Duration
}

type fakeApp struct {
	state  truenas.AppEntryState
	config map[string]any
	// containers models the live containers the middleware reports through
	// active_workloads. The middleware derives them from the real Docker
	// state and resets them to empty for a STOPPED app; the fake mirrors
	// both behaviors so drift detection sees realistic replies.
	containers []truenas.ContainerInfo
}

type fakeJob struct {
	state  truenas.JobState
	errMsg string
}

func newFakeClient() *fakeClient {
	return &fakeClient{
		apps:           map[string]*fakeApp{},
		files:          map[string][]byte{},
		jobs:           map[int]*fakeJob{},
		readErrs:       map[string]error{},
		fileModes:      map[string]uint32{},
		statErrs:       map[string]error{},
		statRealpaths:  map[string]string{},
		statTypes:      map[string]string{},
		statACLs:       map[string]bool{},
		protectNoStick: map[string]bool{},
		setPermNoStick: map[string]bool{},
		statUIDs:       map[string]uint32{},
		writeMode:      map[string]uint32{},
		dirModes:       map[string]uint32{},
		createState:    truenas.AppStateRunning,
		redeployState:  truenas.AppStateRunning,
		waitPoll:       time.Millisecond,
	}
}

// blockedMutations reports how many mutation calls are waiting on the gate.
func (f *fakeClient) blockedMutations() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.arrivedMutations
}

// addApp installs an app with the given state and config.
func (f *fakeClient) addApp(name string, state truenas.AppEntryState, config map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.apps[name] = &fakeApp{state: state, config: config}
}

// setFile installs the file content at path.
func (f *fakeClient) setFile(path string, content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = content
}

// setFileMode installs the POSIX permission bits Stat and the protection
// flow report for a path.
func (f *fakeClient) setFileMode(path string, mode uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fileModes[path] = mode
}

// callList returns a copy of the recorded calls.
func (f *fakeClient) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// hasCall reports whether a recorded call contains the substring.
func (f *fakeClient) hasCall(substr string) bool {
	for _, c := range f.callList() {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

func (f *fakeClient) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

// block gates mutation calls for concurrency tests: mutations count arrivals
// and wait on gate until it is closed; the first arrival also signals
// gateArrived when set.
func (f *fakeClient) block() {
	f.mu.Lock()
	gate := f.gate
	arrived := f.gateArrived
	first := false
	if gate != nil {
		first = !f.gateSignaled
		f.gateSignaled = true
		f.arrivedMutations++
	}
	f.mu.Unlock()
	if gate == nil {
		return
	}
	if first && arrived != nil {
		select {
		case arrived <- struct{}{}:
		default:
		}
	}
	<-gate
}

func (f *fakeClient) newJob(state truenas.JobState, errMsg string) truenas.JobHandle {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextJob++
	id := f.nextJob
	f.jobs[id] = &fakeJob{state: state, errMsg: errMsg}
	return truenas.JobHandle{ID: id}
}

func (f *fakeClient) FindAppByName(ctx context.Context, name string) (*truenas.App, error) {
	f.record("FindAppByName:" + name)
	f.mu.Lock()
	defer f.mu.Unlock()
	app, ok := f.apps[name]
	if !ok {
		return nil, fmt.Errorf("%w: app %q", truenas.ErrNotFound, name)
	}
	if f.flipAfter > 0 {
		f.flipAfter--
		if f.flipAfter == 0 && app.state == truenas.AppStateDeploying {
			app.state = truenas.AppStateRunning
		}
	}
	out := &truenas.App{Name: name, State: app.state}
	if app.state != truenas.AppStateStopped {
		out.Workloads = truenas.AppWorkloads{
			Containers:       len(app.containers),
			ContainerDetails: app.containers,
		}
	}
	return out, nil
}

func (f *fakeClient) AppConfig(ctx context.Context, name string) (map[string]any, error) {
	f.record("AppConfig:" + name)
	f.mu.Lock()
	defer f.mu.Unlock()
	app, ok := f.apps[name]
	if !ok {
		return nil, fmt.Errorf("%w: app %q", truenas.ErrNotFound, name)
	}
	return app.config, nil
}

func (f *fakeClient) CreateApp(ctx context.Context, req truenas.CreateAppRequest) (truenas.JobHandle, error) {
	f.record("CreateApp:" + req.Name)
	cp := req
	f.mu.Lock()
	f.lastCreate = &cp
	f.mu.Unlock()
	f.block()
	if f.failCreate {
		return f.newJob(truenas.JobFailed, "create failed"), nil
	}
	f.mu.Lock()
	if f.failCreateAfterWrite {
		inc := make([]any, 0, len(req.Include))
		for _, p := range req.Include {
			inc = append(inc, p)
		}
		// The registration stores the unwrapped compose document.
		f.apps[req.Name] = &fakeApp{state: truenas.AppStateDeploying, config: map[string]any{"include": inc}}
		f.mu.Unlock()
		return f.newJob(truenas.JobFailed, "create deploy failed"), nil
	}
	cfg := map[string]any{}
	for k, v := range req.ComposeConfig {
		cfg[k] = v
	}
	if len(req.Include) > 0 {
		inc := make([]any, 0, len(req.Include))
		for _, p := range req.Include {
			inc = append(inc, p)
		}
		cfg["include"] = inc
	}
	// The middleware unwraps custom_compose_config and stores the raw compose
	// document; app.config returns it verbatim, so the stored config carries
	// include at the top level rather than under a wrapper key.
	f.apps[req.Name] = &fakeApp{state: f.createState, config: cfg}
	f.mu.Unlock()
	return f.newJob(truenas.JobSuccess, ""), nil
}

func (f *fakeClient) RedeployApp(ctx context.Context, name string) (truenas.JobHandle, error) {
	f.record("RedeployApp:" + name)
	f.block()
	if f.failRedeploy {
		return f.newJob(truenas.JobFailed, "redeploy failed"), nil
	}
	f.mu.Lock()
	if app, ok := f.apps[name]; ok {
		app.state = f.redeployState
		if f.redeployContainers != nil {
			app.containers = f.redeployContainers
		}
	}
	f.mu.Unlock()
	return f.newJob(truenas.JobSuccess, ""), nil
}

// setContainers installs the live containers reported for an app, modeling
// the middleware's active_workloads derivation from the real Docker state.
func (f *fakeClient) setContainers(name string, containers []truenas.ContainerInfo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if app, ok := f.apps[name]; ok {
		app.containers = containers
	}
}

func (f *fakeClient) WriteFile(ctx context.Context, path string, r io.Reader) (truenas.JobHandle, error) {
	f.record("WriteFile:" + path)
	f.block()
	content, err := io.ReadAll(r)
	if err != nil {
		return truenas.JobHandle{}, err
	}
	if f.failWrite {
		return f.newJob(truenas.JobFailed, "write failed"), nil
	}
	f.mu.Lock()
	f.files[path] = content
	// The middleware applies the requested mode (0600) after the body lands;
	// writeMode overrides that for failure simulation.
	if m, ok := f.writeMode[path]; ok {
		f.fileModes[path] = m
	} else {
		f.fileModes[path] = 0o600
	}
	f.mu.Unlock()
	return f.newJob(truenas.JobSuccess, ""), nil
}

// WriteFileOrdinary reproduces the no-mode put: the middleware skips its
// post-write chmod entirely, so an existing file keeps its recorded mode (an
// entry-less file reads 0600 through the fileMode getter, mirroring the
// seeded protected default) and a brand-new file lands at the umask default
// 0644.
func (f *fakeClient) WriteFileOrdinary(ctx context.Context, path string, r io.Reader) (truenas.JobHandle, error) {
	f.record("WriteFileOrdinary:" + path)
	f.block()
	content, err := io.ReadAll(r)
	if err != nil {
		return truenas.JobHandle{}, err
	}
	if f.failWrite {
		return f.newJob(truenas.JobFailed, "write failed"), nil
	}
	f.mu.Lock()
	_, existed := f.files[path]
	f.files[path] = content
	if _, hasMode := f.fileModes[path]; !hasMode && !existed {
		f.fileModes[path] = 0o644
	}
	f.mu.Unlock()
	return f.newJob(truenas.JobSuccess, ""), nil
}

// Stat reproduces filesystem.stat: metadata only, never content. Missing
// paths map to ErrNotFound like the scoped ENOENT client mapping. A path
// that directly contains a stored file synthesizes its parent-directory
// entry (the middleware's directories exist independently of the files
// table), so the trusted-parent gate can be exercised; the stat* and dirModes
// overrides apply to synthesized directories too.
func (f *fakeClient) Stat(ctx context.Context, entryPath string) (*truenas.FileStat, error) {
	f.record("Stat:" + entryPath)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.statErrs[entryPath]; ok {
		return nil, err
	}
	if _, ok := f.files[entryPath]; !ok {
		for k := range f.files {
			if path.Dir(k) != entryPath {
				continue
			}
			st := &truenas.FileStat{Type: "DIRECTORY", Mode: 0o755, Realpath: entryPath}
			if uid, ok := f.statUIDs[entryPath]; ok {
				st.UID = uid
			}
			if m, ok := f.dirModes[entryPath]; ok {
				st.Mode = m
			}
			if t, ok := f.statTypes[entryPath]; ok {
				st.Type = t
			}
			if rp, ok := f.statRealpaths[entryPath]; ok {
				st.Realpath = rp
			}
			if f.statACLs[entryPath] {
				st.ACL = true
			}
			return st, nil
		}
		return nil, fmt.Errorf("fake: Path %s not found: %w", entryPath, truenas.ErrNotFound)
	}
	st := &truenas.FileStat{Type: "FILE", Mode: 0o600, Realpath: entryPath}
	if uid, ok := f.statUIDs[entryPath]; ok {
		st.UID = uid
	}
	if m, ok := f.fileModes[entryPath]; ok {
		st.Mode = m
	}
	if t, ok := f.statTypes[entryPath]; ok {
		st.Type = t
	}
	if rp, ok := f.statRealpaths[entryPath]; ok {
		st.Realpath = rp
	}
	if f.statACLs[entryPath] {
		st.ACL = true
	}
	return st, nil
}

// MkdirProtected records the call and honors mkdirErr injection.
func (f *fakeClient) MkdirProtected(ctx context.Context, path string) error {
	f.record("MkdirProtected:" + path)
	if f.mkdirErr != nil {
		return f.mkdirErr
	}
	return nil
}

// ProtectFile reproduces the empty-body protected put that pre-creates a
// missing destination: like the real middleware put it writes an empty body
// (truncating anything already at the path) and the resulting mode is 0600
// unless protectNoStick reproduces a chmod that did not land. The reconciler
// only calls it for a path Stat proved absent.
func (f *fakeClient) ProtectFile(ctx context.Context, path string) (truenas.JobHandle, error) {
	f.record("ProtectFile:" + path)
	f.block()
	f.mu.Lock()
	f.files[path] = []byte{}
	if !f.protectNoStick[path] {
		f.fileModes[path] = 0o600
	}
	f.mu.Unlock()
	return f.newJob(truenas.JobSuccess, ""), nil
}

// SetPerm reproduces filesystem.setperm: a job that applies the requested
// mode to the stored file without touching its content. setPermErr injects a
// call failure; setPermNoStick reproduces a chmod that did not land.
func (f *fakeClient) SetPerm(ctx context.Context, path, mode string) (truenas.JobHandle, error) {
	f.record("SetPerm:" + path + ":" + mode)
	f.block()
	if f.setPermErr != nil {
		return truenas.JobHandle{}, f.setPermErr
	}
	f.mu.Lock()
	if !f.setPermNoStick[path] {
		switch mode {
		case "0600":
			f.fileModes[path] = 0o600
		case "0644":
			f.fileModes[path] = 0o644
		}
	}
	f.mu.Unlock()
	return f.newJob(truenas.JobSuccess, ""), nil
}

func (f *fakeClient) ReadFile(ctx context.Context, path string) (io.ReadCloser, error) {
	f.record("ReadFile:" + path)
	f.mu.Lock()
	defer f.mu.Unlock()
	if err, ok := f.readErrs[path]; ok {
		return nil, err
	}
	content, ok := f.files[path]
	if !ok {
		return nil, fmt.Errorf("%w: file %q", truenas.ErrNotFound, path)
	}
	out := content
	if f.readBackDiffers {
		out = append([]byte("drifted\n"), content...)
	}
	return io.NopCloser(strings.NewReader(string(out))), nil
}

func (f *fakeClient) WaitJob(ctx context.Context, h truenas.JobHandle) error {
	f.record("WaitJob")
	for {
		f.mu.Lock()
		job, ok := f.jobs[h.ID]
		f.mu.Unlock()
		if !ok {
			return fmt.Errorf("fake: job %d not found", h.ID)
		}
		switch job.state {
		case truenas.JobSuccess:
			return nil
		case truenas.JobFailed, truenas.JobAborted:
			return &truenas.JobError{Job: truenas.Job{ID: h.ID, State: job.state, Error: job.errMsg}}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(f.waitPoll):
		}
	}
}
