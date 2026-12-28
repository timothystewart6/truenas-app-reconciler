package truenas

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

func testConfig(t *testing.T, srv *mockServer) Config {
	t.Helper()
	return Config{
		BaseURL: srv.URL,
		App: Identity{
			APIKey:   "app-key",
			Username: "reconciler",
		},
		Transfer: Identity{
			APIKey:   "transfer-key",
			Username: "transfer",
		},
	}
}

func TestNewValidation(t *testing.T) {
	if _, err := New(Config{}); err == nil {
		t.Fatal("expected error for empty config")
	}
	if _, err := New(Config{BaseURL: "ftp://x", App: Identity{APIKey: "k", Username: "u"}}); err == nil {
		t.Fatal("expected error for bad scheme")
	}
	if _, err := New(Config{BaseURL: "https://x", App: Identity{Username: "u"}}); err == nil {
		t.Fatal("expected error for missing API key")
	}
	if _, err := New(Config{BaseURL: "https://x", App: Identity{APIKey: "k"}}); err == nil {
		t.Fatal("expected error for missing username")
	}
	c, err := New(Config{BaseURL: "https://x", App: Identity{APIKey: "k", Username: "u"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if c.app.apiVer != DefaultAPIVersion {
		t.Fatalf("apiVer = %q, want %q", c.app.apiVer, DefaultAPIVersion)
	}
	if c.transfer.apiKey != c.app.apiKey {
		t.Fatal("transfer identity should fall back to app identity")
	}
}

func TestVersionAndPing(t *testing.T) {
	srv := newMockServer(t)
	c, err := New(testConfig(t, srv))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	v, err := c.Version(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v != "TrueNAS-25.10.1" {
		t.Fatalf("version = %q", v)
	}
	pong, err := c.Ping(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pong != "pong" {
		t.Fatalf("ping = %q", pong)
	}
}

func TestLoginAuthErrMapsToUnauthorized(t *testing.T) {
	srv2 := newRejectingServer(t)
	c, err := New(Config{
		BaseURL: srv2.URL,
		App:     Identity{APIKey: "bad", Username: "u"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, err = c.Version(context.Background())
	if !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized, got %v", err)
	}
}

func TestAppsQueryAndFind(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	apps, err := c.Apps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 2 {
		t.Fatalf("apps = %d", len(apps))
	}
	app, err := c.FindAppByName(context.Background(), "reconciler-test")
	if err != nil {
		t.Fatal(err)
	}
	if app.State != AppStateRunning {
		t.Fatalf("state = %q", app.State)
	}
	if _, err := c.FindAppByName(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestContainerIDsAliveOnlyOption(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	ids, err := c.ContainerIDs(context.Background(), "reconciler-test", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 {
		t.Fatalf("containers = %d", len(ids))
	}
	info, ok := ids["def456"]
	if !ok {
		t.Fatal("missing def456")
	}
	if info.State != "exited" || info.ServiceName != "worker" {
		t.Fatalf("unexpected container info: %+v", info)
	}

	containers, err := c.Containers(context.Background(), "reconciler-test")
	if err != nil {
		t.Fatal(err)
	}
	if len(containers) != 2 {
		t.Fatalf("Containers = %d", len(containers))
	}
}

func TestCreateAppPayload(t *testing.T) {
	srv := newSpyServer(t)
	c, _ := New(testConfig(t, srv.mockServer))
	defer c.Close()

	h, err := c.CreateApp(context.Background(), CreateAppRequest{
		Name:                "reconciler-test",
		ComposeConfigString: "services:\n  web:\n    image: nginx:alpine\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	if h.ID != 101 {
		t.Fatalf("job = %d", h.ID)
	}
	req := srv.lastCreate()
	if req["custom_app"] != true {
		t.Fatalf("custom_app = %v", req["custom_app"])
	}
	if req["app_name"] != "reconciler-test" {
		t.Fatalf("app_name = %v", req["app_name"])
	}
	if req["train"] != "stable" || req["version"] != "latest" {
		t.Fatalf("train/version = %v/%v", req["train"], req["version"])
	}
	if _, ok := req["custom_compose_config_string"]; !ok {
		t.Fatal("missing custom_compose_config_string")
	}

	// Mutually exclusive configs.
	if _, err := c.CreateApp(context.Background(), CreateAppRequest{
		Name:                "x",
		ComposeConfigString: "a",
		ComposeConfig:       map[string]any{"services": map[string]any{}},
	}); err == nil {
		t.Fatal("expected mutually-exclusive error")
	}
	if _, err := c.CreateApp(context.Background(), CreateAppRequest{Name: "x"}); err == nil {
		t.Fatal("expected missing-config error")
	}
}

func TestUpdateRedeployUseStringName(t *testing.T) {
	srv := newSpyServer(t)
	c, _ := New(testConfig(t, srv.mockServer))
	defer c.Close()

	const compose = "services: {}\n"
	if _, err := c.UpdateApp(context.Background(), "reconciler-test", compose); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RedeployApp(context.Background(), "reconciler-test"); err != nil {
		t.Fatal(err)
	}
	if got := srv.lastMethod(); got != "app.redeploy" {
		t.Fatalf("last method = %q", got)
	}
	if got := srv.lastParamsString(); !strings.Contains(got, "reconciler-test") {
		t.Fatalf("params missing app name: %s", got)
	}

	// Live SCALE 25.10.5 and the official schema put the config key directly
	// on positional argument 2 of app.update; the earlier {update:{...}}
	// nesting was rejected.
	upd := srv.lastUpdate()
	if got := upd["custom_compose_config_string"]; got != compose {
		t.Fatalf("positional arg 2 = %v, want direct custom_compose_config_string", got)
	}
	if _, ok := upd["update"]; ok {
		t.Fatal("app.update payload must not nest config under an 'update' key")
	}
}

func TestWaitJobPollsToTerminalState(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	// Failed job: terminal state detail is preserved.
	srv.setJob(102, "FAILED", "compose up failed")
	err := c.WaitJob(context.Background(), JobHandle{ID: 102, owner: jobOwnerApp})
	var jobErr *JobError
	if !errors.As(err, &jobErr) {
		t.Fatalf("expected JobError, got %v", err)
	}
	if jobErr.Job.State != JobFailed || jobErr.Job.Error != "compose up failed" {
		t.Fatalf("job error detail = %+v", jobErr.Job)
	}

	// Success job: nil.
	srv.setJob(101, "SUCCESS", "")
	if err := c.WaitJob(context.Background(), JobHandle{ID: 101, owner: jobOwnerApp}); err != nil {
		t.Fatal(err)
	}

	// The legacy wrapper trap: core.job_wait must never be relied on.
	if n := srv.jobWaitCalls(); n != 0 {
		t.Fatalf("core.job_wait called %d times, want 0", n)
	}
}

func TestWaitJobBlocksUntilTerminalThenReturns(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	srv.setJob(103, "RUNNING", "")
	done := make(chan error, 1)
	go func() {
		done <- c.WaitJob(context.Background(), JobHandle{ID: 103, owner: jobOwnerApp})
	}()

	// Still running: the wait must not have returned yet.
	select {
	case err := <-done:
		t.Fatalf("WaitJob returned early: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	srv.setJob(103, "SUCCESS", "")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitJob: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitJob did not return after terminal state")
	}
}

func TestWaitJobContextCancelKeepsJobRunning(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	srv.setJob(103, "RUNNING", "")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := c.WaitJob(ctx, JobHandle{ID: 103, owner: jobOwnerApp})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	// The job is still running server-side; Abort is independent.
	if err := c.Abort(context.Background(), JobHandle{ID: 103, owner: jobOwnerApp}); err != nil {
		t.Fatalf("abort: %v", err)
	}
}

func TestWaitJobRetriesConnectionDrop(t *testing.T) {
	srv := newMockServer(t)
	srv.setJob(104, "SUCCESS", "")
	srv.mu.Lock()
	srv.blockMethod = "core.get_jobs"
	srv.mu.Unlock()
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	done := make(chan error, 1)
	go func() {
		done <- c.WaitJob(context.Background(), JobHandle{ID: 104, owner: jobOwnerApp})
	}()

	select {
	case <-srv.blockSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked poll never reached the server")
	}
	// Release the block; the mock closes the connection with the poll in
	// flight. WaitJob must reconnect, retry the poll, and observe the
	// terminal state instead of surfacing ErrConnection.
	close(srv.blockRelease)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitJob after retry: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("WaitJob never recovered from the connection drop")
	}
}

func TestJobHandleRejectsUnknownOwner(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	if _, err := c.Job(context.Background(), JobHandle{ID: 1}); err == nil {
		t.Fatal("expected error for handle without owner")
	}
	if err := c.WaitJob(context.Background(), JobHandle{ID: 1}); err == nil {
		t.Fatal("expected error for handle without owner")
	}
	if err := c.Abort(context.Background(), JobHandle{ID: 1}); err == nil {
		t.Fatal("expected error for handle without owner")
	}
}

func TestErrorMapping(t *testing.T) {
	// filesystem.get reports missing files as EFAULT, and CallError defaults
	// errno to EFAULT, so EFAULT is not mapped globally; ReadFile scopes the
	// mapping to the filesystem.get job error.
	notFound := &APIError{
		Code: errCodeTrueNASCall,
		Data: `{"errname":"EFAULT","reason":"/x is not a file"}`,
	}
	if errors.Is(notFound, ErrNotFound) {
		t.Fatal("EFAULT should not map globally to ErrNotFound")
	}
	auth := &APIError{
		Code: errCodeTrueNASCall,
		Data: `{"errname":"ENOTAUTHENTICATED"}`,
	}
	if !errors.Is(auth, ErrUnauthorized) {
		t.Fatal("ENOTAUTHENTICATED should map to ErrUnauthorized")
	}
	expired := &APIError{
		Code: errCodeTrueNASCall,
		Data: `{"errname":"EACCES"}`,
	}
	if !errors.Is(expired, ErrUnauthorized) {
		t.Fatal("EACCES should map to ErrUnauthorized")
	}
	other := &APIError{Code: errCodeInvalidParams, Message: "bad"}
	if errors.Is(other, ErrNotFound) || errors.Is(other, ErrUnauthorized) {
		t.Fatal("invalid params should not map to sentinels")
	}
}

func TestWriteFileMultipartAndIdentity(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	h, err := c.WriteFile(context.Background(), "/mnt/tank/apps/reconciler-test/docker-compose.yaml", strings.NewReader("services: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if h.ID != 105 {
		t.Fatalf("job = %d", h.ID)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.uploads) != 1 {
		t.Fatalf("uploads = %d", len(srv.uploads))
	}
	up := srv.uploads[0]
	if up.Auth != "Bearer transfer-key" {
		t.Fatalf("upload used identity %q, want transfer identity", up.Auth)
	}
	var meta struct {
		Method string `json:"method"`
		Params []any  `json:"params"`
	}
	if err := json.Unmarshal(up.DataPart, &meta); err != nil {
		t.Fatal(err)
	}
	if meta.Method != "filesystem.put" {
		t.Fatalf("method = %q", meta.Method)
	}
	if len(meta.Params) != 2 || meta.Params[0] != "/mnt/tank/apps/reconciler-test/docker-compose.yaml" {
		t.Fatalf("params = %v", meta.Params)
	}
	if string(up.FilePart) != "services: {}\n" {
		t.Fatalf("file part = %q", up.FilePart)
	}
}

func TestWriteFileRejectsRelativePath(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	if _, err := c.WriteFile(context.Background(), "relative/path", strings.NewReader("x")); err == nil {
		t.Fatal("expected error for relative path")
	}
}

func TestReadFileDownloadFlow(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	srv.setJob(104, "SUCCESS", "")
	rc, err := c.ReadFile(context.Background(), "/mnt/tank/apps/reconciler-test/docker-compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	body, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "nginx:alpine") {
		t.Fatalf("body = %q", body)
	}
	srv.mu.Lock()
	hits := srv.downloadHits
	srv.mu.Unlock()
	if hits != 1 {
		t.Fatalf("download hits = %d", hits)
	}
	// The download job is owned by the transfer identity.
	if len(srv.callsFor("transfer")) == 0 {
		t.Fatal("transfer identity never called")
	}
	found := false
	for _, call := range srv.callsFor("transfer") {
		if call.method == "core.get_jobs" {
			found = true
		}
	}
	if !found {
		t.Fatal("download job was not polled on the transfer session")
	}
}

func TestReadFileMissingFileMapsToNotFound(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	srv.setJob(104, "FAILED", "/mnt/tank/apps/missing/docker-compose.yaml is not a file")
	_, err := c.ReadFile(context.Background(), "/mnt/tank/apps/missing/docker-compose.yaml")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestWriteFileJobOwnedByTransferIdentity(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	h, err := c.WriteFile(context.Background(), "/mnt/tank/apps/x/docker-compose.yaml", strings.NewReader("services: {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	srv.setJob(h.ID, "SUCCESS", "")
	if err := c.WaitJob(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	// The upload job must be waited on through the transfer session, never
	// the scoped app session.
	polled := false
	for _, call := range srv.callsFor("transfer") {
		if call.method == "core.get_jobs" {
			polled = true
		}
	}
	if !polled {
		t.Fatal("upload job not polled on transfer session")
	}
	for _, call := range srv.callsFor("reconciler") {
		if call.method == "core.get_jobs" {
			t.Fatal("app session polled a transfer-owned job")
		}
	}
}

func TestPinnedAPIVersionRoute(t *testing.T) {
	srv := newMockServer(t)
	cfg := testConfig(t, srv)
	cfg.APIVersion = "v25.10.5"
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	v, err := c.Version(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if v != "TrueNAS-25.10.1" {
		t.Fatalf("version = %q", v)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	found := false
	for _, p := range srv.paths {
		if p == "/api/v25.10.5" {
			found = true
		}
	}
	if !found {
		t.Fatalf("pinned route not requested, paths = %v", srv.paths)
	}
}

func TestInFlightFailureSurfacesErrConnection(t *testing.T) {
	srv := newMockServer(t)
	srv.mu.Lock()
	srv.blockMethod = "system.version"
	srv.mu.Unlock()
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	done := make(chan error, 1)
	go func() {
		_, err := c.Version(context.Background())
		done <- err
	}()

	select {
	case <-srv.blockSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked method never reached the server")
	}
	// Release the block; the mock closes the connection while the call is
	// in flight.
	close(srv.blockRelease)

	select {
	case err := <-done:
		if !errors.Is(err, ErrConnection) {
			t.Fatalf("expected ErrConnection, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight call never returned")
	}
}

func TestConcurrentCallsCorrelate(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	var wg sync.WaitGroup
	errs := make([]error, 8)
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = c.Version(context.Background())
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
}

func TestWaitJobReturnsOnClientClose(t *testing.T) {
	srv := newMockServer(t)
	srv.setJob(105, "RUNNING", "")
	srv.mu.Lock()
	srv.blockMethod = "core.get_jobs"
	srv.mu.Unlock()
	c, _ := New(testConfig(t, srv))

	// Poll a job that never completes, with an unbounded context, then close
	// the client. WaitJob must return the ErrConnection error instead of
	// retrying a permanently closed session.
	done := make(chan error, 1)
	go func() {
		done <- c.WaitJob(context.Background(), JobHandle{ID: 105, owner: jobOwnerApp})
	}()

	select {
	case <-srv.blockSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("blocked poll never reached the server")
	}
	if err := c.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	close(srv.blockRelease)

	select {
	case err := <-done:
		if !errors.Is(err, ErrConnection) {
			t.Fatalf("expected ErrConnection after close, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("WaitJob kept retrying after Client.Close")
	}
}

func TestCloseIdempotentAndFailsPending(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))

	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Version(context.Background()); !errors.Is(err, ErrConnection) {
		t.Fatalf("expected ErrConnection after close, got %v", err)
	}
}
