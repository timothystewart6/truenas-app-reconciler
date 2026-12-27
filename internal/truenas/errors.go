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
// the session expired; both map to ErrUnauthorized. The ENOENT mapping for
// missing resources is source-informed but pending live verification; see
// docs/contract.md.
func (e *APIError) Is(target error) bool {
	if e.Code != errCodeTrueNASCall {
		return false
	}
	switch target {
	case ErrNotFound:
		return containsErrName(e.Data, errNameNotFound)
	case ErrUnauthorized:
		return containsErrName(e.Data, errNameNotAuthenticated) || containsErrName(e.Data, errNameSessionExpired)
	}
	return false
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
