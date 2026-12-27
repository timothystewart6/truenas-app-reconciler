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

	if _, err := c.UpdateApp(context.Background(), "reconciler-test", "services: {}\n"); err != nil {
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
}

func TestWaitJobFailureAndCancel(t *testing.T) {
	srv := newMockServer(t)
	c, _ := New(testConfig(t, srv))
	defer c.Close()

	// Failure: job 102 FAILED; mock returns TRUENAS_CALL_ERROR for waits.
	srv.mu.Lock()
	srv.jobWaitErr = &rpcError{
		Code:    errCodeTrueNASCall,
		Message: "job failed",
		Data:    json.RawMessage(`{"errname":"ECOMPOSE"}`),
	}
	srv.mu.Unlock()

	err := c.WaitJob(context.Background(), JobHandle{ID: 102})
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expected APIError, got %v", err)
	}
	if apiErr.Code != errCodeTrueNASCall {
		t.Fatalf("code = %d", apiErr.Code)
	}

	// Cancel: gate blocks the server; client ctx expires; job keeps running.
	srv.mu.Lock()
	srv.jobWaitErr = nil
	gate := make(chan struct{})
	srv.jobWaitGate = gate
	srv.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err = c.WaitJob(ctx, JobHandle{ID: 103})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded, got %v", err)
	}
	// Release the gate so the mock can serve the next request, then verify
	// Abort is independent of the canceled wait.
	close(gate)
	srv.mu.Lock()
	srv.jobWaitGate = nil
	srv.mu.Unlock()
	if err := c.Abort(context.Background(), JobHandle{ID: 103}); err != nil {
		t.Fatalf("abort: %v", err)
	}
}

func TestErrorMapping(t *testing.T) {
	notFound := &APIError{
		Code: errCodeTrueNASCall,
		Data: `{"errname":"ENOENT","reason":"no such file"}`,
	}
	if !errors.Is(notFound, ErrNotFound) {
		t.Fatal("ENOENT should map to ErrNotFound")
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
