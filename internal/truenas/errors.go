package truenas

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Errors returned by Client methods.
var (
	// ErrNotFound reports that the requested app, file, or job does not
	// exist on the TrueNAS system.
	ErrNotFound = errors.New("truenas: not found")

	// ErrUnauthorized reports that the API key was rejected or the session
	// is no longer authenticated.
	ErrUnauthorized = errors.New("truenas: unauthorized")

	// ErrConnection reports a transport-level failure: the WebSocket could
	// not be established, was closed unexpectedly, or a request could not
	// be correlated with a response.
	ErrConnection = errors.New("truenas: connection error")
)

// errSessionClosed marks a permanent session closure (Client.Close). It
// wraps ErrConnection so errors.Is(err, ErrConnection) still matches, while
// internal callers can distinguish permanent closure from the transient
// transport failures that are safe to retry.
var errSessionClosed = fmt.Errorf("%w: session closed", ErrConnection)

// APIError is an error response returned by a TrueNAS middleware method.
// Code and Message carry the values reported by the server; Method names
// the RPC method that produced the error.
type APIError struct {
	Method  string
	Code    int
	Message string
	Data    string
}

func (e *APIError) Error() string {
	if e.Data != "" {
		return fmt.Sprintf("truenas: %s failed: code %d: %s (%s)", e.Method, e.Code, e.Message, e.Data)
	}
	return fmt.Sprintf("truenas: %s failed: code %d: %s", e.Method, e.Code, e.Message)
}

// Is maps TRUENAS_CALL_ERROR errnames to the sentinels above so callers can
// use errors.Is. ENOTAUTHENTICATED means auth is required and EACCES means
// the session expired; both map to ErrUnauthorized. The missing-file error
// for filesystem.get is scoped to ReadFile's job handling rather than mapped
// here, because CallError defaults errno to EFAULT; see docs/contract.md.
func (e *APIError) Is(target error) bool {
	if e.Code != errCodeTrueNASCall || target != ErrUnauthorized {
		return false
	}
	return containsErrName(e.Data, errNameNotAuthenticated) || containsErrName(e.Data, errNameSessionExpired)
}

// containsErrName reports whether a TRUENAS_CALL_ERROR data payload names
// the given errname.
func containsErrName(data, name string) bool {
	var payload struct {
		ErrName string `json:"errname"`
	}
	if err := json.Unmarshal([]byte(data), &payload); err != nil {
		return false
	}
	return payload.ErrName == name
}

// isErrName reports whether err is a TRUENAS_CALL_ERROR whose data payload
// names the given errno. The match is deliberately scoped like isFileMissing:
// only the errname in the structured error data decides, so unrelated
// EFAULT-bearing failures never map onto exists/not-found semantics.
func isErrName(err error, name string) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != errCodeTrueNASCall {
		return false
	}
	return containsErrName(apiErr.Data, name)
}
