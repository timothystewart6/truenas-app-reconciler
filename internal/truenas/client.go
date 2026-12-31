package truenas

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
)

// DefaultDialTimeout bounds how long a new WebSocket connection may take to
// establish. Per-call deadlines are expressed by callers with contexts.
const DefaultDialTimeout = 15 * time.Second

// DefaultAPIVersion selects the wss://host/api/<version> endpoint. "current"
// follows the server's current API; a pinned value such as "25.10.5" gives
// deterministic behavior.
const DefaultAPIVersion = "current"

// Identity is one set of TrueNAS credentials. The reconciler should use two:
// a scoped app identity with APPS_READ/APPS_WRITE for app operations, and a
// separate transfer identity with FULL_ADMIN for file write and readback,
// because filesystem.put and filesystem.get both require FULL_ADMIN and no
// client-callable scoped write path exists in 25.10.
type Identity struct {
	// APIKey authenticates requests. It is required, injected by the
	// caller, and never logged.
	APIKey string

	// Username is the account the API key belongs to. It is sent with the
	// API_KEY_PLAIN login mechanism.
	Username string
}

// Config configures a Client.
type Config struct {
	// BaseURL is the TrueNAS web interface URL, for example
	// "https://truenas.example". The scheme must be http or https.
	BaseURL string

	// App authenticates app lifecycle and query operations. It should hold
	// a scoped identity with APPS_READ and APPS_WRITE; it is not required
	// to have FULL_ADMIN.
	App Identity

	// Transfer authenticates file write and readback. It must hold a
	// FULL_ADMIN identity because filesystem.put and filesystem.get both
	// require FULL_ADMIN. When empty, file operations fall back to the App
	// identity, which only works if that identity is FULL_ADMIN.
	Transfer Identity

	// APIVersion selects the API endpoint version, for example "25.10.5".
	// Empty uses DefaultAPIVersion ("current").
	APIVersion string

	// TLSConfig optionally customizes TLS for both HTTPS and WSS
	// connections. When nil, verified defaults are used. The same settings
	// apply to the WebSocket upgrade and to HTTPS requests.
	TLSConfig *tls.Config

	// HTTPClient is an optional pre-configured HTTP client used for the
	// WebSocket upgrades and HTTPS file transfer endpoints. When nil, a
	// client with sane timeouts and the Config TLS settings is created.
	HTTPClient *http.Client

	// DialTimeout bounds WebSocket connection establishment. Zero uses
	// DefaultDialTimeout.
	DialTimeout time.Duration
}

// Client is a TrueNAS middleware API client. It holds one WebSocket session
// per identity, created lazily on first use and closed with Close. It is
// safe for concurrent use.
type Client struct {
	app      *session
	transfer *session
}

// session is one authenticated JSON-RPC WebSocket connection. The middleware
// API has no handshake or auth message; the first call is auth.login_ex.
type session struct {
	baseURL  *url.URL
	apiKey   string
	username string
	apiVer   string
	http     *http.Client
	dialTO   time.Duration

	mu      sync.Mutex // guards conn state
	conn    *websocket.Conn
	logged  bool
	closed  bool
	nextID  atomic.Int64
	pending map[int64]chan callOutcome

	// loginMu serializes lazy handshakes so concurrent first calls wait for
	// the in-flight auth.login_ex instead of issuing duplicate logins on the
	// same connection.
	loginMu sync.Mutex

	// readLimit bounds a single inbound WebSocket message. coder/websocket
	// defaults to 32768 bytes, below the 64 KiB authenticated server bound,
	// which could drop a large app.query response mid-message.
	readLimit int64

	writeMu sync.Mutex // serializes writes on the connection
}

// rpcRequest is a JSON-RPC 2.0 request.
type rpcRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int64  `json:"id"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// rpcResponse is a JSON-RPC 2.0 response or notification.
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

// callOutcome is the result delivered to a waiting call: either a correlated
// JSON-RPC response or a transport failure wrapped in ErrConnection.
type callOutcome struct {
	resp rpcResponse
	err  error
}

// New validates cfg and returns a Client. It does not contact the network;
// WebSocket connections and login happen on first use. Use Version or Ping
// to verify connectivity.
func New(cfg Config) (*Client, error) {
	if cfg.BaseURL == "" {
		return nil, errors.New("truenas: BaseURL is required")
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil {
		return nil, fmt.Errorf("truenas: invalid BaseURL: %w", err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("truenas: BaseURL scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("truenas: BaseURL must include a host")
	}
	if cfg.App.APIKey == "" {
		return nil, errors.New("truenas: App.APIKey is required")
	}
	if cfg.App.Username == "" {
		return nil, errors.New("truenas: App.Username is required")
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		tlsCfg := cfg.TLSConfig
		if tlsCfg == nil {
			tlsCfg = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		httpClient = &http.Client{
			Transport: &http.Transport{
				TLSClientConfig:     tlsCfg,
				TLSHandshakeTimeout: DefaultDialTimeout,
				DialContext:         (&net.Dialer{Timeout: DefaultDialTimeout}).DialContext,
			},
		}
	}

	dialTO := cfg.DialTimeout
	if dialTO <= 0 {
		dialTO = DefaultDialTimeout
	}

	apiVer := cfg.APIVersion
	if apiVer == "" {
		apiVer = DefaultAPIVersion
	}

	transfer := cfg.Transfer
	if transfer.APIKey == "" {
		transfer = cfg.App
	}

	c := &Client{}
	c.app = newSession(u, cfg.App, apiVer, httpClient, dialTO)
	if transfer.Username == "" {
		transfer.Username = cfg.App.Username
	}
	c.transfer = newSession(u, transfer, apiVer, httpClient, dialTO)
	return c, nil
}

func newSession(base *url.URL, id Identity, apiVer string, hc *http.Client, dialTO time.Duration) *session {
	return &session{
		baseURL:   base,
		apiKey:    id.APIKey,
		username:  id.Username,
		apiVer:    apiVer,
		http:      hc,
		dialTO:    dialTO,
		pending:   map[int64]chan callOutcome{},
		readLimit: 128 * 1024,
	}
}

// wsURL returns the versioned WebSocket endpoint URL derived from the base
// URL, for example wss://truenas.example/api/current.
func (s *session) wsURL() string {
	u := *s.baseURL
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	}
	u.Path = "/api/" + s.apiVer
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

// urlFor returns an absolute URL for a server-relative reference such as
// "/_upload" or "/_download/<id>?auth_token=***".
func (c *Client) urlFor(s *session, ref string) string {
	u, err := s.baseURL.Parse(ref)
	if err != nil {
		return s.baseURL.String() + ref
	}
	return u.String()
}

// Close closes the underlying WebSocket connections. It is safe to call
// multiple times. Pending calls fail with ErrConnection.
func (c *Client) Close() error {
	var firstErr error
	for _, s := range []*session{c.app, c.transfer} {
		if err := s.close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *session) close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	conn := s.conn
	s.conn = nil
	s.logged = false
	pending := s.pending
	s.pending = map[int64]chan callOutcome{}
	s.mu.Unlock()

	for _, ch := range pending {
		select {
		case ch <- callOutcome{err: errSessionClosed}:
		default:
		}
	}

	if conn != nil {
		return conn.CloseNow()
	}
	return nil
}

// ensureConn dials and logs in if needed.
func (s *session) ensureConn(ctx context.Context) (*websocket.Conn, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errSessionClosed
	}
	if s.conn != nil && s.logged {
		conn := s.conn
		s.mu.Unlock()
		return conn, nil
	}
	s.mu.Unlock()

	s.mu.Lock()
	if s.conn == nil {
		dialCtx, cancel := context.WithTimeout(ctx, s.dialTO)
		conn, resp, err := websocket.Dial(dialCtx, s.wsURL(), &websocket.DialOptions{
			HTTPClient: s.http,
		})
		cancel()
		if err != nil {
			s.mu.Unlock()
			if resp != nil {
				return nil, fmt.Errorf("%w: dial %s: %w (HTTP %d)", ErrConnection, s.wsURL(), err, resp.StatusCode)
			}
			return nil, fmt.Errorf("%w: dial %s: %w", ErrConnection, s.wsURL(), err)
		}
		conn.SetReadLimit(s.readLimit)
		s.conn = conn
		go s.readLoop(conn)
	}
	conn := s.conn
	s.mu.Unlock()

	if err := s.login(ctx, conn); err != nil {
		s.close()
		return nil, err
	}
	return conn, nil
}

// login performs the auth.login_ex API_KEY_PLAIN handshake. An AUTH_ERR
// result maps to ErrUnauthorized.
func (s *session) login(ctx context.Context, conn *websocket.Conn) error {
	s.mu.Lock()
	if s.logged {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	// Serialize the handshake: concurrent callers block here until the first
	// login finishes, then reuse the authenticated connection.
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	s.mu.Lock()
	if s.logged {
		s.mu.Unlock()
		return nil
	}
	if s.closed {
		s.mu.Unlock()
		return errSessionClosed
	}
	s.mu.Unlock()

	params := []any{map[string]any{
		"mechanism": "API_KEY_PLAIN",
		"username":  s.username,
		"api_key":   s.apiKey,
		"login_options": map[string]any{
			"user_info": true,
		},
	}}
	raw, err := s.callRaw(ctx, conn, "auth.login_ex", params)
	if err != nil {
		return err
	}

	var result struct {
		ResponseTypes string `json:"response_type"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return fmt.Errorf("%w: unexpected login_ex result: %w", ErrConnection, err)
	}
	switch result.ResponseTypes {
	case "SUCCESS":
		s.mu.Lock()
		s.logged = true
		s.mu.Unlock()
		return nil
	case "AUTH_ERR":
		return fmt.Errorf("%w: auth.login_ex rejected the API key (AUTH_ERR)", ErrUnauthorized)
	default:
		return fmt.Errorf("truenas: unsupported auth.login_ex response_type %q", result.ResponseTypes)
	}
}

// readLoop dispatches responses to waiting calls and fails all pending calls
// when the connection dies.
func (s *session) readLoop(conn *websocket.Conn) {
	for {
		_, data, err := conn.Read(context.Background())
		if err != nil {
			s.mu.Lock()
			s.conn = nil
			s.logged = false
			pending := s.pending
			s.pending = map[int64]chan callOutcome{}
			s.mu.Unlock()
			failErr := fmt.Errorf("%w: connection closed: %v", ErrConnection, err)
			for _, ch := range pending {
				select {
				case ch <- callOutcome{err: failErr}:
				default:
				}
			}
			return
		}

		var resp rpcResponse
		if err := json.Unmarshal(data, &resp); err != nil {
			continue // not JSON-RPC; ignore
		}
		if resp.ID == nil {
			continue // notification (collection_update, notify_unsubscribed, ...)
		}
		s.mu.Lock()
		ch, ok := s.pending[*resp.ID]
		if ok {
			delete(s.pending, *resp.ID)
		}
		s.mu.Unlock()
		if ok {
			select {
			case ch <- callOutcome{resp: resp}:
			default:
			}
		}
	}
}

// call sends method/params and waits for the correlated response.
func (s *session) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	conn, err := s.ensureConn(ctx)
	if err != nil {
		return nil, err
	}
	return s.callRaw(ctx, conn, method, params)
}

func (s *session) callRaw(ctx context.Context, conn *websocket.Conn, method string, params any) (json.RawMessage, error) {
	id := s.nextID.Add(1)
	req := rpcRequest{JSONRPC: "2.0", ID: id, Method: method, Params: params}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, fmt.Errorf("truenas: marshal %s: %w", method, err)
	}

	ch := make(chan callOutcome, 1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errSessionClosed
	}
	if s.conn == nil {
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: no active connection", ErrConnection)
	}
	s.pending[id] = ch
	s.mu.Unlock()

	s.writeMu.Lock()
	writeErr := conn.Write(ctx, websocket.MessageText, data)
	s.writeMu.Unlock()

	if writeErr != nil {
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, fmt.Errorf("%w: write %s: %w", ErrConnection, method, writeErr)
	}

	// The pending entry is removed by readLoop when the response is
	// delivered; removing it here would race with a fast response.
	select {
	case outcome := <-ch:
		if outcome.err != nil {
			return nil, outcome.err
		}
		resp := outcome.resp
		if resp.Error != nil {
			return nil, &APIError{
				Method:  method,
				Code:    resp.Error.Code,
				Message: resp.Error.Message,
				Data:    string(resp.Error.Data),
			}
		}
		return resp.Result, nil
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.pending, id)
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}
