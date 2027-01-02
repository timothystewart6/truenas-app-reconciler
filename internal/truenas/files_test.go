package truenas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// decodeUploadMeta parses the filesystem.put metadata part of a recorded
// upload and returns the decoded params.
func decodeUploadMeta(t *testing.T, srv *mockServer, uploadIdx int) (string, []any) {
	t.Helper()
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if uploadIdx >= len(srv.uploads) {
		t.Fatalf("upload %d not recorded (have %d)", uploadIdx, len(srv.uploads))
	}
	var meta struct {
		Method string `json:"method"`
		Params []any  `json:"params"`
	}
	if err := json.Unmarshal(srv.uploads[uploadIdx].DataPart, &meta); err != nil {
		t.Fatalf("decode upload meta: %v", err)
	}
	return meta.Method, meta.Params
}

func TestWriteFileUploadsMode384WithoutAppend(t *testing.T) {
	srv := newMockServer(t)
	c, err := New(Config{
		BaseURL:  srv.URL,
		App:      Identity{APIKey: "k", Username: "u"},
		Transfer: Identity{APIKey: "k", Username: "u"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	const path = "/mnt/apps/test/compose.yaml"
	if _, err := c.WriteFile(context.Background(), path, bytes.NewReader([]byte("services: {}\n"))); err != nil {
		t.Fatal(err)
	}
	method, params := decodeUploadMeta(t, srv, 0)
	if method != "filesystem.put" {
		t.Fatalf("method = %q, want filesystem.put", method)
	}
	if len(params) != 2 {
		t.Fatalf("params len = %d, want 2", len(params))
	}
	if params[0] != path {
		t.Errorf("params[0] = %v, want %q", params[0], path)
	}
	opts, ok := params[1].(map[string]any)
	if !ok {
		t.Fatalf("params[1] is %T, want options object", params[1])
	}
	if opts["mode"] != float64(384) {
		t.Errorf("mode = %v, want 384 (0o600)", opts["mode"])
	}
	if _, present := opts["append"]; present {
		t.Error("content write must not carry append")
	}
}

func TestProtectFileEmptyBodyCreateOnly(t *testing.T) {
	srv := newMockServer(t)
	c, err := New(Config{
		BaseURL:  srv.URL,
		App:      Identity{APIKey: "k", Username: "u"},
		Transfer: Identity{APIKey: "k", Username: "u"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	const path = "/mnt/apps/test/compose.yaml"
	if _, err := c.ProtectFile(context.Background(), path); err != nil {
		t.Fatal(err)
	}

	method, params := decodeUploadMeta(t, srv, 0)
	if method != "filesystem.put" {
		t.Fatalf("method = %q", method)
	}
	opts := params[1].(map[string]any)
	if opts["mode"] != float64(384) {
		t.Errorf("mode = %v, want 384", opts["mode"])
	}
	if _, present := opts["append"]; present {
		t.Error("the append option is gone: an existing destination is tightened via setperm, never an empty-body put")
	}
	srv.mu.Lock()
	body := srv.uploads[0].FilePart
	srv.mu.Unlock()
	if len(body) != 0 {
		t.Errorf("body len = %d, want 0 (empty-body pre-create)", len(body))
	}
}

func TestWriteFileOrdinaryOmitsMode(t *testing.T) {
	srv := newMockServer(t)
	c, err := New(Config{
		BaseURL:  srv.URL,
		App:      Identity{APIKey: "k", Username: "u"},
		Transfer: Identity{APIKey: "k", Username: "u"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	const path = "/mnt/apps/test/compose.yaml"
	if _, err := c.WriteFileOrdinary(context.Background(), path, bytes.NewReader([]byte("services: {}\n"))); err != nil {
		t.Fatal(err)
	}
	method, params := decodeUploadMeta(t, srv, 0)
	if method != "filesystem.put" {
		t.Fatalf("method = %q, want filesystem.put", method)
	}
	if params[0] != path {
		t.Errorf("params[0] = %v, want %q", params[0], path)
	}
	opts, ok := params[1].(map[string]any)
	if !ok {
		t.Fatalf("params[1] is %T, want options object", params[1])
	}
	if _, present := opts["mode"]; present {
		t.Errorf("ordinary write must not request a mode, got %v; the middleware must skip the post-write chmod", opts["mode"])
	}
	if _, present := opts["append"]; present {
		t.Error("ordinary write must not carry append")
	}
	srv.mu.Lock()
	body := srv.uploads[0].FilePart
	srv.mu.Unlock()
	if string(body) != "services: {}\n" {
		t.Error("the content body was not uploaded unchanged")
	}
}

func TestUploadFailureNeverEchoesBody(t *testing.T) {
	srv := newMockServer(t)
	srv.mu.Lock()
	srv.uploadErrStatus = http.StatusBadGateway
	srv.uploadErrBody = "upstream internal trace dump SENTINEL"
	srv.mu.Unlock()
	c, err := New(Config{
		BaseURL:  srv.URL,
		App:      Identity{APIKey: "k", Username: "u"},
		Transfer: Identity{APIKey: "k", Username: "u"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, err = c.WriteFile(context.Background(), "/mnt/apps/test/compose.yaml", bytes.NewReader([]byte("x")))
	if err == nil {
		t.Fatal("expected the upload failure to propagate")
	}
	if !strings.Contains(err.Error(), "HTTP 502") {
		t.Errorf("error = %v, want the status code as the diagnostic", err)
	}
	if strings.Contains(err.Error(), "SENTINEL") || strings.Contains(err.Error(), "upstream") {
		t.Error("the server body was echoed into the error")
	}
}

func TestStatRejectsMissingOrCorruptMetadata(t *testing.T) {
	const sentinel = "reply-sentinel"
	cases := []struct {
		name        string
		drop        string
		negativeUID bool
	}{
		{name: "missing type", drop: "type"},
		{name: "missing mode", drop: "mode"},
		{name: "missing uid", drop: "uid"},
		{name: "missing realpath", drop: "realpath"},
		{name: "missing acl", drop: "acl"},
		{name: "negative uid", drop: "", negativeUID: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newMockServer(t)
			srv.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
				if req.Method != "filesystem.stat" {
					return srv.dispatch(req)
				}
				result := map[string]any{
					"type": "FILE", "mode": 33188, "uid": 0,
					"realpath": "/mnt/apps/test/" + sentinel, "acl": false,
				}
				if tc.drop != "" {
					delete(result, tc.drop)
				}
				if tc.negativeUID {
					result["uid"] = -1
				}
				raw, _ := json.Marshal(result)
				return success(req.ID, raw), true
			}
			c, err := New(Config{
				BaseURL:  srv.URL,
				App:      Identity{APIKey: "k", Username: "u"},
				Transfer: Identity{APIKey: "k", Username: "u"},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()

			_, err = c.Stat(context.Background(), "/mnt/apps/test/compose.yaml")
			if err == nil {
				t.Fatal("expected a fail-closed error for missing or corrupt metadata")
			}
			if strings.Contains(err.Error(), sentinel) {
				t.Error("the reply content was echoed into the error")
			}
		})
	}
}

func TestSetPermParamsAndJobHandle(t *testing.T) {
	srv := newMockServer(t)
	var paramsSeen any
	srv.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
		if req.Method != "filesystem.setperm" {
			return srv.dispatch(req)
		}
		paramsSeen = req.Params
		return success(req.ID, json.RawMessage("42")), true
	}
	c, err := New(Config{
		BaseURL:  srv.URL,
		App:      Identity{APIKey: "k", Username: "u"},
		Transfer: Identity{APIKey: "k", Username: "u"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	const path = "/mnt/apps/test/compose.yaml"
	h, err := c.SetPerm(context.Background(), path, "0600")
	if err != nil {
		t.Fatal(err)
	}
	if h.ID != 42 {
		t.Errorf("job id = %d, want 42", h.ID)
	}
	raw, _ := json.Marshal(paramsSeen)
	var args []map[string]any
	if err := json.Unmarshal(raw, &args); err != nil || len(args) != 1 {
		t.Fatalf("setperm params = %s, want a single arguments object", raw)
	}
	if args[0]["path"] != path {
		t.Errorf("path = %v, want %q", args[0]["path"], path)
	}
	if args[0]["mode"] != "0600" {
		t.Errorf("mode = %v, want string \"0600\"", args[0]["mode"])
	}
	opts, _ := args[0]["options"].(map[string]any)
	if opts == nil {
		t.Fatalf("options missing in %v", args[0])
	}
	if opts["recursive"] != false {
		t.Errorf("recursive = %v, want false", opts["recursive"])
	}
	if opts["stripacl"] != false {
		t.Errorf("stripacl = %v, want false", opts["stripacl"])
	}
	for _, key := range []string{"uid", "gid", "user", "group"} {
		if v, present := args[0][key]; present && v != nil {
			t.Errorf("%s = %v, must stay unset so ownership never changes", key, v)
		}
	}
}

func TestSetPermPropagatesErrors(t *testing.T) {
	srv := newMockServer(t)
	srv.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
		if req.Method != "filesystem.setperm" {
			return srv.dispatch(req)
		}
		return errorResp(req.ID, &rpcError{
			Code: errCodeTrueNASCall, Message: "Non-trivial ACL present",
			Data: json.RawMessage(`{"errname":"EINVAL"}`),
		}), true
	}
	c, err := New(Config{
		BaseURL:  srv.URL,
		App:      Identity{APIKey: "k", Username: "u"},
		Transfer: Identity{APIKey: "k", Username: "u"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, err = c.SetPerm(context.Background(), "/mnt/apps/test/compose.yaml", "0600")
	if err == nil {
		t.Fatal("expected the setperm failure to propagate")
	}
}

func TestStatMapsENOENTScoped(t *testing.T) {
	srv := newMockServer(t)
	var seen []string
	srv.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
		if req.Method != "filesystem.stat" {
			return srv.dispatch(req)
		}
		seen = append(seen, req.Method)
		params, _ := json.Marshal(req.Params)
		var paths []string
		_ = json.Unmarshal(params, &paths)
		if len(paths) > 0 && paths[0] == "/mnt/apps/missing" {
			return errorResp(req.ID, &rpcError{
				Code: errCodeTrueNASCall, Message: "Path /mnt/apps/missing not found",
				Data: json.RawMessage(`{"errname":"ENOENT"}`),
			}), true
		}
		result, _ := json.Marshal(map[string]any{
			"type": "FILE", "mode": 33188, "uid": 0, "realpath": paths[0], "acl": false,
		})
		return success(req.ID, result), true
	}
	c, err := New(Config{
		BaseURL:  srv.URL,
		App:      Identity{APIKey: "k", Username: "u"},
		Transfer: Identity{APIKey: "k", Username: "u"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	ctx := context.Background()
	_, err = c.Stat(ctx, "/mnt/apps/missing")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing path: err = %v, want ErrNotFound", err)
	}
	st, err := c.Stat(ctx, "/mnt/apps/test/compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if st.Type != "FILE" || st.Mode != 0o644 || st.ACL {
		t.Errorf("stat = %+v, want FILE/0644/no-ACL", st)
	}
	if st.Realpath != "/mnt/apps/test/compose.yaml" {
		t.Errorf("realpath = %q", st.Realpath)
	}
}

func TestStatDoesNotMapOtherErrnamesToNotFound(t *testing.T) {
	srv := newMockServer(t)
	srv.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
		if req.Method != "filesystem.stat" {
			return srv.dispatch(req)
		}
		return errorResp(req.ID, &rpcError{
			Code: errCodeTrueNASCall, Message: "operation not permitted",
			Data: json.RawMessage(`{"errname":"EPERM"}`),
		}), true
	}
	c, err := New(Config{
		BaseURL:  srv.URL,
		App:      Identity{APIKey: "k", Username: "u"},
		Transfer: Identity{APIKey: "k", Username: "u"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	_, err = c.Stat(context.Background(), "/mnt/apps/locked")
	if errors.Is(err, ErrNotFound) {
		t.Fatalf("EPERM must not map to ErrNotFound, got %v", err)
	}
	if err == nil {
		t.Fatal("expected an error")
	}
}

func TestMkdirProtectedParamsAndEEXISTTolerance(t *testing.T) {
	srv := newMockServer(t)
	var paramsSeen any
	srv.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
		if req.Method != "filesystem.mkdir" {
			return srv.dispatch(req)
		}
		paramsSeen = req.Params
		return errorResp(req.ID, &rpcError{
			Code: errCodeTrueNASCall, Message: "path already exists",
			Data: json.RawMessage(`{"errname":"EEXIST"}`),
		}), true
	}
	c, err := New(Config{
		BaseURL:  srv.URL,
		App:      Identity{APIKey: "k", Username: "u"},
		Transfer: Identity{APIKey: "k", Username: "u"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	const path = "/mnt/apps/newapp"
	if err := c.MkdirProtected(context.Background(), path); err != nil {
		t.Fatalf("EEXIST must be tolerated, got %v", err)
	}
	raw, _ := json.Marshal(paramsSeen)
	var args []map[string]any
	if err := json.Unmarshal(raw, &args); err != nil || len(args) != 1 {
		t.Fatalf("mkdir params = %s, want a single arguments object", raw)
	}
	if args[0]["path"] != path {
		t.Errorf("path = %v, want %q", args[0]["path"], path)
	}
	opts, _ := args[0]["options"].(map[string]any)
	if opts == nil {
		t.Fatalf("options missing in %v", args[0])
	}
	if opts["mode"] != "0700" {
		t.Errorf("mode = %v, want string \"0700\"", opts["mode"])
	}
	if opts["raise_chmod_error"] != true {
		t.Errorf("raise_chmod_error = %v, want true", opts["raise_chmod_error"])
	}
}

func TestMkdirProtectedPropagatesOtherErrors(t *testing.T) {
	srv := newMockServer(t)
	srv.dispatchFn = func(req *rpcRequest) (*rpcResponse, bool) {
		if req.Method != "filesystem.mkdir" {
			return srv.dispatch(req)
		}
		return errorResp(req.ID, &rpcError{
			Code: errCodeTrueNASCall, Message: "path not permitted",
			Data: json.RawMessage(`{"errname":"EPERM"}`),
		}), true
	}
	c, err := New(Config{
		BaseURL:  srv.URL,
		App:      Identity{APIKey: "k", Username: "u"},
		Transfer: Identity{APIKey: "k", Username: "u"},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	err = c.MkdirProtected(context.Background(), "/etc/newdir")
	if err == nil {
		t.Fatal("EPERM must propagate (fail closed)")
	}
}
