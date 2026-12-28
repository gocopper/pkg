package cjobs

import (
	"context"
	"encoding/json"
	"time"

	"github.com/gocopper/copper/cerrors"
)

const (
	defaultMaxTries = 10
	defaultTimeout  = 30 * time.Second
)

// State is where a job is in its life.
type State string

// A job starts as StateWaiting and moves to StateRunning each time it is tried. A try that fails puts
// it back to StateWaiting until it has no tries left. The other three states are final, except that a
// failed job can be run again with Queue.RunAgain.
const (
	StateWaiting   State = "waiting"
	StateRunning   State = "running"
	StateDone      State = "done"
	StateFailed    State = "failed"
	StateCancelled State = "cancelled"
)

// Job is one piece of saved work. It stays the same job, with the same ID, through all of its tries.
type Job struct {
	ID    string `db:"id" json:"id"`
	Kind  string `db:"kind" json:"kind"`
	State State  `db:"state" json:"state"`
	// Payload is the JSON of AddParams.Payload. Read it with Decode.
	Payload json.RawMessage `db:"payload" json:"payload"`
	Key     *string         `db:"key" json:"key,omitempty"`
	Record  *string         `db:"record" json:"record,omitempty"`
	// Tries is how many times the job has been tried, counting the one that is running.
	Tries int `db:"tries" json:"tries"`
	// MaxTries is how many tries the job's kind allows. It is nil until the job is first tried.
	MaxTries *int `db:"max_tries" json:"max_tries,omitempty"`
	// LastError is the error of the latest failed try, with everything after the host removed from
	// any web address in it. It is nil once the job is done.
	LastError *string `db:"last_error" json:"last_error,omitempty"`
	// StartAt is the earliest time that a waiting job is tried, or tried again.
	StartAt time.Time `db:"start_at" json:"start_at"`
	// CancelRequested is true for a running job that will be cancelled when its try ends.
	CancelRequested bool `db:"cancel_requested" json:"cancel_requested"`
	// Replaced is true for a cancelled job whose work was taken over by another job with its key.
	Replaced  bool       `db:"replaced" json:"replaced"`
	CreatedAt time.Time  `db:"created_at" json:"created_at"`
	UpdatedAt time.Time  `db:"updated_at" json:"updated_at"`
	StartedAt *time.Time `db:"started_at" json:"started_at,omitempty"`
	EndedAt   *time.Time `db:"ended_at" json:"ended_at,omitempty"`
}

// Decode reads the job's payload into dest.
func (j *Job) Decode(dest any) error {
	err := json.Unmarshal(j.Payload, dest)
	if err != nil {
		return cerrors.New(err, "failed to decode job payload", map[string]any{
			"id":   j.ID,
			"kind": j.Kind,
		})
	}

	return nil
}

// Kind describes one kind of job and how it is run. Only Name is required.
type Kind struct {
	// Name is saved with each job, so renaming a kind leaves its saved jobs waiting for the old name.
	Name string
	// Priority decides which kind goes first when several have jobs ready. Higher goes first. The
	// default is 0 and it can be negative. A job rises by one for every 10 minutes it has been ready,
	// so a low priority is never starved.
	Priority int
	// MaxTries is how many times a job is tried before it finally fails. The default is 10.
	MaxTries int
	// Timeout is how long one try may take before its context is cancelled. The default is 30 seconds.
	Timeout time.Duration
	// Limit is how many jobs of this kind run at once, counted across every copy of the app. The
	// default is no limit.
	Limit int
}

// Handler runs the jobs of one kind.
type Handler interface {
	// Kind describes the jobs that this handler runs. It is read once, when the app starts.
	Kind() Kind

	// Run does the work of one job. The job is done when it returns nil. An error or a panic is a
	// failed try, and the job is tried again later. Return NoRetry or CheckLater to change that.
	//
	// The same job can run more than once, for example when the app dies before the result is saved,
	// so Run must be safe to repeat. The context has no database transaction. It is cancelled when
	// the time limit passes or when this copy may have lost the job to another one, and Run should
	// then return: Go can't stop it, and until it returns it keeps its place among the running jobs.
	Run(ctx context.Context, job *Job) error
}

// Registry is what the app gives to the Runner: the handlers for its jobs, and what to do when a job
// finally fails.
type Registry struct {
	Handlers []Handler

	// OnFailed is optional. It is called once after a job is saved as failed, outside any
	// transaction. An error or a panic in it is only logged. The call is missed if the app dies at
	// that moment, so list the jobs in StateFailed to be sure of finding every one.
	OnFailed func(ctx context.Context, job *Job) error
}

// AddParams describes a job to add. Only Kind is required.
type AddParams struct {
	// Kind is the Name of the kind of job.
	Kind string
	// Payload is saved as JSON and given to the handler.
	Payload any
	// StartAt is the earliest time to run the job. The zero time means now.
	StartAt time.Time
	// Key names the work, so that asking for it again doesn't do it twice. See Queue.Add.
	Key string
	// Record names what the job belongs to, for example "order:42", so its jobs can be listed.
	Record string
}

// Filter chooses jobs to list or count. An empty field matches every job.
type Filter struct {
	State  State
	Kind   string
	Record string
}

// ListParams describes a page of jobs.
type ListParams struct {
	Filter
	// Limit is the most jobs to return. The default is 100.
	Limit  int
	Offset int
}

// Event says that a job was added or changed state.
type Event struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`
	State  State  `json:"state"`
	Record string `json:"record,omitempty"`
	// Replaced is true when the job was cancelled because another job with its key took over its work.
	Replaced bool `json:"replaced,omitempty"`
}
