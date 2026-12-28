package cjobs

import (
	"context"
	"errors"
	"fmt"
	"runtime/debug"
	"time"

	"github.com/gocopper/copper/cerrors"
	"github.com/gocopper/copper/clifecycle"
	"github.com/gocopper/copper/clogger"
	"github.com/google/uuid"
)

const (
	pollInterval = 3 * time.Second

	claimLength   = 60 * time.Second
	renewInterval = 15 * time.Second
	// A copy that hasn't renewed a claim for this long stops the handler, while the claim still holds.
	renewDeadline = 45 * time.Second

	recoverInterval = 15 * time.Second
	// A copy recovers nothing until it has had the database for this long without a break. After an
	// outage that gives every live copy time to renew its claims.
	recoverAfter = 60 * time.Second
	// A longer time than this between two answers from the database is a break.
	maxDatabaseGap = 10 * time.Second

	queryTimeout  = 10 * time.Second
	retryInterval = time.Second

	firstWait = 10 * time.Second
	maxWait   = time.Hour

	onFailedTimeout = 30 * time.Second
)

var errClaimAtRisk = errors.New("this copy may have lost the job, because it can't reach the database")

// NewRunnerParams holds the params needed to create a Runner
type NewRunnerParams struct {
	Registry  Registry
	Queue     *Queue
	Config    Config
	Lifecycle *clifecycle.Lifecycle
	Logger    clogger.Logger
}

// NewRunner creates a new Runner. It returns an error if a handler's Kind isn't valid.
func NewRunner(p NewRunnerParams) (*Runner, error) {
	r := &Runner{
		handlers: make(map[string]registered, len(p.Registry.Handlers)),
		onFailed: p.Registry.OnFailed,
		queue:    p.Queue,
		queries:  p.Queue.queries,
		slots:    make(chan struct{}, p.Config.MaxConcurrency),
		wake:     make(chan struct{}, 1),
		lc:       p.Lifecycle,
		logger:   p.Logger,
	}

	for _, handler := range p.Registry.Handlers {
		kind := handler.Kind()

		if _, ok := r.handlers[kind.Name]; ok || kind.Name == "" {
			return nil, cerrors.New(nil, "each job handler needs a kind with a name of its own", map[string]any{
				"kind": kind.Name,
			})
		}

		if kind.MaxTries < 0 || kind.Timeout < 0 || kind.Limit < 0 {
			return nil, cerrors.New(nil, "job kind has a negative setting", map[string]any{
				"kind": kind.Name,
			})
		}

		if kind.MaxTries == 0 {
			kind.MaxTries = defaultMaxTries
		}

		if kind.Timeout == 0 {
			kind.Timeout = defaultTimeout
		}

		r.kinds = append(r.kinds, kind)
		r.handlers[kind.Name] = registered{kind: kind, handler: handler}
	}

	err := p.Queue.Listen(p.Lifecycle.Context(), func(_ context.Context, event Event) error {
		// Any job that ends can make room for another, so only a start is of no interest.
		if event.State != StateRunning {
			r.wakeUp()
		}

		return nil
	})
	if err != nil {
		p.Logger.Warn("[cjobs] Failed to listen for new jobs, so they may start a few seconds late", err)
	}

	return r, nil
}

// Runner runs the app's jobs. It is a copper.Runner: pass it to copper.App's Start, next to the HTTP
// server or in a program of its own. Several copies of the app can run one each and share the work.
//
// When the app is told to stop, the Runner starts no more jobs and lets those that are running finish.
// A job that takes longer than the time the app gives it to stop is run again by another copy.
type Runner struct {
	handlers map[string]registered
	kinds    []Kind
	onFailed func(ctx context.Context, job *Job) error
	queue    *Queue
	queries  *queries
	slots    chan struct{}
	wake     chan struct{}
	lc       *clifecycle.Lifecycle
	logger   clogger.Logger
}

type registered struct {
	kind    Kind
	handler Handler
}

// Run starts running jobs in the background and returns at once.
func (r *Runner) Run() error {
	r.lc.Go(r.runJobs)
	r.lc.Go(r.recoverJobs)

	return nil
}

func (r *Runner) wakeUp() {
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (r *Runner) isStopping() bool {
	select {
	case <-r.lc.Shutdown():
		return true
	default:
		return false
	}
}

// runJobs starts jobs whenever there is a free slot, until the app stops.
func (r *Runner) runJobs(ctx context.Context) {
	for {
		select {
		case <-r.lc.Shutdown():
			return
		case r.slots <- struct{}{}:
		}

		if r.isStopping() {
			return
		}

		job, claimID, err := r.claimNext(ctx)
		if err != nil {
			r.logger.Warn("[cjobs] Failed to look for the next job", err)
		}

		if job != nil {
			r.lc.Go(func(ctx context.Context) {
				defer func() {
					<-r.slots
				}()

				r.runJob(ctx, job, claimID)
			})

			continue
		}

		<-r.slots

		select {
		case <-r.lc.Shutdown():
			return
		case <-r.wake:
		case <-time.After(pollInterval):
		}
	}
}

func (r *Runner) claimNext(ctx context.Context) (*Job, string, error) {
	if len(r.kinds) == 0 {
		return nil, "", nil
	}

	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	names, err := r.queries.pick(ctx, r.kinds)
	if err != nil {
		return nil, "", cerrors.New(err, "failed to pick a job", nil)
	}

	for _, name := range names {
		claimID := uuid.NewString()

		job, err := r.queries.claim(ctx, r.handlers[name].kind, claimID)
		if err != nil {
			return nil, "", cerrors.New(err, "failed to claim a job", map[string]any{
				"kind": name,
			})
		}

		if job != nil {
			return job, claimID, nil
		}
	}

	return nil, "", nil
}

// runJob runs one try of a claimed job and saves its result.
func (r *Runner) runJob(ctx context.Context, job *Job, claimID string) {
	if r.isStopping() {
		// The app was told to stop while the job was being claimed, so put it back.
		r.save(ctx, job, claimID, func(heldJob) verdict {
			return verdict{state: StateWaiting, returnTry: true}
		})

		return
	}

	r.publish(job)

	var (
		entry             = r.handlers[job.Kind]
		runCtx, interrupt = context.WithCancelCause(ctx)
		returned          = make(chan struct{})
		saved             = make(chan struct{})
	)

	defer interrupt(nil)
	defer close(saved)

	r.lc.Go(func(ctx context.Context) {
		r.keepClaim(ctx, job, claimID, interrupt, returned, saved)
	})

	runCtx, cancel := context.WithTimeout(runCtx, entry.kind.Timeout)
	defer cancel()

	err := r.callHandler(runCtx, entry.handler, job)
	timedOut := errors.Is(context.Cause(runCtx), context.DeadlineExceeded)
	interrupted := errors.Is(context.Cause(runCtx), errClaimAtRisk)

	close(returned)

	r.save(ctx, job, claimID, func(held heldJob) verdict {
		return judge(held, err, entry.kind.Timeout, timedOut, interrupted)
	})
}

// callHandler runs the handler and turns a panic into an error.
func (r *Runner) callHandler(ctx context.Context, handler Handler, job *Job) (err error) {
	finished := false

	defer func() {
		if finished {
			return
		}

		// A nil value means that the handler ended its goroutine with runtime.Goexit.
		err = fmt.Errorf("panic: %v", recover())

		r.logger.WithTags(map[string]any{
			"id":    job.ID,
			"kind":  job.Kind,
			"stack": string(debug.Stack()),
		}).Error("[cjobs] Job panicked", errors.New(cleanError(err.Error())))
	}()

	// The handler gets its own copy, so that nothing it does to the job reaches the result.
	given := *job
	err = handler.Run(ctx, &given)
	finished = true

	return err
}

// judge decides what the result of a try means for its job.
func judge(held heldJob, err error, timeout time.Duration, timedOut, interrupted bool) verdict {
	var (
		noRetry    noRetryError
		checkLater checkLaterError
		result     verdict
	)

	switch {
	case err == nil:
		result = verdict{state: StateDone, clearError: true}
	case errors.As(err, &checkLater):
		result = verdict{state: StateWaiting, returnTry: true, wait: checkLater.after}
	case interrupted:
		result = verdict{state: StateWaiting, returnTry: true, lastError: cleanError(errClaimAtRisk.Error())}
	default:
		text := err.Error()
		if timedOut {
			text = fmt.Sprintf("the try passed its time limit of %s: %s", timeout, text)
		}

		result = failedTry(held, cleanError(text))

		if errors.As(err, &noRetry) {
			result.state = StateFailed
		}
	}

	if held.CancelRequested {
		result.state = StateCancelled
	}

	return result
}

func failedTry(held heldJob, lastError string) verdict {
	if held.MaxTries != nil && held.Tries >= *held.MaxTries {
		return verdict{state: StateFailed, lastError: lastError}
	}

	return verdict{state: StateWaiting, lastError: lastError, wait: waitAfter(held.Tries)}
}

// waitAfter returns how long to wait after the given number of failed tries.
func waitAfter(tries int) time.Duration {
	wait := firstWait

	for i := 1; i < tries && wait < maxWait; i++ {
		wait *= 2
	}

	return min(wait, maxWait)
}

// save keeps trying to save a result until it is saved or the claim is lost.
func (r *Runner) save(ctx context.Context, job *Job, claimID string, decide func(heldJob) verdict) {
	logger := r.logger.WithTags(map[string]any{
		"id":   job.ID,
		"kind": job.Kind,
	})

	for {
		err := r.settle(ctx, job.ID, claimID, decide)
		if err == nil {
			return
		}

		if errors.Is(err, errClaimLost) {
			logger.Warn("[cjobs] Dropped a job's result, because another copy has taken the job over", nil)
			return
		}

		logger.Warn("[cjobs] Failed to save a job's result, trying again", err)

		select {
		case <-ctx.Done():
			return
		case <-time.After(retryInterval):
		}
	}
}

func (r *Runner) settle(ctx context.Context, id, claimID string, decide func(heldJob) verdict) error {
	queryCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	job, replaced, err := r.queries.settle(queryCtx, id, claimID, decide)
	if err != nil {
		return err
	}

	if replaced != nil {
		r.publish(replaced)
	}

	r.publish(job)

	if job.State == StateFailed {
		r.logger.WithTags(map[string]any{
			"id":    job.ID,
			"kind":  job.Kind,
			"tries": job.Tries,
		}).Error("[cjobs] Job failed and won't be tried again", errors.New(*job.LastError))

		r.callOnFailed(job)
	}

	return nil
}

// publish doesn't hold up the caller, so that a slow Redis can't slow down the jobs.
func (r *Runner) publish(job *Job) {
	r.lc.Go(func(ctx context.Context) {
		r.queue.publish(ctx, job)
	})
}

func (r *Runner) callOnFailed(job *Job) {
	if r.onFailed == nil {
		return
	}

	// Lifecycle.Go recovers and logs a panic.
	r.lc.Go(func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ctx, onFailedTimeout)
		defer cancel()

		err := r.onFailed(ctx, job)
		if err != nil {
			r.logger.WithTags(map[string]any{
				"id":   job.ID,
				"kind": job.Kind,
			}).Error("[cjobs] Failed to run the app's OnFailed function", errors.New(cleanError(err.Error())))
		}
	})
}

// keepClaim renews a job's claim until its result is saved, and stops the handler if it can't. A claim
// that couldn't be renewed is still tried, since it holds until another copy recovers the job.
func (r *Runner) keepClaim(
	ctx context.Context, job *Job, claimID string, interrupt context.CancelCauseFunc, returned, saved <-chan struct{},
) {
	var (
		lastRenewed = time.Now()
		next        = renewInterval
		shutdown    = r.lc.Shutdown()
		stopping    = false
		logger      = r.logger.WithTags(map[string]any{
			"id":   job.ID,
			"kind": job.Kind,
		})
		atRisk = time.AfterFunc(renewDeadline, func() {
			interrupt(errClaimAtRisk)
		})
	)

	defer atRisk.Stop()

	for {
		select {
		case <-saved:
			return
		case <-ctx.Done():
			return
		case <-shutdown:
			// Note it on the job now, so that a try cut off by the stop isn't counted.
			shutdown = nil
			stopping = true
		case <-time.After(next):
		}

		startedAt := time.Now()

		queryCtx, cancel := context.WithTimeout(ctx, queryTimeout)
		err := r.queries.renew(queryCtx, job.ID, claimID, stopping)

		cancel()

		switch {
		case err == nil:
			lastRenewed = startedAt
			next = renewInterval

			atRisk.Reset(renewDeadline - time.Since(lastRenewed))
		case errors.Is(err, errClaimLost):
			interrupt(errClaimAtRisk)

			select {
			case <-returned:
			default:
				logger.Warn("[cjobs] Another copy has taken over a job that is still running here", nil)
			}

			return
		default:
			next = retryInterval

			logger.WithTags(map[string]any{
				"last_renewed": lastRenewed,
			}).Warn("[cjobs] Failed to renew the claim on a running job, trying again", err)
		}
	}
}

// recoverJobs finds jobs whose copy has died and ends their try, until the app stops.
func (r *Runner) recoverJobs(ctx context.Context) {
	var steadySince, lastAnswer, lastLooked time.Time

	for {
		// These are the database's times, which keep going while this copy is paused or asleep.
		now, err := r.databaseTime(ctx)

		switch {
		case err != nil:
			steadySince = time.Time{}
		case steadySince.IsZero(), now.Sub(lastAnswer) > maxDatabaseGap, now.Before(lastAnswer):
			steadySince = now
		}

		lastAnswer = now

		if err == nil && now.Sub(steadySince) >= recoverAfter && now.Sub(lastLooked) >= recoverInterval {
			lastLooked = now

			err = r.recoverExpired(ctx)
			if err != nil {
				steadySince = time.Time{}

				r.logger.Warn("[cjobs] Failed to look for jobs whose copy has died", err)
			}
		}

		select {
		case <-r.lc.Shutdown():
			return
		case <-time.After(pollInterval):
		}
	}
}

func (r *Runner) databaseTime(ctx context.Context) (time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	return r.queries.databaseTime(ctx)
}

func (r *Runner) recoverExpired(ctx context.Context) error {
	queryCtx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	ids, err := r.queries.listExpired(queryCtx)
	if err != nil {
		return err
	}

	for _, id := range ids {
		if r.isStopping() {
			return nil
		}

		err = r.settle(ctx, id, "", judgeCutOff)
		if errors.Is(err, errClaimLost) {
			// Another copy got to it first.
			continue
		}

		logger := r.logger.WithTags(map[string]any{
			"id": id,
		})

		if err != nil {
			logger.Warn("[cjobs] Failed to recover a job whose copy has died, trying again soon", err)
			continue
		}

		logger.Warn("[cjobs] Recovered a job whose copy has died", nil)
	}

	return nil
}

// judgeCutOff decides what happens to a job whose copy ended before its try did.
func judgeCutOff(held heldJob) verdict {
	var result verdict

	if held.Stopping {
		result = verdict{state: StateWaiting, returnTry: true, lastError: "the app stopped before the try ended"}
	} else {
		result = failedTry(held, "the app died, or lost its database, before the try ended")
	}

	if held.CancelRequested {
		result.state = StateCancelled
	}

	return result
}
