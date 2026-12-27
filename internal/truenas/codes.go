package truenas

// JSON-RPC 2.0 and TrueNAS middleware error codes verified against SCALE
// 25.10 (TS-25.10.10) upstream source. See docs/contract.md.
const (
	errCodeInvalidJSON   = -32700 // INVALID_JSON
	errCodeInvalidReq    = -32600 // INVALID_REQUEST
	errCodeMethodMissing = -32601 // METHOD_NOT_FOUND
	errCodeInvalidParams = -32602 // INVALID_PARAMS; ValidationErrors arrive as EINVAL with extra details
	errCodeInternal      = -32603 // INTERNAL
	errCodeTooMany       = -32000 // TOO_MANY; method concurrency semaphore exceeded
	errCodeTrueNASCall   = -32001 // TRUENAS_CALL_ERROR; data carries {error, errname, reason, trace, extra}
)

// Middleware errnames carried in TRUENAS_CALL_ERROR data. ENOTAUTHENTICATED
// means auth is required; EACCES means the session expired. The ENOENT
// mapping for missing resources is source-informed but pending live
// verification.
const (
	errNameNotAuthenticated = "ENOTAUTHENTICATED"
	errNameSessionExpired   = "EACCES"
	errNameNotFound         = "ENOENT"
)
