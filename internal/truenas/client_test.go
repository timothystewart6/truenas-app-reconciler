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

// TestConcurrentFirstCallsLoginOnce covers the batch reconciler's shared
// client: concurrent first calls must share one auth.login_ex handshake
// instead of racing duplicate logins onto the fresh connection.
func TestConcurrentFirstCallsLoginOnce(t *testing.T) {
	srv := newMockServer(t)
	c, err := New(testConfig(t, srv))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	const callers = 8
	errs := make([]error, callers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			_, errs[i] = c.Ping(context.Background())
		}(i)
	}
	close(start)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("caller %d: %v", i, err)
		}
	}
	if n := srv.countMethod("auth.login_ex"); n != 1 {
		t.Fatalf("auth.login_ex calls = %d, want 1 shared handshake", n)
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
	// The pinned AppEntry models active_workloads as an object carrying
	// container_details, not an array.
	if app.Workloads.Containers != 1 {
		t.Fatalf("containers = %d", app.Workloads.Containers)
	}
	if len(app.Workloads.ContainerDetails) != 1 || app.Workloads.ContainerDetails[0].ID != "abc123" {
		t.Fatalf("container details = %+v", app.Workloads.ContainerDetails)
	}
	if _, err := c.FindAppByName(context.Background(), "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}
}

func TestFindAppByNameServerSideLookup(t *testing.T) {
	srv := newSpyServer(t)
	c, _ := New(testConfig(t, srv.mockServer))
	defer c.Close()

	if _, err := c.FindAppByName(context.Background(), "reconciler-test"); err != nil {
		t.Fatal(err)
	}
	// One filters argument with one [field, op, value] triple, per the live
	// wire evidence; no full-list fetch.
	filters := srv.lastAppQueryFilters()
	if len(filters) != 1 {
		t.Fatalf("filters = %v, want exactly one clause", filters)
	}
	clause, ok := filters[0].([]any)
	if !ok || len(clause) != 3 || clause[0] != "name" || clause[1] != "=" || clause[2] != "reconciler-test" {
		t.Fatalf("filters = %v, want [[\"name\",\"=\",\"reconciler-test\"]]", filters)
	}
	opts := srv.lastAppQueryOptions()
	rawSel, ok := opts["select"].([]any)
	if !ok {
		t.Fatalf("select option = %v", opts["select"])
	}
	want := map[string]bool{"name": true, "state": true, "active_workloads": true}
	for _, f := range rawSel {
		f, _ := f.(string)
		delete(want, f)
	}
	if len(want) != 0 || len(rawSel) != 3 {
		t.Fatalf("select = %v, want exactly name/state/active_workloads", rawSel)
	}
	if n := len(srv.appQueryOffsetsSeen()); n != 1 {
		t.Fatalf("app.query calls = %d, want 1", n)
	}
}

func TestAppsPaginationBounded(t *testing.T) {
	srv := newMockServer(t)
	srv.setApps(45)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	apps, err := c.Apps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(apps) != 45 {
		t.Fatalf("apps = %d, want 45", len(apps))
	}
	seen := apps[0].Name
	if seen != "reconciler-app-000" {
		t.Fatalf("first app = %q", seen)
	}
	if last := apps[44].Name; last != "reconciler-app-044" {
		t.Fatalf("last app = %q", last)
	}
	// Page size 20: offsets 0, 20, 40; the final short page ends the loop
	// without a silent truncation.
	offsets := srv.appQueryOffsetsSeen()
	wantOffsets := []int{0, 20, 40}
	if len(offsets) != len(wantOffsets) {
		t.Fatalf("offsets = %v, want %v", offsets, wantOffsets)
	}
	for i := range offsets {
		if offsets[i] != wantOffsets[i] {
			t.Fatalf("offsets = %v, want %v", offsets, wantOffsets)
		}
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

func TestInventoryPaging(t *testing.T) {
	srv := newMockServer(t)
	srv.setApps(45)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	entries, err := c.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 45 {
		t.Fatalf("inventory = %d, want 45", len(entries))
	}
	if entries[0].Name != "reconciler-app-000" || entries[44].Name != "reconciler-app-044" {
		t.Fatalf("first = %q last = %q, want the full ordered set", entries[0].Name, entries[44].Name)
	}
	offsets := srv.appQueryOffsetsSeen()
	wantOffsets := []int{0, 20, 40}
	if len(offsets) != len(wantOffsets) {
		t.Fatalf("offsets = %v, want %v", offsets, wantOffsets)
	}
	for i := range offsets {
		if offsets[i] != wantOffsets[i] {
			t.Fatalf("offsets = %v, want %v", offsets, wantOffsets)
		}
	}
}

func TestInventoryRetrievesConfigAndCustomApp(t *testing.T) {
	srv := newMockServer(t)
	srv.mu.Lock()
	srv.appRows = []map[string]any{
		{
			"name":       "plex",
			"state":      "RUNNING",
			"custom_app": true,
			"config": map[string]any{
				"include": []any{"/mnt/pool/apps/plex/compose.yaml"},
				"services": map[string]any{
					"plex": map[string]any{"image": "plexinc/pms-docker:1.43.6.11212-fa660d0cd"},
				},
			},
			"active_workloads": map[string]any{
				"containers":        1,
				"container_details": []any{map[string]any{"id": "abc123", "service_name": "plex", "image": "plex:1", "state": "running"}},
			},
		},
		{
			"name":             "catalog-app",
			"state":            "STOPPED",
			"custom_app":       false,
			"active_workloads": map[string]any{"containers": 0, "container_details": []any{}},
		},
	}
	srv.mu.Unlock()
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	entries, err := c.Inventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("inventory = %d, want 2", len(entries))
	}
	plex := entries[0]
	if plex.Name != "plex" || !plex.CustomApp || plex.State != AppStateRunning {
		t.Fatalf("plex entry = %+v", plex)
	}
	if plex.Workloads.Containers != 1 || len(plex.Workloads.ContainerDetails) != 1 {
		t.Fatalf("plex workloads = %+v", plex.Workloads)
	}
	include, ok := plex.Config["include"].([]any)
	if !ok || len(include) != 1 || include[0] != "/mnt/pool/apps/plex/compose.yaml" {
		t.Fatalf("plex config include = %v", plex.Config["include"])
	}
	catalog := entries[1]
	if catalog.Name != "catalog-app" || catalog.CustomApp {
		t.Fatalf("catalog entry = %+v", catalog)
	}
	// The inventory requests the config projection through the supported
	// query-options.extra.retrieve_config option.
	options := srv.appQueryOptionsSeen()
	if len(options) == 0 {
		t.Fatal("no app.query options recorded")
	}
	extra, ok := options[0]["extra"].(map[string]any)
	if !ok || extra["retrieve_config"] != true {
		t.Fatalf("options extra = %v, want retrieve_config true", options[0]["extra"])
	}
	selectFieldsRaw, ok := options[0]["select"].([]any)
	if !ok {
		t.Fatalf("options select = %v", options[0]["select"])
	}
	var selectFields []string
	for _, field := range selectFieldsRaw {
		s, ok := field.(string)
		if !ok {
			t.Fatalf("options select = %v", options[0]["select"])
		}
		selectFields = append(selectFields, s)
	}
	for _, want := range []string{"name", "state", "active_workloads", "custom_app", "config"} {
		found := false
		for _, field := range selectFields {
			if field == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("select %v missing %q", selectFields, want)
		}
	}
}

func TestDockerStatus(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	status, err := c.DockerStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status != "RUNNING" {
		t.Fatalf("status = %q, want RUNNING", status)
	}
	srv.setDockerStatus("FAILED")
	status, err = c.DockerStatus(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if status != "FAILED" {
		t.Fatalf("status = %q, want FAILED", status)
	}
}

func TestDockerStatusError(t *testing.T) {
	srv := newMockServer(t)
	srv.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
		if req.Method == "docker.status" {
			return errorResp(req.ID, &rpcError{Code: errCodeTrueNASCall, Message: "docker is not running", Data: json.RawMessage(`{"errname":"EINVAL"}`)}), true
		}
		return srv.dispatch(req)
	}
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	if _, err := c.DockerStatus(context.Background()); err == nil {
		t.Fatal("expected an error for a failed docker.status call")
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

func TestReadFileNonMissingEfaultDoesNotMapToNotFound(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	// CallError defaults its errno to EFAULT, so an unrelated EFAULT-bearing
	// failure (not the "is not a file" reason) must not be mapped to
	// ErrNotFound. The reconciler reads ErrNotFound as "absent, safe to
	// overwrite", so over-mapping would authorize clobbering a file that
	// exists. See docs/contract.md.
	srv.setJob(104, "FAILED", "read /mnt/tank/apps/locked/.env: EFAULT (input/output error)")
	_, err := c.ReadFile(context.Background(), "/mnt/tank/apps/locked/.env")
	if err == nil {
		t.Fatal("expected an error for a failed filesystem.get job")
	}
	if errors.Is(err, ErrNotFound) {
		t.Fatalf("EFAULT job error without the missing-file reason must not map to ErrNotFound, got %v", err)
	}
}

// The core.download reply carries a single-use download URL with an auth
// token. Malformed or unexpected replies and URLs must never be echoed into
// errors, so a token cannot leak into logs or operator output.
func TestReadFileBadResultShapeDoesNotLeakToken(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	srv.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
		if req.Method == "core.download" {
			return success(req.ID, json.RawMessage(`{"auth_token":"SYNTHETIC-N3-SHAPE"}`)), true
		}
		return srv.dispatch(req)
	}
	_, err := c.ReadFile(context.Background(), "/mnt/tank/apps/reconciler-test/docker-compose.yaml")
	if err == nil {
		t.Fatal("expected an error for an unexpected core.download result")
	}
	if !strings.Contains(err.Error(), "unexpected result shape") {
		t.Errorf("error = %q, want the result-shape report", err.Error())
	}
	if strings.Contains(err.Error(), "SYNTHETIC-N3-SHAPE") {
		t.Errorf("error = %q, the raw reply was echoed", err.Error())
	}
}

func TestReadFileUnexpectedJobIDDoesNotLeakToken(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	srv.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
		if req.Method == "core.download" {
			return success(req.ID, json.RawMessage(`["not-an-id", "https://truenas.invalid/_download/abc?auth_token=***"]`)), true
		}
		return srv.dispatch(req)
	}
	_, err := c.ReadFile(context.Background(), "/mnt/tank/apps/reconciler-test/docker-compose.yaml")
	if err == nil {
		t.Fatal("expected an error for an unexpected job id")
	}
	if !strings.Contains(err.Error(), "unexpected job id") {
		t.Errorf("error = %q, want the job-id report", err.Error())
	}
	if strings.Contains(err.Error(), "SYNTHETIC-N3-JOB") {
		t.Errorf("error = %q, the download URL was echoed", err.Error())
	}
}

func TestReadFileUnusableDownloadURLDoesNotLeakToken(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	srv.setJob(104, "SUCCESS", "")
	srv.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
		if req.Method == "core.download" {
			return success(req.ID, json.RawMessage(`[104, "http://[::1]:namedport/_download/abc?auth_token=***"]`)), true
		}
		return srv.dispatch(req)
	}
	_, err := c.ReadFile(context.Background(), "/mnt/tank/apps/reconciler-test/docker-compose.yaml")
	if err == nil {
		t.Fatal("expected an error for an unusable download URL")
	}
	if !strings.Contains(err.Error(), "unusable download URL") {
		t.Errorf("error = %q, want the unusable-URL report", err.Error())
	}
	if strings.Contains(err.Error(), "SYNTHETIC-N3-URL") {
		t.Errorf("error = %q, the download URL was echoed", err.Error())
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
