package queue

import (
	"errors"
	"time"
)

// MaxRetryAfter is the longest delay [RetryAfter] can ask for. A hostile or broken Retry-After header cannot park a
// job for years.
const MaxRetryAfter = 24 * time.Hour

// errRetryRequested is the cause of a RetryAfter given no error.
var errRetryRequested = errors.New("queue: the handler asked for a retry")

// RetryAfterError is a failed attempt whose next one waits Delay instead of the handler's backoff. Build it with
// [RetryAfter] and find it with errors.AsType.
type RetryAfterError struct {
	// Delay is the wait before the next attempt, between 0 and [MaxRetryAfter].
	Delay time.Duration
	// Err is why the attempt failed.
	Err error
}

// Error returns the message of the cause, which is what the failed jobs keep.
func (e *RetryAfterError) Error() string {
	if e.Err == nil {
		return errRetryRequested.Error()
	}

	return e.Err.Error()
}

// Unwrap returns the cause, so errors.Is and errors.As see through the delay.
func (e *RetryAfterError) Unwrap() error { return e.Err }

// RetryAfter fails the attempt with err and asks for the next one delay from now, for a service that says when to
// come back (429 with Retry-After):
//
//	if res.StatusCode == http.StatusTooManyRequests {
//		return queue.RetryAfter(wait, fmt.Errorf("transcribe chunk %d: rate limited", j.Chunk))
//	}
//
// It replaces the backoff of this attempt only, and the attempt still counts: the last one moves the job to the
// failed jobs whatever the delay. [ErrPermanent] wins over it. A negative delay means now, and one above
// [MaxRetryAfter] is cut to it. A nil err is replaced by a generic one, so the job never passes as done. With an
// Inline driver (Sync) there are no retries, and the error reaches the Dispatch caller unchanged.
func RetryAfter(delay time.Duration, err error) error {
	if err == nil {
		err = errRetryRequested
	}

	return &RetryAfterError{Delay: clampDelay(delay), Err: err}
}

func clampDelay(d time.Duration) time.Duration { return min(max(d, 0), MaxRetryAfter) }

// retryDelay returns the delay a handler asked for in err, if any.
func retryDelay(err error) (time.Duration, bool) {
	e, ok := errors.AsType[*RetryAfterError](err)
	if !ok {
		return 0, false
	}

	// The field is exported: a value built by hand is bounded here too.
	return clampDelay(e.Delay), true
}
