package truenas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"strings"
)

// isFileMissing reports whether a filesystem.get job error describes a
// missing file. filesystem.get raises CallError("{path} is not a file"), and
// CallError defaults its errno to EFAULT, so the job error text carries the
// "is not a file" reason. The match is scoped to that reason on purpose: a
// blanket EFAULT match would also catch unrelated EFAULT-bearing failures
// (for example a permission oddity, a special file, or a directory) and map
// them to ErrNotFound, which the reconciler reads as "absent, safe to
// overwrite". See docs/contract.md, which records this exact scoping.
func isFileMissing(jobErr string) bool {
	return strings.Contains(jobErr, "is not a file")
}

// privateFileMode is the POSIX mode a secret-capable destination receives
// through filesystem.put (0o600): readable and writable by the root transfer
// identity only. Rendered Compose documents that reference deployment-time
// variables can contain resolved secret bytes, so those destinations are
// never world-readable. The middleware applies the mode with a post-write
// chmod, so ProtectFile and the Stat-verification flow in internal/reconcile
// establish the protection before secret bytes are uploaded; see
// docs/contract.md.
const privateFileMode = 384 // 0o600

// WriteFile uploads content to path via the supported multipart
// POST /_upload endpoint, which invokes filesystem.put with mode 0600. It is
// the secret-capable write: callers pair it with the protection flow in
// internal/reconcile so the destination is protected before and after the
// upload. It requires FULL_ADMIN; scoped accounts get metadata-only
// filesystem access. The middleware creates parent directories. No checksum
// travels on the wire; callers that need integrity should read the file back
// with ReadFile. It returns the job that performs the write.
func (c *Client) WriteFile(ctx context.Context, path string, r io.Reader) (JobHandle, error) {
	return c.putFile(ctx, path, r, privateFileMode)
}

// WriteFileOrdinary uploads content through the same filesystem.put flow
// WITHOUT requesting a mode: the middleware then skips its post-write chmod
// entirely, an existing file keeps whatever mode it already has (so a
// protected 0600 file is never relaxed by a rewrite), and a new file lands at
// the umask default. It is the ordinary write for managed content with no
// evidence of secret capability, preserving the pre-protection behavior.
func (c *Client) WriteFileOrdinary(ctx context.Context, path string, r io.Reader) (JobHandle, error) {
	return c.putFile(ctx, path, r, 0)
}

// ProtectFile pre-creates a missing destination protected: it writes an empty
// body through the same filesystem.put path with mode 0600. The middleware's
// post-write chmod means the protected mode lands only after the (empty) body
// is on disk, so callers must Stat-verify the mode before uploading real
// content. An existing path is never rewritten by this call: the reconciler
// tightens existing destinations through filesystem.setperm instead, which
// changes the mode without any content write.
func (c *Client) ProtectFile(ctx context.Context, path string) (JobHandle, error) {
	return c.putFile(ctx, path, bytes.NewReader(nil), privateFileMode)
}

// putFile performs the multipart upload. mode 0 requests no mode at all, so
// the middleware skips its post-write chmod; any other value is the POSIX
// mode the middleware applies after the body lands.
func (c *Client) putFile(ctx context.Context, path string, r io.Reader, mode int) (JobHandle, error) {
	if path == "" || !strings.HasPrefix(path, "/") {
		return JobHandle{}, fmt.Errorf("truenas: file path must be absolute")
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	dataPart, err := mw.CreateFormFile("data", "data")
	if err != nil {
		return JobHandle{}, fmt.Errorf("truenas: build upload: %w", err)
	}
	options := map[string]any{}
	if mode != 0 {
		options["mode"] = mode
	}
	meta, err := json.Marshal(map[string]any{
		"method": "filesystem.put",
		"params": []any{path, options},
	})
	if err != nil {
		return JobHandle{}, fmt.Errorf("truenas: build upload: %w", err)
	}
	if _, err := dataPart.Write(meta); err != nil {
		return JobHandle{}, fmt.Errorf("truenas: build upload: %w", err)
	}

	filePart, err := mw.CreateFormFile("file", "file")
	if err != nil {
		return JobHandle{}, fmt.Errorf("truenas: build upload: %w", err)
	}
	if _, err := io.Copy(filePart, r); err != nil {
		return JobHandle{}, fmt.Errorf("truenas: read upload: %w", err)
	}
	if err := mw.Close(); err != nil {
		return JobHandle{}, fmt.Errorf("truenas: build upload: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.urlFor(c.transfer, "/_upload"), &buf)
	if err != nil {
		return JobHandle{}, fmt.Errorf("truenas: build upload request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.transfer.apiKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())

	resp, err := c.transfer.http.Do(req)
	if err != nil {
		return JobHandle{}, fmt.Errorf("%w: POST /_upload: %w", ErrConnection, err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return JobHandle{}, fmt.Errorf("%w: POST /_upload: %w", ErrConnection, err)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return JobHandle{}, fmt.Errorf("%w: POST /_upload rejected (HTTP %d)", ErrUnauthorized, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		// The response body is untrusted server content and may carry
		// server-internal text, so it is never echoed; the status code is
		// the whole diagnostic.
		return JobHandle{}, fmt.Errorf("truenas: POST /_upload failed: HTTP %d", resp.StatusCode)
	}

	var out struct {
		JobID int `json:"job_id"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return JobHandle{}, fmt.Errorf("truenas: POST /_upload: unexpected response: %w", err)
	}
	// The upload job runs under the transfer session, so the handle carries
	// that owner and Job/WaitJob/Abort route to the transfer session.
	return JobHandle{ID: out.JobID, owner: jobOwnerTransfer}, nil
}

// FileStat is the filesystem metadata subset the reconciler's write-protection
// policy consumes. It never carries file content. Mode holds only the POSIX
// permission bits (st_mode & 0o777). UID is the owner user id: TrueNAS
// middleware file operations run as root, so a managed destination that is not
// root-owned fails the protection policy closed. Every field is required:
// Stat rejects a reply that omits or corrupts any gate input instead of
// decoding a missing value as zero, because a zero mode would pass the
// protection gate and a zero uid would pass the root-ownership gate.
type FileStat struct {
	Type     string // FILE | DIRECTORY | SYMLINK | OTHER
	Mode     uint32
	UID      uint32
	Realpath string
	ACL      bool // an extended ACL is present on the entry
}

// Stat returns filesystem metadata for path via filesystem.stat. A missing
// path maps to ErrNotFound, scoped to the structured ENOENT errname so
// unrelated failures never read as absent. The deployed stat requires
// FILESYSTEM_ATTRS_READ (subsumed by the FULL_ADMIN transfer identity); it is
// the evidence source for the protection gates: type, mode, uid, realpath,
// and the acl presence flag.
func (c *Client) Stat(ctx context.Context, path string) (*FileStat, error) {
	if path == "" || !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("truenas: file path must be absolute")
	}
	raw, err := c.transfer.call(ctx, "filesystem.stat", []any{path})
	if err != nil {
		if isErrName(err, errNameENOENT) {
			return nil, fmt.Errorf("%w: file %q does not exist on the server", ErrNotFound, path)
		}
		return nil, err
	}
	var st struct {
		Type     *string `json:"type"`
		Mode     *int    `json:"mode"`
		UID      *int    `json:"uid"`
		Realpath *string `json:"realpath"`
		ACL      *bool   `json:"acl"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		// The reply is untrusted server content; never echo it.
		return nil, errors.New("truenas: filesystem.stat: unexpected result shape")
	}
	// Every protection gate input must be present and in range before it can
	// be trusted: a missing field decoded as a zero value would fabricate
	// evidence (mode 0 reads as protected, uid 0 reads as root-owned). The
	// errors never quote the reply.
	if st.Type == nil || *st.Type == "" {
		return nil, errors.New("truenas: filesystem.stat: missing type metadata")
	}
	if st.Mode == nil || *st.Mode < 0 {
		return nil, errors.New("truenas: filesystem.stat: missing or out-of-range mode metadata")
	}
	if st.UID == nil || *st.UID < 0 || *st.UID > math.MaxUint32 {
		return nil, errors.New("truenas: filesystem.stat: missing or out-of-range uid metadata")
	}
	if st.Realpath == nil || *st.Realpath == "" {
		return nil, errors.New("truenas: filesystem.stat: missing realpath metadata")
	}
	if st.ACL == nil {
		return nil, errors.New("truenas: filesystem.stat: missing acl metadata")
	}
	// st_mode carries the POSIX file-type bits plus the permission bits;
	// expose only the permission bits so callers can compare modes directly.
	return &FileStat{Type: *st.Type, Mode: uint32(*st.Mode) & 0o777, UID: uint32(*st.UID), Realpath: *st.Realpath, ACL: *st.ACL}, nil
}

// MkdirProtected creates a directory with mode 0700 and raise_chmod_error.
// The server verifies the requested mode after creation and removes a new
// directory whose chmod failed, so the directory either exists protected or
// not at all; 0700 survives the middleware's umask. The server also restricts
// mkdir to /mnt/ (and admin SSH directories) by realpath, and anything other
// than success or an already-existing path fails closed here.
func (c *Client) MkdirProtected(ctx context.Context, path string) error {
	if path == "" || !strings.HasPrefix(path, "/") {
		return fmt.Errorf("truenas: file path must be absolute")
	}
	_, err := c.transfer.call(ctx, "filesystem.mkdir", []any{
		map[string]any{
			"path": path,
			"options": map[string]any{
				"mode":              "0700",
				"raise_chmod_error": true,
			},
		},
	})
	if err != nil && isErrName(err, errNameEEXIST) {
		// The directory already exists; existing directories are never
		// re-moded or removed by this call.
		return nil
	}
	return err
}

// SetPerm tightens or adjusts an existing path's permissions through the
// supported filesystem.setperm API: a dedicated, pre-write chmod that never
// touches file content, unlike filesystem.put which applies its mode only
// after the body is on disk. Ownership is never changed (uid/gid stay unset),
// stripacl is never requested, so a non-trivial ACL fails the call closed
// instead of being stripped, and the server restricts paths to /mnt/ by
// realpath. It requires FILESYSTEM_ATTRS_WRITE (subsumed by the FULL_ADMIN
// transfer identity) and runs as a serialized perm_change job: the caller must
// WaitJob and then re-Stat to confirm the mode landed before treating the
// destination as protected.
func (c *Client) SetPerm(ctx context.Context, path, mode string) (JobHandle, error) {
	if path == "" || !strings.HasPrefix(path, "/") {
		return JobHandle{}, fmt.Errorf("truenas: file path must be absolute")
	}
	raw, err := c.transfer.call(ctx, "filesystem.setperm", []any{
		map[string]any{
			"path": path,
			"mode": mode,
			"options": map[string]any{
				"recursive": false,
				"stripacl":  false,
			},
		},
	})
	if err != nil {
		return JobHandle{}, err
	}
	var jobID int
	if err := json.Unmarshal(raw, &jobID); err != nil {
		// The reply is untrusted server content; never echo it.
		return JobHandle{}, errors.New("truenas: filesystem.setperm: unexpected job id")
	}
	return JobHandle{ID: jobID, owner: jobOwnerTransfer}, nil
}

// ReadFile streams the content of a dataset path via the supported download
// flow: core.download runs filesystem.get as a job, then the returned
// single-use token URL is fetched. It returns ErrNotFound when the file does
// not exist. The returned ReadCloser must be closed.
//
// This is the supported content-comparison path for callers that must detect
// same-size changes; stat alone is not sufficient.
func (c *Client) ReadFile(ctx context.Context, path string) (io.ReadCloser, error) {
	if path == "" || !strings.HasPrefix(path, "/") {
		return nil, fmt.Errorf("truenas: file path must be absolute")
	}

	raw, err := c.transfer.call(ctx, "core.download", []any{"filesystem.get", []any{path}, "download", false})
	if err != nil {
		return nil, err
	}
	var out []json.RawMessage
	if err := json.Unmarshal(raw, &out); err != nil || len(out) != 2 {
		// The raw reply is untrusted server content and may carry the
		// single-use download URL with its auth token, so it is never echoed.
		return nil, errors.New("truenas: core.download: unexpected result shape")
	}
	var jobID int
	if err := json.Unmarshal(out[0], &jobID); err != nil {
		return nil, errors.New("truenas: core.download: unexpected job id")
	}
	var dlURL string
	if err := json.Unmarshal(out[1], &dlURL); err != nil {
		return nil, errors.New("truenas: core.download: unexpected download URL")
	}

	// Wait for the download job on the transfer session that owns it.
	// A missing file raises filesystem.get EFAULT ("is not a file"); map
	// that to ErrNotFound.
	waitHandle := JobHandle{ID: jobID, owner: jobOwnerTransfer}
	if err := c.WaitJob(ctx, waitHandle); err != nil {
		var jobErr *JobError
		if errors.As(err, &jobErr) && isFileMissing(jobErr.Job.Error) {
			return nil, fmt.Errorf("%w: file %q: %v", ErrNotFound, path, err)
		}
		return nil, err
	}

	// Resolve the download URL against the transfer base and reject anything
	// that is not an absolute http(s) target before building the request.
	// A malformed or wrong-scheme URL from the server is reported without
	// echoing it, because it carries the single-use auth token.
	dl, err := c.transfer.baseURL.Parse(dlURL)
	if err != nil || (dl.Scheme != "http" && dl.Scheme != "https") || dl.Host == "" {
		return nil, errors.New("truenas: core.download returned an unusable download URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dl.String(), nil)
	if err != nil {
		return nil, fmt.Errorf("truenas: build download request: %w", err)
	}
	resp, err := c.transfer.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: GET download: %w", ErrConnection, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: file %q", ErrNotFound, path)
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("truenas: GET download failed: HTTP %d", resp.StatusCode)
	}
	return resp.Body, nil
}
