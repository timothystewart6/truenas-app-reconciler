package truenas

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

// mockServer is an httptest server that speaks the verified SCALE 25.10
// JSON-RPC WebSocket contract plus the HTTPS file transfer endpoints. It is
// driven by fixture files in testdata/.
type mockServer struct {
	*httptest.Server

	mu           sync.Mutex
	uploads      []uploadRecord
	downloadHits int
	jobWaitErr   *rpcError // when set, core.job_wait returns this error
	jobWaitGate  chan struct{}

	dispatchFn func(req *rpcRequest) (*rpcResponse, bool)

	fixtures map[string]json.RawMessage
}

type uploadRecord struct {
	Auth        string
	ContentType string
	DataPart    []byte
	FilePart    []byte
}

func newMockServer(t *testing.T) *mockServer {
	t.Helper()
	m := &mockServer{
		fixtures: map[string]json.RawMessage{},
	}
	for _, name := range []string{"login_success.json", "app_query.json", "container_ids.json", "jobs.json", "download_result.json"} {
		data, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		m.fixtures[name] = data
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/current", m.handleWS)
	mux.HandleFunc("/api/25.10.5", m.handleWS)
	mux.HandleFunc("/_upload", m.handleUpload)
	mux.HandleFunc("/_download/abc", m.handleDownload)
	m.Server = httptest.NewServer(mux)
	t.Cleanup(m.Close)
	return m
}

func (m *mockServer) fixture(t *testing.T, name string) json.RawMessage {
	t.Helper()
	raw, ok := m.fixtures[name]
	if !ok {
		t.Fatalf("missing fixture %s", name)
	}
	return raw
}

func (m *mockServer) handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()

	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		var req rpcRequest
		if err := json.Unmarshal(data, &req); err != nil {
			continue
		}
		dispatch := m.dispatch
		if m.dispatchFn != nil {
			dispatch = m.dispatchFn
		}
		resp, ok := dispatch(&req)
		if !ok {
			continue
		}
		out, err := json.Marshal(resp)
		if err != nil {
			continue
		}
		if err := conn.Write(context.Background(), websocket.MessageText, out); err != nil {
			return
		}
	}
}

func (m *mockServer) dispatch(req *rpcRequest) (*rpcResponse, bool) {
	switch req.Method {
	case "auth.login_ex":
		return success(req.ID, m.fixtures["login_success.json"]), true
	case "system.version":
		return success(req.ID, json.RawMessage(`"TrueNAS-25.10.1"`)), true
	case "core.ping":
		return success(req.ID, json.RawMessage(`"pong"`)), true
	case "app.query":
		return success(req.ID, m.fixtures["app_query.json"]), true
	case "app.container_ids":
		return success(req.ID, m.fixtures["container_ids.json"]), true
	case "app.create", "app.update", "app.redeploy", "app.start", "app.stop":
		return success(req.ID, json.RawMessage(`101`)), true
	case "core.get_jobs":
		return success(req.ID, m.fixtures["jobs.json"]), true
	case "core.job_wait":
		m.mu.Lock()
		jobErr := m.jobWaitErr
		gate := m.jobWaitGate
		m.mu.Unlock()
		if gate != nil {
			<-gate // block until the test releases it
		}
		if jobErr != nil {
			return errorResp(req.ID, jobErr), true
		}
		return success(req.ID, json.RawMessage(`true`)), true
	case "core.job_abort":
		return success(req.ID, json.RawMessage(`true`)), true
	case "core.download":
		return success(req.ID, m.fixtures["download_result.json"]), true
	}
	return errorResp(req.ID, &rpcError{Code: errCodeMethodMissing, Message: "method not found: " + req.Method}), true
}

func success(id int64, result json.RawMessage) *rpcResponse {
	return &rpcResponse{JSONRPC: "2.0", ID: &id, Result: result}
}

func errorResp(id int64, e *rpcError) *rpcResponse {
	return &rpcResponse{JSONRPC: "2.0", ID: &id, Error: e}
}

func (m *mockServer) handleUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	rec := uploadRecord{
		Auth:        r.Header.Get("Authorization"),
		ContentType: r.Header.Get("Content-Type"),
	}
	if f, _, err := r.FormFile("data"); err == nil {
		rec.DataPart, _ = io.ReadAll(f)
		f.Close()
	}
	if f, _, err := r.FormFile("file"); err == nil {
		rec.FilePart, _ = io.ReadAll(f)
		f.Close()
	}
	m.mu.Lock()
	m.uploads = append(m.uploads, rec)
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.Write([]byte(`{"job_id": 105}`))
}

func (m *mockServer) handleDownload(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	m.downloadHits++
	m.mu.Unlock()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write([]byte("services:\n  web:\n    image: nginx:alpine\n"))
}

// spyServer records the last request method and params for payload
// assertions.
type spyServer struct {
	*mockServer
	mu         sync.Mutex
	seenMethod string
	seenParams string
	create     map[string]any
}

func newSpyServer(t *testing.T) *spyServer {
	t.Helper()
	m := newMockServer(t)
	s := &spyServer{mockServer: m, create: map[string]any{}}
	m.dispatchFn = s.dispatch
	return s
}

func (s *spyServer) dispatch(req *rpcRequest) (*rpcResponse, bool) {
	s.mu.Lock()
	s.seenMethod = req.Method
	if req.Params != nil {
		if data, err := json.Marshal(req.Params); err == nil {
			s.seenParams = string(data)
		}
	}
	if req.Method == "app.create" && req.Params != nil {
		if data, err := json.Marshal(req.Params); err == nil {
			var params []any
			if err := json.Unmarshal(data, &params); err == nil && len(params) > 0 {
				if m, ok := params[0].(map[string]any); ok {
					s.create = m
				}
			}
		}
	}
	s.mu.Unlock()
	return s.mockServer.dispatch(req)
}

func (s *spyServer) lastMethod() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seenMethod
}

func (s *spyServer) lastParamsString() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seenParams
}

func (s *spyServer) lastCreate() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.create
}

// rejectingServer answers auth.login_ex with AUTH_ERR.
func newRejectingServer(t *testing.T) *mockServer {
	t.Helper()
	m := newMockServer(t)
	m.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
		if req.Method == "auth.login_ex" {
			return success(req.ID, json.RawMessage(`{"response_type":"AUTH_ERR"}`)), true
		}
		return m.dispatch(req)
	}
	return m
}
