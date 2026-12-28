package cjobs

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/gocopper/copper/cerrors"
	"github.com/gocopper/copper/csql"
)

// Every time in the table is judged by the database's clock, so copies whose own clocks disagree
// still agree on what is ready and which claims have run out.

const (
	// The payload is read as bytes because that is the one form every Postgres driver can scan into
	// a json.RawMessage.
	jobColumns = `id, kind, state, convert_to(payload::text, 'UTF8') AS payload, key, record, tries, max_tries,
		last_error, start_at, cancel_requested, replaced, created_at, updated_at, started_at, ended_at`

	// readyJobs matches the jobs of the table alias w that can start now. A job with a key waits for
	// the running one with the same key to end.
	readyJobs = `w.state = 'waiting' AND w.start_at <= now() AND (w.key IS NULL OR NOT EXISTS (
		SELECT 1 FROM cjobs_jobs r
		WHERE r.kind = w.kind AND r.key = w.key AND r.key IS NOT NULL AND r.state = 'running'))`

	// A short wait for locks means that an app's long transaction delays one save or claim, which is
	// then tried again, and that in a deadlock it isn't the app's transaction that is given up.
	setLockTimeout = `SET LOCAL lock_timeout = '500ms'`
)

var errClaimLost = errors.New("the job no longer belongs to this copy")

type queries struct {
	db csql.Querier
}

type insertParams struct {
	id      string
	kind    string
	payload string
	key     *string
	record  *string
	startAt *time.Time
}

// insert is one statement so that it joins the caller's transaction, and never fails it on a
// duplicate key.
func (q *queries) insert(ctx context.Context, p insertParams) (*Job, error) {
	const query = `
	INSERT INTO cjobs_jobs AS j (id, kind, state, payload, key, record, start_at, created_at, updated_at)
	VALUES (?, ?, 'waiting', CAST(CAST(? AS TEXT) AS JSON), ?, ?, COALESCE(CAST(? AS TIMESTAMPTZ), now()), now(), now())
	ON CONFLICT (kind, key) WHERE state = 'waiting' AND key IS NOT NULL DO UPDATE SET
		payload = EXCLUDED.payload,
		record = EXCLUDED.record,
		start_at = LEAST(j.start_at, EXCLUDED.start_at),
		updated_at = now()
	RETURNING ` + jobColumns

	var job Job

	err := q.db.Get(ctx, &job, query, p.id, p.kind, p.payload, p.key, p.record, p.startAt)
	if err != nil {
		return nil, err
	}

	return &job, nil
}

func (q *queries) get(ctx context.Context, id string) (*Job, error) {
	var job Job

	err := q.db.Get(ctx, &job, `SELECT `+jobColumns+` FROM cjobs_jobs WHERE id = ?`, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	} else if err != nil {
		return nil, err
	}

	return &job, nil
}

func (f Filter) where() (string, []any) {
	var (
		conditions = []string{"TRUE"}
		args       []any
	)

	if f.State != "" {
		conditions = append(conditions, "state = ?")
		args = append(args, string(f.State))
	}

	if f.Kind != "" {
		conditions = append(conditions, "kind = ?")
		args = append(args, f.Kind)
	}

	if f.Record != "" {
		conditions = append(conditions, "record = ?")
		args = append(args, f.Record)
	}

	return " WHERE " + strings.Join(conditions, " AND "), args
}

func (q *queries) list(ctx context.Context, p ListParams) ([]Job, error) {
	var (
		jobs        = make([]Job, 0)
		where, args = p.Filter.where()
	)

	err := q.db.Select(ctx, &jobs,
		`SELECT `+jobColumns+` FROM cjobs_jobs`+where+` ORDER BY created_at DESC, id DESC LIMIT ? OFFSET ?`,
		append(args, p.Limit, p.Offset)...)
	if err != nil {
		return nil, err
	}

	return jobs, nil
}

func (q *queries) count(ctx context.Context, f Filter) (int, error) {
	var (
		count       int
		where, args = f.where()
	)

	err := q.db.Get(ctx, &count, `SELECT count(*) FROM cjobs_jobs`+where, args...)
	if err != nil {
		return 0, err
	}

	return count, nil
}

// cancel ends a waiting job and marks a running one. It returns sql.ErrNoRows for any other.
func (q *queries) cancel(ctx context.Context, id string) (*Job, error) {
	const query = `
	UPDATE cjobs_jobs SET
		state = CASE WHEN state = 'waiting' THEN 'cancelled' ELSE state END,
		ended_at = CASE WHEN state = 'waiting' THEN now() ELSE ended_at END,
		cancel_requested = (state = 'running'),
		updated_at = now()
	WHERE id = ? AND state IN ('waiting', 'running')
	RETURNING ` + jobColumns

	var job Job

	err := q.db.Get(ctx, &job, query, id)
	if err != nil {
		return nil, err
	}

	return &job, nil
}

// runAgain returns sql.ErrNoRows if the job isn't failed or another with its key is waiting.
func (q *queries) runAgain(ctx context.Context, id string) (*Job, error) {
	const query = `
	UPDATE cjobs_jobs j SET
		state = 'waiting', tries = 0, start_at = now(), ended_at = NULL, updated_at = now()
	WHERE id = ? AND state = 'failed' AND NOT EXISTS (
		SELECT 1 FROM cjobs_jobs w WHERE w.kind = j.kind AND w.key = j.key AND w.key IS NOT NULL AND w.state = 'waiting')
	RETURNING ` + jobColumns

	var job Job

	err := q.db.Get(ctx, &job, query, id)
	if err != nil {
		return nil, err
	}

	return &job, nil
}

// pick returns the kinds that have a job ready and room to run it, the one to run first at the front.
// It compares only the oldest ready job of each kind, so it stays fast however many are waiting.
func (q *queries) pick(ctx context.Context, kinds []Kind) ([]string, error) {
	var (
		picked []string
		values = make([]string, 0, len(kinds))
		args   = make([]any, 0, len(kinds)*3)
	)

	for _, kind := range kinds {
		values = append(values, "(CAST(? AS TEXT), CAST(? AS INTEGER), CAST(? AS INTEGER))")
		args = append(args, kind.Name, kind.Priority, kind.Limit)
	}

	err := q.db.Select(ctx, &picked, `
	SELECT k.kind
	FROM (VALUES `+strings.Join(values, ", ")+`) AS k (kind, priority, max_running)
	CROSS JOIN LATERAL (
		SELECT w.start_at FROM cjobs_jobs w
		WHERE w.kind = k.kind AND `+readyJobs+`
		ORDER BY w.start_at LIMIT 1
	) AS oldest
	WHERE k.max_running = 0 OR k.max_running > (
		SELECT count(*) FROM cjobs_jobs r WHERE r.kind = k.kind AND r.state = 'running')
	ORDER BY k.priority + extract(epoch FROM now() - oldest.start_at) / 600 DESC, oldest.start_at`, args...)
	if err != nil {
		return nil, err
	}

	return picked, nil
}

// claim takes the oldest ready job of the kind that no other copy is taking. It returns nil if there
// is none, or if the kind is at its limit.
func (q *queries) claim(ctx context.Context, kind Kind, claimID string) (*Job, error) {
	const query = `
	UPDATE cjobs_jobs SET
		state = 'running',
		tries = tries + 1,
		max_tries = ?,
		claim_id = ?,
		claim_until = clock_timestamp() + make_interval(secs => ?),
		stopping = FALSE,
		cancel_requested = FALSE,
		started_at = clock_timestamp(),
		updated_at = clock_timestamp()
	WHERE id = (
		SELECT w.id FROM cjobs_jobs w WHERE w.kind = ? AND ` + readyJobs + `
		ORDER BY w.start_at LIMIT 1 FOR UPDATE SKIP LOCKED
	) AND state = 'waiting'
	RETURNING ` + jobColumns

	var job *Job

	err := q.db.InTx(csql.CtxWithoutTx(ctx), func(ctx context.Context) error {
		_, err := q.db.Exec(ctx, setLockTimeout)
		if err != nil {
			return err
		}

		if kind.Limit > 0 {
			// Copies take turns, so that two can't both take the last place. The count has to be a
			// statement of its own to see what the copy before this one saved.
			_, err = q.db.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('cjobs:' || CAST(? AS TEXT), 0))`, kind.Name)
			if err != nil {
				return err
			}

			var running int

			err = q.db.Get(ctx, &running, `SELECT count(*) FROM cjobs_jobs WHERE kind = ? AND state = 'running'`, kind.Name)
			if err != nil {
				return err
			}

			if running >= kind.Limit {
				return nil
			}
		}

		var claimed Job

		err = q.db.Get(ctx, &claimed, query, kind.MaxTries, claimID, claimLength.Seconds(), kind.Name)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		} else if err != nil {
			return err
		}

		job = &claimed

		return nil
	})
	if err != nil && strings.Contains(err.Error(), "cjobs_jobs_running_key") {
		// Another copy has just started a job with the same key.
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	return job, nil
}

// renew makes the claim good for another claimLength, and notes whether its copy is stopping.
func (q *queries) renew(ctx context.Context, id, claimID string, stopping bool) error {
	const query = `
	UPDATE cjobs_jobs SET
		claim_until = clock_timestamp() + make_interval(secs => ?),
		stopping = CAST(? AS BOOLEAN)
	WHERE id = ? AND claim_id = ? AND state = 'running'
	RETURNING id`

	var renewed string

	err := q.db.Get(ctx, &renewed, query, claimLength.Seconds(), stopping, id, claimID)
	if errors.Is(err, sql.ErrNoRows) {
		return errClaimLost
	}

	return err
}

func (q *queries) databaseTime(ctx context.Context) (time.Time, error) {
	var now time.Time

	err := q.db.Get(ctx, &now, `SELECT clock_timestamp()`)

	return now, err
}

// listExpired returns the running jobs whose claims have run out.
func (q *queries) listExpired(ctx context.Context) ([]string, error) {
	var ids []string

	err := q.db.Select(ctx, &ids, `SELECT id FROM cjobs_jobs WHERE state = 'running' AND claim_until < now() ORDER BY claim_until`)

	return ids, err
}

// verdict is what a try's result means for its job.
type verdict struct {
	state State
	// lastError replaces the job's last error. An empty one clears it if clearError is set.
	lastError  string
	clearError bool
	// returnTry gives the try back, so it doesn't count.
	returnTry bool
	// wait is how long a job that goes back to waiting has to wait.
	wait time.Duration
}

type heldJob struct {
	Job
	Stopping bool `db:"stopping"`
}

// settle saves the end of a try. Only the copy that holds the claim can do it, so a late result never
// replaces a newer one. With an empty claimID it settles a job whose claim has run out instead.
//
// decide is given the job as it is in the table. The second job returned is the one that was waiting
// with the same key and is now replaced, if there was one.
func (q *queries) settle(ctx context.Context, id, claimID string, decide func(heldJob) verdict) (*Job, *Job, error) {
	var settled, replaced *Job

	err := q.db.InTx(csql.CtxWithoutTx(ctx), func(ctx context.Context) error {
		_, err := q.db.Exec(ctx, setLockTimeout)
		if err != nil {
			return err
		}

		var held heldJob

		if claimID == "" {
			err = q.db.Get(ctx, &held, `SELECT stopping, `+jobColumns+` FROM cjobs_jobs
				WHERE id = ? AND state = 'running' AND claim_until < now() FOR UPDATE SKIP LOCKED`, id)
		} else {
			err = q.db.Get(ctx, &held, `SELECT stopping, `+jobColumns+` FROM cjobs_jobs
				WHERE id = ? AND claim_id = ? FOR UPDATE`, id, claimID)
		}

		if errors.Is(err, sql.ErrNoRows) {
			return errClaimLost
		} else if err != nil {
			return err
		}

		if held.State != StateRunning {
			// An earlier attempt was saved after all, and only the answer to it was lost.
			settled = &held.Job
			return nil
		}

		result := decide(held)

		if result.state == StateWaiting && held.Key != nil {
			replaced, err = q.replaceWaiting(ctx, held.Kind, *held.Key)
			if err != nil {
				return err
			}
		}

		settled, err = q.saveVerdict(ctx, held, replaced, result, claimID)

		return err
	})
	if err != nil {
		return nil, nil, err
	}

	return settled, replaced, nil
}

func (q *queries) replaceWaiting(ctx context.Context, kind, key string) (*Job, error) {
	const query = `
	UPDATE cjobs_jobs SET state = 'cancelled', replaced = TRUE, ended_at = now(), updated_at = now()
	WHERE kind = ? AND key = ? AND state = 'waiting'
	RETURNING ` + jobColumns

	var job Job

	err := q.db.Get(ctx, &job, query, kind, key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}

	return &job, nil
}

func (q *queries) saveVerdict(ctx context.Context, held heldJob, replaced *Job, result verdict, claimID string) (*Job, error) {
	// The claim ID stays on the row, so that a copy that didn't hear back can tell that it was saved.
	// A recovered job loses it, so that a late result finds nothing.
	const query = `
	UPDATE cjobs_jobs SET
		state = ?,
		payload = CAST(CAST(? AS TEXT) AS JSON),
		record = ?,
		tries = ?,
		last_error = ?,
		start_at = CASE WHEN CAST(? AS BOOLEAN)
			THEN LEAST(clock_timestamp() + make_interval(secs => ?), CAST(? AS TIMESTAMPTZ))
			ELSE start_at END,
		ended_at = CASE WHEN CAST(? AS BOOLEAN) THEN NULL ELSE clock_timestamp() END,
		claim_id = ?,
		claim_until = NULL,
		updated_at = clock_timestamp()
	WHERE id = ?
	RETURNING ` + jobColumns

	var (
		job       Job
		newest    = &held.Job
		tries     = held.Tries
		lastError = held.LastError
		waits     = result.state == StateWaiting
		startAt   *time.Time
		newClaim  *string
	)

	if replaced != nil {
		newest = replaced
		startAt = &replaced.StartAt
	}

	if result.returnTry {
		tries--
	}

	if result.lastError != "" {
		lastError = &result.lastError
	} else if result.clearError {
		lastError = nil
	}

	if claimID != "" {
		newClaim = &claimID
	}

	err := q.db.Get(ctx, &job, query, string(result.state), string(newest.Payload), newest.Record, tries, lastError,
		waits, result.wait.Seconds(), startAt, waits, newClaim, held.ID)
	if err != nil {
		return nil, cerrors.New(err, "failed to update job", nil)
	}

	return &job, nil
}
