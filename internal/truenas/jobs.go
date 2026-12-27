package truenas

import (
	"context"
	"encoding/json"
	"fmt"
)

// JobState is the state of a middleware job.
type JobState string

// Job states.
const (
	JobWaiting JobState = "WAITING"
	JobRunning JobState = "RUNNING"
	JobSuccess JobState = "SUCCESS"
	JobFailed  JobState = "FAILED"
	JobAborted JobState = "ABORTED"
)

// JobHandle identifies a job. With the default legacy_jobs=true connection
// behavior, mutation methods return an integer job id.
type JobHandle struct {
	ID int
}

// JobProgress carries a job's progress fields.
type JobProgress struct {
	Percent     float64 `json:"percent"`
	Description string  `json:"description"`
	Extra       any     `json:"extra,omitempty"`
}

// Job is a middleware job entry from core.get_jobs. Failed jobs carry Error;
// the server-side exc_info traceback is not modeled. Non-FULL_ADMIN callers
// only see their own jobs.
type Job struct {
	ID       int         `json:"id"`
	State    JobState    `json:"state"`
	Progress JobProgress `json:"progress"`
	Error    string      `json:"error,omitempty"`
}

// decodeJobID extracts the integer job id returned by mutation methods.
func decodeJobID(raw json.RawMessage) (JobHandle, error) {
	var id int
	if err := json.Unmarshal(raw, &id); err != nil {
		return JobHandle{}, fmt.Errorf("truenas: expected job id, got %s: %w", string(raw), err)
	}
	return JobHandle{ID: id}, nil
}

// Job returns the current state of a job via core.get_jobs.
func (c *Client) Job(ctx context.Context, h JobHandle) (*Job, error) {
	filter := []any{[]any{"id", "=", h.ID}}
	raw, err := c.app.call(ctx, "core.get_jobs", []any{[]any{filter}})
	if err != nil {
		return nil, err
	}
	var jobs []Job
	if err := json.Unmarshal(raw, &jobs); err != nil {
		return nil, fmt.Errorf("truenas: core.get_jobs: unexpected result shape: %w", err)
	}
	for _, j := range jobs {
		if j.ID == h.ID {
			return &j, nil
		}
	}
	return nil, fmt.Errorf("%w: job %d", ErrNotFound, h.ID)
}

// WaitJob blocks until the job reaches a terminal state using the server-side
// core.job_wait, which raises on failure. A server-side failure is returned
// as *APIError. If ctx is canceled or expires, WaitJob returns ctx.Err() and
// the job keeps running on the server; use Abort to stop it.
func (c *Client) WaitJob(ctx context.Context, h JobHandle) error {
	_, err := c.app.call(ctx, "core.job_wait", []any{h.ID})
	return err
}

// Abort requests the server abort a running job via core.job_abort.
func (c *Client) Abort(ctx context.Context, h JobHandle) error {
	_, err := c.app.call(ctx, "core.job_abort", []any{h.ID})
	return err
}
