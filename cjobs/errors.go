package cjobs

import (
	"errors"
	"time"
)

var (
	// ErrNotFound is returned when there is no job with the given ID.
	ErrNotFound = errors.New("job not found")
	// ErrNotFailed is returned by Queue.RunAgain when the job isn't in StateFailed.
	ErrNotFailed = errors.New("job has not failed")
	// ErrAlreadyWaiting is returned by Queue.RunAgain when another job with the same key is waiting,
	// and will do the same work.
	ErrAlreadyWaiting = errors.New("another job with the same key is already waiting")
)

const minCheckLater = time.Second

// NoRetry wraps an error that trying again can't fix. A handler returns it to make the job fail now,
// whatever tries it has left.
func NoRetry(err error) error {
	return noRetryError{cause: err}
}

type noRetryError struct {
	cause error
}

func (e noRetryError) Error() string {
	if e.cause == nil {
		return "job asked not to be retried"
	}

	return e.cause.Error()
}

func (e noRetryError) Unwrap() error {
	return e.cause
}

// CheckLater is returned by a handler whose job isn't ready yet, for example because it waits on
// another service. The job is tried again after the given time, which is at least a second. It isn't
// a failure and doesn't use up a try.
func CheckLater(after time.Duration) error {
	return checkLaterError{after: max(after, minCheckLater)}
}

type checkLaterError struct {
	after time.Duration
}

func (e checkLaterError) Error() string {
	return "job is not ready, check again in " + e.after.String()
}
