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
// means auth is required; EACCES means the session expired.
//
// filesystem.get reports a missing file as CallError("{path} is not a file")
// with the default EFAULT errno. CallError defaults errno to EFAULT whenever
// no explicit errno is given, so EFAULT is not mapped globally to
// ErrNotFound; the mapping is scoped to the filesystem.get job error in
// ReadFile. See docs/contract.md.
const (
	errNameNotAuthenticated = "ENOTAUTHENTICATED"
	errNameSessionExpired   = "EACCES"
	// EEXIST and ENOENT name the errno a scoped CallError carries for an
	// already-existing path (filesystem.mkdir) and a missing path
	// (filesystem.stat), verified against TS-25.10.10. Both matches are
	// scoped by isErrName so unrelated failures never map onto these
	// semantics. See docs/contract.md.
	errNameEEXIST = "EEXIST"
	errNameENOENT = "ENOENT"
)
