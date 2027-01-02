package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/coder/websocket"
)

// fakeMiddleware is a local fake of the verified SCALE middleware contract,
// just enough for the entry point to run end to end: the JSON-RPC WebSocket
// endpoint with auth.login_ex, app.query, app.config, app.create,
// app.redeploy, core.get_jobs, core.job_wait, and core.download, plus the
// HTTPS multipart /_upload and the token download route. It keeps real state
// for apps and files, records mutation calls, and supports failure injection.
// It is test-only and never contacts a real system.
type fakeMiddleware struct {
	*httptest.Server

	mu    sync.Mutex
	apps  map[string]fakeApp
	files map[string][]byte
	jobs  map[int]fakeJob
	calls []string

	nextJob        int
	redeployJobErr string // when set, app.redeploy jobs fail with this message
	// dockerStatus is the state reported by docker.status; empty uses
	// RUNNING.
	dockerStatus string
	// redeployContainers, when non-nil, replaces an app's containers on a
	// successful app.redeploy, modeling compose up recreating them.
	redeployContainers []any
	rpcErrTemplate     string          // when set, app.query fails with this RPC error message
	downloadResult     json.RawMessage // when set, core.download returns this raw result

	// puts records each filesystem.put upload in order, so tests can assert
	// the protection flow (empty-body protected writes, modes, append)
	// without changing the call-name surface that callsFor reads.
	puts []putRecord
	// mkdirRequests records each filesystem.mkdir request in order.
	mkdirRequests []mkdirRequest
	// permChanges records each filesystem.setperm request in order.
	permChanges []permChange
	// fileModes tracks POSIX permission bits per stored file; paths without
	// an entry report 0600, mirroring seeded protected files. setFileMode
	// installs an exposed mode for drift scenarios.
	fileModes map[string]uint32
}

// putRecord is one recorded filesystem.put upload.
type putRecord struct {
	path    string
	mode    int
	append  bool
	bodyLen int
}

// mkdirRequest is one recorded filesystem.mkdir request.
type mkdirRequest struct {
	path string
	mode string
}

// permChange is one recorded filesystem.setperm request.
type permChange struct {
	path string
	mode string
}

type fakeApp struct {
	state     string
	config    map[string]any
	customApp bool
	// containers models the live containers reported through
	// active_workloads; nil reports an empty container list.
	containers []any
}

type fakeJob struct {
	state  string
	errMsg string
}

func newFakeMiddleware(t *testing.T) *fakeMiddleware {
	t.Helper()
	f := &fakeMiddleware{
		apps:      map[string]fakeApp{},
		files:     map[string][]byte{},
		jobs:      map[int]fakeJob{},
		fileModes: map[string]uint32{},
		nextJob:   100,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/current", f.handleWS)
	mux.HandleFunc("/_upload", f.handleUpload)
	mux.HandleFunc("/_download/", f.handleDownload)
	f.Server = httptest.NewServer(mux)
	t.Cleanup(f.Close)
	return f
}

// setApp installs a custom app row with the given state and stored config.
func (f *fakeMiddleware) setApp(name, state string, config map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.apps[name] = fakeApp{state: state, config: config, customApp: true}
}

// setCatalogApp installs a catalog (non-custom) app row.
func (f *fakeMiddleware) setCatalogApp(name, state string, config map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.apps[name] = fakeApp{state: state, config: config, customApp: false}
}

// setDockerStatus sets the state reported by docker.status.
func (f *fakeMiddleware) setDockerStatus(state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dockerStatus = state
}

// setFile seeds dataset file content.
func (f *fakeMiddleware) setFile(path string, content []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[path] = content
}

// setFileMode installs the POSIX permission bits the fake reports for a
// seeded file, reproducing a world-readable destination.
func (f *fakeMiddleware) setFileMode(path string, mode uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fileModes[path] = mode
}

// fileMode reports the recorded permission bits for a path (0600 for files
// without an entry).
func (f *fakeMiddleware) fileMode(path string) uint32 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if m, ok := f.fileModes[path]; ok {
		return m
	}
	return 0o600
}

// putRecords returns a copy of the recorded filesystem.put uploads, in order.
func (f *fakeMiddleware) putRecords() []putRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]putRecord(nil), f.puts...)
}

// permChangesSeen returns a copy of the recorded filesystem.setperm requests.
func (f *fakeMiddleware) permChangesSeen() []permChange {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]permChange(nil), f.permChanges...)
}

// mkdirRequestsSeen returns a copy of the recorded filesystem.mkdir requests.
func (f *fakeMiddleware) mkdirRequestsSeen() []mkdirRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]mkdirRequest(nil), f.mkdirRequests...)
}

// getFile returns the stored content of a dataset path.
func (f *fakeMiddleware) getFile(path string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	content, ok := f.files[path]
	return content, ok
}

// callsFor returns the recorded method calls.
func (f *fakeMiddleware) callsFor(method string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if c == method {
			out = append(out, c)
		}
	}
	return out
}

// callLog returns a copy of the recorded calls.
func (f *fakeMiddleware) callLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// setRedeployErr injects a redeploy job failure message.
func (f *fakeMiddleware) setRedeployErr(msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.redeployJobErr = msg
}

// setContainers installs the live containers reported for an app.
func (f *fakeMiddleware) setContainers(name string, containers []any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if app, ok := f.apps[name]; ok {
		app.containers = containers
		f.apps[name] = app
	}
}

// setRPCErr injects an app.query RPC error message.
func (f *fakeMiddleware) setRPCErr(msg string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rpcErrTemplate = msg
}

// setDownloadResult overrides the core.download result with raw JSON.
func (f *fakeMiddleware) setDownloadResult(raw json.RawMessage) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.downloadResult = raw
}

func (f *fakeMiddleware) record(method string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, method)
}

func (f *fakeMiddleware) addJob(state, errMsg string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextJob++
	id := f.nextJob
	f.jobs[id] = fakeJob{state: state, errMsg: errMsg}
	return id
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      int64           `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      *int64          `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (f *fakeMiddleware) handleWS(w http.ResponseWriter, r *http.Request) {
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
		f.record(req.Method)
		resp := f.dispatch(&req)
		if resp == nil {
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

func (f *fakeMiddleware) dispatch(req *rpcRequest) *rpcResponse {
	id := req.ID
	ok := func(result any) *rpcResponse {
		data, _ := json.Marshal(result)
		return &rpcResponse{JSONRPC: "2.0", ID: &id, Result: data}
	}
	switch req.Method {
	case "auth.login_ex":
		return ok(map[string]any{
			"response_type": "SUCCESS",
			"user_info":     map[string]any{"username": "reconciler", "groups": []any{}},
		})
	case "app.query":
		f.mu.Lock()
		rpcErr := f.rpcErrTemplate
		f.mu.Unlock()
		if rpcErr != "" {
			return &rpcResponse{JSONRPC: "2.0", ID: &id, Error: &rpcError{Code: -32603, Message: rpcErr}}
		}
		var params []json.RawMessage
		if err := json.Unmarshal(req.Params, &params); err != nil || len(params) == 0 {
			return ok([]any{})
		}
		name := paramNameFilter(params[0])
		retrieveConfig := false
		limit, offset := 0, 0
		if len(params) > 1 {
			var opts struct {
				Extra struct {
					RetrieveConfig bool `json:"retrieve_config"`
				} `json:"extra"`
				Limit  int `json:"limit"`
				Offset int `json:"offset"`
			}
			if err := json.Unmarshal(params[1], &opts); err == nil {
				retrieveConfig = opts.Extra.RetrieveConfig
				limit, offset = opts.Limit, opts.Offset
			}
		}
		f.mu.Lock()
		names := make([]string, 0, len(f.apps))
		for appName := range f.apps {
			names = append(names, appName)
		}
		sort.Strings(names)
		var rows []map[string]any
		for _, appName := range names {
			app := f.apps[appName]
			if name != "" && appName != name {
				continue
			}
			details := app.containers
			if details == nil {
				details = []any{}
			}
			row := map[string]any{
				"name":       appName,
				"state":      app.state,
				"custom_app": app.customApp,
				"active_workloads": map[string]any{
					"containers":        len(details),
					"container_details": details,
				},
			}
			if retrieveConfig {
				row["config"] = app.config
			}
			rows = append(rows, row)
		}
		f.mu.Unlock()
		if offset > len(rows) {
			offset = len(rows)
		}
		rows = rows[offset:]
		if limit > 0 && limit < len(rows) {
			rows = rows[:limit]
		}
		if rows == nil {
			rows = []map[string]any{}
		}
		return ok(rows)
	case "filesystem.stat":
		var params []string
		if err := json.Unmarshal(req.Params, &params); err != nil || len(params) == 0 {
			return ok(map[string]any{})
		}
		statPath := params[0]
		f.mu.Lock()
		_, exists := f.files[statPath]
		isDir := false
		if !exists {
			// Synthesize a trusted parent-directory entry for any path that
			// directly contains a stored file, mirroring the middleware:
			// directories exist independently of the files table.
			for k := range f.files {
				if path.Dir(k) == statPath {
					isDir = true
					break
				}
			}
		}
		f.mu.Unlock()
		if !exists && !isDir {
			return &rpcResponse{
				JSONRPC: "2.0",
				ID:      &id,
				Error: &rpcError{
					Code:    -32001,
					Message: "Path " + statPath + " not found",
					Data:    json.RawMessage(`{"errname":"ENOENT"}`),
				},
			}
		}
		if isDir {
			return ok(map[string]any{"type": "DIRECTORY", "mode": 0o755, "uid": 0, "realpath": statPath, "acl": false})
		}
		f.mu.Lock()
		mode, hasMode := f.fileModes[statPath]
		f.mu.Unlock()
		if !hasMode {
			mode = 0o600
		}
		return ok(map[string]any{"type": "FILE", "mode": mode, "uid": 0, "realpath": statPath, "acl": false})
	case "filesystem.setperm":
		var args []map[string]any
		if err := json.Unmarshal(req.Params, &args); err == nil && len(args) > 0 {
			if p, ok := args[0]["path"].(string); ok {
				modeStr, _ := args[0]["mode"].(string)
				f.mu.Lock()
				f.permChanges = append(f.permChanges, permChange{path: p, mode: modeStr})
				f.mu.Unlock()
				if parsed, err := strconv.ParseInt(modeStr, 8, 32); err == nil {
					f.mu.Lock()
					f.fileModes[p] = uint32(parsed)
					f.mu.Unlock()
				}
			}
		}
		return ok(f.addJob("SUCCESS", ""))
	case "filesystem.mkdir":
		var args []map[string]any
		if err := json.Unmarshal(req.Params, &args); err == nil && len(args) > 0 {
			if p, ok := args[0]["path"].(string); ok {
				opts, _ := args[0]["options"].(map[string]any)
				mode, _ := opts["mode"].(string)
				f.mu.Lock()
				f.mkdirRequests = append(f.mkdirRequests, mkdirRequest{path: p, mode: mode})
				f.mu.Unlock()
			}
		}
		// The fake does not model directory state; report success so the
		// client-side protection flow proceeds.
		return ok(nil)
	case "docker.status":
		f.mu.Lock()
		state := f.dockerStatus
		f.mu.Unlock()
		if state == "" {
			state = "RUNNING"
		}
		return ok(map[string]any{"status": state, "description": "ok"})
	case "app.config":
		var params []string
		if err := json.Unmarshal(req.Params, &params); err != nil || len(params) == 0 {
			return ok(map[string]any{})
		}
		f.mu.Lock()
		app, found := f.apps[params[0]]
		f.mu.Unlock()
		if !found {
			return ok(map[string]any{})
		}
		return ok(app.config)
	case "app.create":
		var params []map[string]any
		if err := json.Unmarshal(req.Params, &params); err != nil || len(params) == 0 {
			return ok(0)
		}
		payload := params[0]
		name, _ := payload["app_name"].(string)
		config, _ := payload["custom_compose_config"].(map[string]any)
		if config == nil {
			config = map[string]any{}
		}
		f.setApp(name, "RUNNING", config)
		return ok(f.addJob("SUCCESS", ""))
	case "app.redeploy":
		f.mu.Lock()
		jobErr := f.redeployJobErr
		f.mu.Unlock()
		if jobErr != "" {
			return ok(f.addJob("FAILED", jobErr))
		}
		if f.redeployContainers != nil {
			f.mu.Lock()
			for name, app := range f.apps {
				app.containers = f.redeployContainers
				f.apps[name] = app
			}
			f.mu.Unlock()
		}
		return ok(f.addJob("SUCCESS", ""))
	case "core.get_jobs":
		return ok(f.jobsResult(req))
	case "core.job_wait":
		// The verified legacy_jobs=true behavior: core.job_wait is itself a
		// job method and answers with a wrapper job id immediately.
		wrapper := f.addJob("RUNNING", "")
		return ok(wrapper)
	case "core.download":
		// core.download runs filesystem.get as a job and answers with the job
		// id and a single-use download URL.
		f.mu.Lock()
		override := f.downloadResult
		f.mu.Unlock()
		if override != nil {
			return ok(override)
		}
		var params []json.RawMessage
		if err := json.Unmarshal(req.Params, &params); err != nil || len(params) < 2 {
			return ok([]any{0, ""})
		}
		var args []string
		if err := json.Unmarshal(params[1], &args); err != nil || len(args) == 0 {
			return ok([]any{0, ""})
		}
		path := args[0]
		f.mu.Lock()
		_, found := f.files[path]
		f.mu.Unlock()
		if !found {
			jobID := f.addJob("FAILED", fmt.Sprintf("%s is not a file", path))
			return ok([]any{jobID, "/_download/missing?auth_token=***"})
		}
		jobID := f.addJob("SUCCESS", "")
		dlURL := "/_download/" + url.PathEscape(path) + "?auth_token=***"
		return ok([]any{jobID, dlURL})
	}
	return &rpcResponse{JSONRPC: "2.0", ID: &id, Error: &rpcError{Code: -32601, Message: "method not found: " + req.Method}}
}

// paramNameFilter extracts the name equality filter value, if present.
func paramNameFilter(raw json.RawMessage) string {
	var filters []json.RawMessage
	if err := json.Unmarshal(raw, &filters); err != nil {
		return ""
	}
	for _, filter := range filters {
		var clause []string
		if err := json.Unmarshal(filter, &clause); err != nil || len(clause) != 3 {
			continue
		}
		if clause[0] == "name" && clause[1] == "=" {
			return clause[2]
		}
	}
	return ""
}

// jobsResult answers core.get_jobs from the job table, honoring the verified
// [[["id","=",ID]]] filter shape.
func (f *fakeMiddleware) jobsResult(req *rpcRequest) []any {
	var params []json.RawMessage
	if err := json.Unmarshal(req.Params, &params); err != nil || len(params) == 0 {
		return []any{}
	}
	var filterList []json.RawMessage
	if err := json.Unmarshal(params[0], &filterList); err != nil || len(filterList) == 0 {
		return []any{}
	}
	var clause []json.RawMessage
	if err := json.Unmarshal(filterList[0], &clause); err != nil || len(clause) != 3 {
		return []any{}
	}
	var wantID int
	if err := json.Unmarshal(clause[2], &wantID); err != nil {
		return []any{}
	}
	f.mu.Lock()
	job, found := f.jobs[wantID]
	f.mu.Unlock()
	if !found {
		return []any{}
	}
	entry := map[string]any{
		"id":       wantID,
		"state":    job.state,
		"progress": map[string]any{"percent": 100.0, "description": "done"},
	}
	if job.errMsg != "" {
		entry["error"] = job.errMsg
	}
	return []any{entry}
}

// handleUpload stores the uploaded file through filesystem.put semantics: the
// multipart data part carries the JSON call metadata and the file part carries
// the content.
func (f *fakeMiddleware) handleUpload(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	dataPart, _, err := r.FormFile("data")
	if err != nil {
		http.Error(w, "missing data part", http.StatusBadRequest)
		return
	}
	defer dataPart.Close()
	metaBytes, err := io.ReadAll(dataPart)
	if err != nil {
		http.Error(w, "read data part", http.StatusBadRequest)
		return
	}
	var meta struct {
		Method string            `json:"method"`
		Params []json.RawMessage `json:"params"`
	}
	if err := json.Unmarshal(metaBytes, &meta); err != nil || meta.Method != "filesystem.put" || len(meta.Params) == 0 {
		http.Error(w, "unexpected filesystem.put metadata", http.StatusBadRequest)
		return
	}
	var path string
	if err := json.Unmarshal(meta.Params[0], &path); err != nil || path == "" {
		http.Error(w, "unexpected filesystem.put path", http.StatusBadRequest)
		return
	}
	// A put with no mode option mirrors the middleware skipping its post-write
	// chmod entirely: the recorded mode is 0 (not requested), an existing
	// file keeps its mode, and a new file lands at the umask default 0644.
	mode := 0
	hasMode := false
	appendMode := false
	if len(meta.Params) > 1 {
		var opts map[string]any
		if err := json.Unmarshal(meta.Params[1], &opts); err == nil {
			if m, ok := opts["mode"].(float64); ok {
				mode = int(m)
				hasMode = true
			}
			appendMode, _ = opts["append"].(bool)
		}
	}
	filePart, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "missing file part", http.StatusBadRequest)
		return
	}
	defer filePart.Close()
	content, err := io.ReadAll(filePart)
	if err != nil {
		http.Error(w, "read file part", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	// append=true opens for append: an empty-body protect put never touches
	// existing content. A requested mode is applied after the body lands,
	// mirroring the middleware's post-write chmod; no mode requested keeps
	// the existing mode and lands a new file at 0644. (Inlined: setFile
	// takes the same mutex.)
	if !(appendMode && len(content) == 0) {
		_, existed := f.files[path]
		f.files[path] = content
		if hasMode {
			f.fileModes[path] = uint32(mode)
		} else if !existed {
			if _, has := f.fileModes[path]; !has {
				f.fileModes[path] = 0o644
			}
		}
	}
	f.puts = append(f.puts, putRecord{path: path, mode: mode, append: appendMode, bodyLen: len(content)})
	f.mu.Unlock()
	f.record("filesystem.put")
	jobID := f.addJob("SUCCESS", "")
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"job_id": jobID})
}

// handleDownload serves the stored content for a filesystem.get download URL.
func (f *fakeMiddleware) handleDownload(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/_download/")
	if name == "missing" {
		http.NotFound(w, r)
		return
	}
	path, err := url.PathUnescape(name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	f.mu.Lock()
	content, found := f.files[path]
	f.mu.Unlock()
	if !found {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Write(content)
}
