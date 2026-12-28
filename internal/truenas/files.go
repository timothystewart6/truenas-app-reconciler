package truenas

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// WriteFile uploads content to path via the supported multipart
// POST /_upload endpoint, which invokes filesystem.put. It requires
// FULL_ADMIN; scoped accounts get metadata-only filesystem access. The
// middleware creates parent directories. No checksum travels on the wire;
// callers that need integrity should read the file back with ReadFile.
// It returns the job that performs the write.
func (c *Client) WriteFile(ctx context.Context, path string, r io.Reader) (JobHandle, error) {
	if path == "" || !strings.HasPrefix(path, "/") {
		return JobHandle{}, fmt.Errorf("truenas: file path must be absolute")
	}

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	dataPart, err := mw.CreateFormFile("data", "data")
	if err != nil {
		return JobHandle{}, fmt.Errorf("truenas: build upload: %w", err)
	}
	meta, err := json.Marshal(map[string]any{
		"method": "filesystem.put",
		"params": []any{path, map[string]any{"mode": 420}},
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
		return JobHandle{}, fmt.Errorf("truenas: POST /_upload failed: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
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
