package truenas

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

// mockJob is one job entry in the mock's job table.
type mockJob struct {
	state  string
	errMsg string
}

// callRecord ties a method call to the identity that logged in on its
// connection, so tests can assert session ownership.
type callRecord struct {
	user   string
	method string
}

// mockServer is an httptest server that speaks the verified SCALE 25.10
// JSON-RPC WebSocket contract plus the HTTPS file transfer endpoints. It
// reproduces the behaviors that matter for the contract:
//
//   - core.job_wait under legacy_jobs=true returns a wrapper job id instead
//     of waiting, so a correct client must poll core.get_jobs instead.
//   - core.get_jobs answers from a mutable job table keyed by id.
//   - each connection remembers the identity that logged in, and calls are
//     recorded per identity.
//   - /api/current and the pinned /api/v25.10.5 route are both served.
type mockServer struct {
	*httptest.Server

	mu           sync.Mutex
	uploads      []uploadRecord
	downloadHits int
	calls        []callRecord
	paths        []string
	jobs         map[int]mockJob
	nextWrapper  int

	jobWaitErr   *rpcError
	blockMethod  string        // when set, this method blocks until blockRelease
	blockSeen    chan struct{} // closed when the blocked method arrives
	blockRelease chan struct{} // closed by the test to unblock

	dispatchFn func(req *rpcRequest) (*rpcResponse, bool)

	// uploadErrStatus, when non-zero, makes /_upload reply with that HTTP
	// status and the uploadErrBody text instead of a job id, so tests can
	// assert the client never echoes server-side body content on failure.
	uploadErrStatus int
	uploadErrBody   string

	// appRows is the app.query table honored by the mock; appQueryOffsets
	// records the offset option seen on each app.query call.
	appRows         []map[string]any
	appQueryOffsets []int
	// appQueryOptions records the query options of each app.query call, so
	// tests can assert the select projection and extra.retrieve_config.
	appQueryOptions []map[string]any
	// dockerStatusState is the state reported by docker.status; empty uses
	// RUNNING.
	dockerStatusState string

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
		jobs:         map[int]mockJob{},
		nextWrapper:  900,
		fixtures:     map[string]json.RawMessage{},
		blockSeen:    make(chan struct{}),
		blockRelease: make(chan struct{}),
	}
	for _, name := range []string{"login_success.json", "app_query.json", "container_ids.json", "download_result.json"} {
		data, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatalf("read fixture %s: %v", name, err)
		}
		m.fixtures[name] = data
	}
	if err := json.Unmarshal(m.fixtures["app_query.json"], &m.appRows); err != nil {
		t.Fatalf("decode app_query fixture: %v", err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/current", m.handleWS)
	mux.HandleFunc("/api/v25.10.5", m.handleWS)
	mux.HandleFunc("/_upload", m.handleUpload)
	mux.HandleFunc("/_download/abc", m.handleDownload)
	m.Server = httptest.NewServer(mux)
	t.Cleanup(m.Close)
	return m
}

// setJob installs or updates a job entry.
func (m *mockServer) setJob(id int, state, errMsg string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobs[id] = mockJob{state: state, errMsg: errMsg}
}

// callsFor returns the recorded calls made by one identity.
func (m *mockServer) callsFor(user string) []callRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []callRecord
	for _, c := range m.calls {
		if c.user == user {
			out = append(out, c)
		}
	}
	return out
}

// jobWaitCalls reports how many core.job_wait calls the server saw.
func (m *mockServer) jobWaitCalls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		if c.method == "core.job_wait" {
			n++
		}
	}
	return n
}

// countMethod reports how many calls of one method the server saw,
// across every identity.
func (m *mockServer) countMethod(method string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, c := range m.calls {
		if c.method == method {
			n++
		}
	}
	return n
}

func (m *mockServer) recordCall(user, method string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, callRecord{user: user, method: method})
}

func (m *mockServer) recordPath(path string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.paths = append(m.paths, path)
}

func (m *mockServer) handleWS(w http.ResponseWriter, r *http.Request) {
	m.recordPath(r.URL.Path)
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()

	user := ""
	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			return
		}
		var req rpcRequest
		if err := json.Unmarshal(data, &req); err != nil {
			continue
		}
		if req.Method == "auth.login_ex" {
			var params []map[string]any
			if err := json.Unmarshal(mustMarshal(req.Params), &params); err == nil && len(params) > 0 {
				if u, ok := params[0]["username"].(string); ok {
					user = u
				}
			}
		}
		m.recordCall(user, req.Method)

		m.mu.Lock()
		block := m.blockMethod != "" && req.Method == m.blockMethod
		m.mu.Unlock()
		if block {
			close(m.blockSeen)
			<-m.blockRelease
			// Kill the connection while the call is in flight.
			conn.CloseNow()
			m.mu.Lock()
			m.blockMethod = ""
			m.mu.Unlock()
			return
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

func mustMarshal(v any) json.RawMessage {
	data, _ := json.Marshal(v)
	return data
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
		return success(req.ID, m.appsResult(req)), true
	case "docker.status":
		m.mu.Lock()
		state := m.dockerStatusState
		m.mu.Unlock()
		if state == "" {
			state = "RUNNING"
		}
		return success(req.ID, json.RawMessage(fmt.Sprintf(`{"status":%q,"description":"ok"}`, state))), true
	case "app.container_ids":
		return success(req.ID, m.fixtures["container_ids.json"]), true
	case "app.create", "app.update", "app.redeploy", "app.start", "app.stop":
		return success(req.ID, json.RawMessage(`101`)), true
	case "core.get_jobs":
		return success(req.ID, m.jobsResult(req)), true
	case "core.job_wait":
		// Reproduce the legacy_jobs=true behavior verified from upstream:
		// core.job_wait is itself a @job method and returns a wrapper job
		// id immediately instead of waiting. A correct client must not rely
		// on this for completion.
		m.mu.Lock()
		m.nextWrapper++
		wrapper := m.nextWrapper
		m.mu.Unlock()
		m.setJob(wrapper, "RUNNING", "")
		return success(req.ID, json.RawMessage(fmtInt(wrapper))), true
	case "core.job_abort":
		// Plain api_method, no @job wrapper, returns null.
		return success(req.ID, json.RawMessage(`null`)), true
	case "core.download":
		return success(req.ID, m.fixtures["download_result.json"]), true
	}
	return errorResp(req.ID, &rpcError{Code: errCodeMethodMissing, Message: "method not found: " + req.Method}), true
}

// jobsResult answers core.get_jobs from the job table, honoring the
// [["id","=",ID]] filter shape.
func (m *mockServer) jobsResult(req *rpcRequest) json.RawMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	var params []any
	if err := json.Unmarshal(mustMarshal(req.Params), &params); err != nil || len(params) == 0 {
		return json.RawMessage(`[]`)
	}
	filterList, ok := params[0].([]any)
	if !ok || len(filterList) == 0 {
		return json.RawMessage(`[]`)
	}
	filter, ok := filterList[0].([]any)
	if !ok || len(filter) != 3 {
		return json.RawMessage(`[]`)
	}
	wantID, ok := filter[2].(float64)
	if !ok {
		return json.RawMessage(`[]`)
	}
	job, ok := m.jobs[int(wantID)]
	if !ok {
		return json.RawMessage(`[]`)
	}
	entry := map[string]any{
		"id":       int(wantID),
		"state":    job.state,
		"progress": map[string]any{"percent": 100.0, "description": "done"},
	}
	if job.errMsg != "" {
		entry["error"] = job.errMsg
	}
	data, _ := json.Marshal([]any{entry})
	return data
}

// appsResult answers app.query from the app table, honoring the supported
// filter shape (one filters argument with [field, op, value] triples) and
// the select/offset/limit query options. Recorded offsets let tests assert
// pagination without silent truncation.
func (m *mockServer) appsResult(req *rpcRequest) json.RawMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	var params []any
	if err := json.Unmarshal(mustMarshal(req.Params), &params); err != nil || len(params) == 0 {
		return json.RawMessage(`[]`)
	}
	rows := m.appRows
	if filters, ok := params[0].([]any); ok {
		for _, f := range filters {
			clause, ok := f.([]any)
			if !ok || len(clause) != 3 {
				continue
			}
			field, _ := clause[0].(string)
			op, _ := clause[1].(string)
			if field == "name" && op == "=" {
				var kept []map[string]any
				for _, row := range rows {
					if row["name"] == clause[2] {
						kept = append(kept, row)
					}
				}
				rows = kept
			}
		}
	}
	var limit, offset int
	if len(params) > 1 {
		if opts, ok := params[1].(map[string]any); ok {
			m.appQueryOptions = append(m.appQueryOptions, opts)
			if v, ok := opts["offset"].(float64); ok {
				offset = int(v)
			}
			if v, ok := opts["limit"].(float64); ok {
				limit = int(v)
			}
		}
	}
	if offset > len(rows) {
		offset = len(rows)
	}
	rows = rows[offset:]
	if limit > 0 && limit < len(rows) {
		rows = rows[:limit]
	}
	m.appQueryOffsets = append(m.appQueryOffsets, offset)
	data, _ := json.Marshal(rows)
	return json.RawMessage(data)
}

// appQueryOffsetsSeen returns the offset option of each app.query call, in
// order.
func (m *mockServer) appQueryOffsetsSeen() []int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int(nil), m.appQueryOffsets...)
}

// appQueryOptionsSeen returns the query options of each app.query call, in
// order.
func (m *mockServer) appQueryOptionsSeen() []map[string]any {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]map[string]any(nil), m.appQueryOptions...)
}

// setDockerStatus sets the state reported by docker.status.
func (m *mockServer) setDockerStatus(state string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dockerStatusState = state
}

// setApps installs count synthetic app entries named reconciler-app-N, for
// pagination tests that need more than one page.
func (m *mockServer) setApps(count int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.appRows = nil
	for i := 0; i < count; i++ {
		m.appRows = append(m.appRows, map[string]any{
			"name":  fmt.Sprintf("reconciler-app-%03d", i),
			"state": "RUNNING",
			"active_workloads": map[string]any{
				"containers":        1,
				"container_details": []any{},
			},
		})
	}
}

func fmtInt(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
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
	status, body := m.uploadErrStatus, m.uploadErrBody
	m.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
		if body != "" {
			w.Write([]byte(body))
		}
		return
	}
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
	mu              sync.Mutex
	seenMethod      string
	seenParams      string
	create          map[string]any
	update          map[string]any
	appQueryFilters []any
	appQueryOptions map[string]any
}

func newSpyServer(t *testing.T) *spyServer {
	t.Helper()
	m := newMockServer(t)
	s := &spyServer{mockServer: m, create: map[string]any{}, update: map[string]any{}}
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
	if req.Method == "app.query" && req.Params != nil {
		var params []any
		if err := json.Unmarshal(mustMarshal(req.Params), &params); err == nil {
			if len(params) > 0 {
				if f, ok := params[0].([]any); ok {
					s.appQueryFilters = f
				}
			}
			if len(params) > 1 {
				if o, ok := params[1].(map[string]any); ok {
					s.appQueryOptions = o
				}
			}
		}
	}
	if req.Method == "app.update" && req.Params != nil {
		if data, err := json.Marshal(req.Params); err == nil {
			var params []any
			if err := json.Unmarshal(data, &params); err == nil && len(params) > 1 {
				if m, ok := params[1].(map[string]any); ok {
					s.update = m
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

func (s *spyServer) lastAppQueryFilters() []any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appQueryFilters
}

func (s *spyServer) lastAppQueryOptions() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.appQueryOptions
}

func (s *spyServer) lastUpdate() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.update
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
