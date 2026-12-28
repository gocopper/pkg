package cjobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/gocopper/copper/cerrors"
	"github.com/gocopper/copper/clogger"
	"github.com/gocopper/copper/csql"
	"github.com/gocopper/pkg/cpubsub"
	"github.com/google/uuid"
)

const (
	eventsTopic      = "cjobs"
	defaultListLimit = 100
)

// NewQueueParams holds the params needed to create a Queue
type NewQueueParams struct {
	Querier   csql.Querier
	SQLConfig csql.Config
	PubSub    cpubsub.PubSub
	Logger    clogger.Logger
}

// NewQueue creates a new Queue. It returns an error if the app's database isn't Postgres.
func NewQueue(p NewQueueParams) (*Queue, error) {
	if p.SQLConfig.Dialect != "postgres" && p.SQLConfig.Dialect != "pgx" {
		return nil, cerrors.New(nil, "background jobs (cjobs) need a Postgres database: "+
			"set csql.dialect to pgx or postgres, or remove cjobs from the app", map[string]any{
			"dialect": p.SQLConfig.Dialect,
		})
	}

	return &Queue{
		queries: &queries{db: p.Querier},
		db:      p.Querier,
		pubsub:  p.PubSub,
		logger:  p.Logger,
	}, nil
}

// Queue adds, cancels and finds jobs. Any part of the app can use it, including a program that doesn't
// run jobs itself.
//
// Its methods use the transaction in the context if there is one, as the rest of the app's queries do.
// What they change is then saved, and seen by the Runner, only if that transaction commits.
type Queue struct {
	queries *queries
	db      csql.Querier
	pubsub  cpubsub.PubSub
	logger  clogger.Logger
}

// Add saves a job to be run in the background.
//
// If AddParams.Key is set, there is at most one job of the kind waiting with that key. Adding another
// while one waits, which includes waiting between tries, updates that job and returns it: it gets the
// new payload and record, and the earlier of the two start times. Adding one while another runs makes
// a single job that starts once the running one has ended, however many times it is asked for. If the
// running one has to be tried again instead, it takes over the new payload and the added job ends
// as cancelled, with Job.Replaced set.
func (q *Queue) Add(ctx context.Context, p AddParams) (*Job, error) {
	if p.Kind == "" {
		return nil, cerrors.New(nil, "job has no kind", nil)
	}

	payload, err := json.Marshal(p.Payload)
	if err != nil {
		return nil, cerrors.New(err, "failed to encode job payload", map[string]any{
			"kind": p.Kind,
		})
	}

	params := insertParams{
		id:      uuid.NewString(),
		kind:    p.Kind,
		payload: string(payload),
	}

	if p.Key != "" {
		params.key = &p.Key
	}

	if p.Record != "" {
		params.record = &p.Record
	}

	if !p.StartAt.IsZero() {
		params.startAt = &p.StartAt
	}

	job, err := q.queries.insert(ctx, params)
	if err != nil {
		return nil, cerrors.New(err, "failed to add job", map[string]any{
			"kind": p.Kind,
		})
	}

	q.publishOnCommit(ctx, job)

	return job, nil
}

// Get returns the job with the given ID, or an error that wraps ErrNotFound.
func (q *Queue) Get(ctx context.Context, id string) (*Job, error) {
	job, err := q.queries.get(ctx, id)
	if err != nil {
		return nil, cerrors.New(err, "failed to get job", map[string]any{
			"id": id,
		})
	}

	return job, nil
}

// List returns the jobs that match, newest first.
func (q *Queue) List(ctx context.Context, p ListParams) ([]Job, error) {
	if p.Limit <= 0 {
		p.Limit = defaultListLimit
	}

	jobs, err := q.queries.list(ctx, p)
	if err != nil {
		return nil, cerrors.New(err, "failed to list jobs", nil)
	}

	return jobs, nil
}

// Count returns how many jobs match.
func (q *Queue) Count(ctx context.Context, f Filter) (int, error) {
	count, err := q.queries.count(ctx, f)
	if err != nil {
		return 0, cerrors.New(err, "failed to count jobs", nil)
	}

	return count, nil
}

// Cancel stops a job from being tried again. A waiting job is cancelled at once and never starts. A
// running one finishes its current try and is then cancelled, whatever the result. Cancelling a job
// that has already ended does nothing.
func (q *Queue) Cancel(ctx context.Context, id string) error {
	job, err := q.queries.cancel(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = q.queries.get(ctx, id)
		if err == nil {
			return nil
		}
	}

	if err != nil {
		return cerrors.New(err, "failed to cancel job", map[string]any{
			"id": id,
		})
	}

	if job.State == StateCancelled {
		q.publishOnCommit(ctx, job)
	}

	return nil
}

// RunAgain puts a failed job back to waiting with all of its tries. If a job with the same key is
// running, it starts after that one has ended. The error wraps ErrNotFound, ErrNotFailed or
// ErrAlreadyWaiting if the job can't be run again.
func (q *Queue) RunAgain(ctx context.Context, id string) (*Job, error) {
	job, err := q.queries.runAgain(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		job, err = q.queries.get(ctx, id)
		if err == nil && job.State == StateFailed {
			err = ErrAlreadyWaiting
		} else if err == nil {
			err = ErrNotFailed
		}
	} else if err != nil && strings.Contains(err.Error(), "cjobs_jobs_waiting_key") {
		err = ErrAlreadyWaiting
	}

	if err != nil {
		return nil, cerrors.New(err, "failed to run job again", map[string]any{
			"id": id,
		})
	}

	q.publishOnCommit(ctx, job)

	return job, nil
}

// Listen calls fn each time a job is added or changes state. Call it while the app starts, before
// anything runs, because the in-process PubSub can't be subscribed to later.
//
// Events are a hint: they can be missed or arrive out of order, and the job in the table is what
// counts. If one program adds jobs and another runs them, they hear of each other's changes only with
// the Redis PubSub from cpubsub.
func (q *Queue) Listen(ctx context.Context, fn func(ctx context.Context, event Event) error) error {
	err := q.pubsub.Subscribe(ctx, eventsTopic, func(ctx context.Context, payload any) error {
		event, ok := payload.(Event)
		if !ok {
			// Redis hands over the decoded JSON instead of the event itself.
			data, err := json.Marshal(payload)
			if err != nil {
				return cerrors.New(err, "failed to encode job event", nil)
			}

			err = json.Unmarshal(data, &event)
			if err != nil {
				return cerrors.New(err, "failed to decode job event", nil)
			}
		}

		return fn(ctx, event)
	})
	if err != nil {
		return cerrors.New(err, "failed to subscribe to job events", nil)
	}

	return nil
}

func (q *Queue) publishOnCommit(ctx context.Context, job *Job) {
	err := q.db.OnCommit(ctx, func(ctx context.Context) error {
		q.publish(ctx, job)
		return nil
	})
	if err != nil {
		q.logger.Warn("[cjobs] Failed to publish job event", err)
	}
}

func (q *Queue) publish(ctx context.Context, job *Job) {
	const timeout = 10 * time.Second

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	event := Event{
		ID:       job.ID,
		Kind:     job.Kind,
		State:    job.State,
		Replaced: job.Replaced,
	}

	if job.Record != nil {
		event.Record = *job.Record
	}

	err := q.pubsub.Publish(ctx, eventsTopic, event)
	if err != nil {
		q.logger.WithTags(map[string]any{
			"id":   job.ID,
			"kind": job.Kind,
		}).Warn("[cjobs] Failed to publish job event", err)
	}
}
