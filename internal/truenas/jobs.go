package truenas

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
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

// jobOwner records which session a job belongs to. Jobs are session-scoped:
// a non-FULL_ADMIN session only sees its own jobs, so waiting on a job from
// the wrong session fails with "Job is not owned by current session".
type jobOwner int

const (
	jobOwnerUnknown jobOwner = iota
	jobOwnerApp
	jobOwnerTransfer
)

// JobHandle identifies a job and the session that owns it. Handles are
// produced by the mutation and file methods and carry their owner, so
// callers pass them straight back to Job, WaitJob, or Abort without knowing
// which identity created them.
type JobHandle struct {
	ID    int
	owner jobOwner
}

// jobPollInterval is how often WaitJob re-reads the job state.
const jobPollInterval = 250 * time.Millisecond

// JobProgress carries a job's progress fields.
type JobProgress struct {
	Percent     float64 `json:"percent"`
	Description string  `json:"description"`
	Extra       any     `json:"extra,omitempty"`
}

// Job is a middleware job entry from core.get_jobs. Failed jobs carry Error;
// the server-side exc_info traceback is not modeled. Callers only see their
// own jobs.
type Job struct {
	ID       int         `json:"id"`
	State    JobState    `json:"state"`
	Progress JobProgress `json:"progress"`
	Error    string      `json:"error,omitempty"`
}

// JobError reports a job that finished in a non-success terminal state. It
// carries the final job entry so callers can inspect the state and error
// detail.
type JobError struct {
	Job Job
}

func (e *JobError) Error() string {
	return fmt.Sprintf("truenas: job %d %s: %s", e.Job.ID, e.Job.State, e.Job.Error)
}

// decodeJobHandle decodes the integer job id returned by a mutation method
// and records the owning session.
func decodeJobHandle(raw json.RawMessage, owner jobOwner) (JobHandle, error) {
	var id int
	if err := json.Unmarshal(raw, &id); err != nil {
		return JobHandle{}, fmt.Errorf("truenas: expected job id, got %s: %w", string(raw), err)
	}
	return JobHandle{ID: id, owner: owner}, nil
}

// sessionFor returns the session that owns a job handle.
func (c *Client) sessionFor(h JobHandle) (*session, error) {
	switch h.owner {
	case jobOwnerApp:
		return c.app, nil
	case jobOwnerTransfer:
		return c.transfer, nil
	default:
		return nil, fmt.Errorf("truenas: job handle %d has no owning session", h.ID)
	}
}

// Job returns the current state of a job on its owning session.
func (c *Client) Job(ctx context.Context, h JobHandle) (*Job, error) {
	s, err := c.sessionFor(h)
	if err != nil {
		return nil, err
	}
	return s.job(ctx, h)
}

func (s *session) job(ctx context.Context, h JobHandle) (*Job, error) {
	// Contract shape: core.get_jobs [[["id","=",ID]]].
	filter := []any{"id", "=", h.ID}
	raw, err := s.call(ctx, "core.get_jobs", []any{[]any{filter}})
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

// WaitJob blocks until the job reaches a terminal state on its owning
// session by polling core.get_jobs against the original job id. It does not
// use core.job_wait, which under the default legacy_jobs=true connection is
// itself a job method and returns a wrapper job id immediately instead of
// waiting.
//
// A FAILED or ABORTED terminal state returns a *JobError carrying the final
// job entry. If ctx is canceled or expires, WaitJob returns ctx.Err() and
// the job keeps running on the server; use Abort to stop it. A transient
// transport drop during polling (an ErrConnection failure) leaves the job
// running server-side, so WaitJob reconnects and retries the poll, bounded
// by ctx. Permanent session closure (Client.Close) returns its ErrConnection
// error immediately instead of retrying.
func (c *Client) WaitJob(ctx context.Context, h JobHandle) error {
	s, err := c.sessionFor(h)
	if err != nil {
		return err
	}
	ticker := time.NewTicker(jobPollInterval)
	defer ticker.Stop()
	for {
		job, err := s.job(ctx, h)
		if err != nil {
			if errors.Is(err, errSessionClosed) {
				return err
			}
			if errors.Is(err, ErrConnection) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-ticker.C:
				}
				continue
			}
			return err
		}
		switch job.State {
		case JobSuccess:
			return nil
		case JobFailed, JobAborted:
			return &JobError{Job: *job}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Abort requests the server abort a running job on its owning session via
// core.job_abort.
func (c *Client) Abort(ctx context.Context, h JobHandle) error {
	s, err := c.sessionFor(h)
	if err != nil {
		return err
	}
	_, err = s.call(ctx, "core.job_abort", []any{h.ID})
	return err
}
