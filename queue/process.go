package queue

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// delivery is one reserved message being processed.
type delivery struct {
	// msg is what the driver handed out, and what is settled.
	msg *Message
	// job is what the handler sees: the real kind and payload.
	job Message
	// env is what travels around the payload of a chained job, or nil.
	env *envelope
	// batch is what travels around the payload of a batch job or callback, or nil.
	batch *batchEnvelope
	h     handler
	known bool
}

// isBatchMember reports whether d is one of a batch's tracked member jobs.
func (d *delivery) isBatchMember() bool { return d.batch != nil && d.batch.Index >= 0 }

// open reads what msg holds and finds its handler.
func (q *Queue) open(m *Message) (*delivery, error) {
	d := &delivery{msg: m, job: *m}

	var err error

	if strings.HasPrefix(m.Kind, batchPrefix) {
		d.job.Kind, d.job.Payload, d.batch, err = unwrapBatchMessage(m)
	} else {
		d.job.Kind, d.job.Payload, d.env, err = unwrapMessage(m)
	}

	q.mu.RLock()
	d.h, d.known = q.handlers[d.job.Kind]
	q.mu.RUnlock()

	switch {
	case err != nil:
	case valuesLost(m):
		// Running it without its tenant could touch another one's data.
		err = fmt.Errorf("%w: %w", ErrValuesLost, ErrPermanent)
	case !d.known:
		err = fmt.Errorf("%w: %q", ErrUnknownKind, d.job.Kind)
	case d.env.follows() && !q.chains():
		err = fmt.Errorf("%w: %s", ErrChainUnsupported, d.job.Kind)
	}

	if err != nil {
		// No attempt can succeed.
		m.MaxRetries, d.job.MaxRetries = 0, 0
	}

	return d, err
}

func (q *Queue) batchIsCancelled(ctx context.Context, batchID string, timeout time.Duration) bool {
	b, ok := q.driver.(Batcher)
	if !ok {
		return false
	}

	var cancelled bool

	err := bounded(ctx, timeout, func(ctx context.Context) error {
		var cerr error

		cancelled, cerr = b.BatchCancelled(ctx, batchID)

		return cerr
	})
	if err != nil {
		q.log.WarnContext(ctx, "queue: check batch cancellation", "batch", batchID, "err", err)
		return false
	}

	return cancelled
}

// process runs m with runCtx and settles it with ctx, each driver call
// bounded by settleTimeout (0 = no bound). interrupted reports whether the
// worker cancelled runCtx at shutdown: a failure caused by that cancel
// sends the job back without using an attempt, MaxFreeInterruptions times
// in a row.
func (q *Queue) process(runCtx, ctx context.Context, m *Message, interrupted func() bool,
	settleTimeout time.Duration,
) error {
	freeSoFar := interruptions(m.LastError)
	m.Attempts++

	var state attemptState

	start := time.Now()

	d, err := q.open(m)
	if err == nil && d.isBatchMember() && q.batchIsCancelled(ctx, d.batch.BatchID, settleTimeout) {
		return q.settleBatch(ctx, d, BatchSkipped, nil, settleTimeout)
	}

	if err == nil {
		if d.env != nil {
			state.failure = d.env.Failure
		}

		if d.batch != nil {
			state.batchID = d.batch.BatchID
			if d.batch.Failure != nil {
				state.failure = d.batch.Failure
			}
		}

		err = q.attempt(runCtx, d.h, &d.job, Attempt{Number: m.Attempts, MaxRetries: m.MaxRetries}, &state)
	}

	took := time.Since(start)
	observed := q.observerContext(ctx, d.job.Meta)

	if err == nil {
		q.observe(observed, &d.job, JobProcessed, took, nil, false)
		return q.succeed(ctx, d, settleTimeout)
	}

	if d.isBatchMember() && errors.Is(err, errBatchCancelled) {
		return q.settleBatch(ctx, d, BatchSkipped, nil, settleTimeout)
	}

	// ErrPermanent is the handler's own verdict that retrying cannot help:
	// it overrides both the shutdown grace and the remaining retries.
	permanent := errors.Is(err, ErrPermanent)
	cancelled := errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
	free := !permanent && cancelled && interrupted != nil && interrupted() && freeSoFar < MaxFreeInterruptions
	exhausted := m.Attempts > m.MaxRetries

	// A job held back by a middleware did not run: its attempt is given back
	// for up to MaxDeferral.
	now := q.clock().UTC()
	held := !permanent && state.held()
	since := heldSince(m.LastError, now)
	waiting := held && now.Sub(since) < MaxDeferral

	// A free interruption is not the job's last attempt even when its
	// number is already past the limit: the attempt is given back.
	q.observe(observed, &d.job, JobFailed, took, err, permanent || (!free && !waiting && exhausted))

	m.LastError = err.Error()
	if held {
		m.LastError = fmt.Sprintf("%s%s: %v", deferredPrefix, since.Format(time.RFC3339), err)
	}

	log := q.log.With("job", d.job.Kind, "id", m.ID, "attempt", m.Attempts, "err", err)

	switch {
	case free:
		m.Attempts--
		m.AvailableAt = q.clock().UTC()
		m.LastError = fmt.Sprintf("%s%d/%d): %v", interruptedPrefix, freeSoFar+1, MaxFreeInterruptions, err)
		log.WarnContext(ctx, "job interrupted by shutdown: released", "interruptions", freeSoFar+1)
	case waiting:
		m.Attempts--
		delay, _ := retryDelay(err)
		m.AvailableAt = now.Add(delay)
		log.InfoContext(ctx, "job held back", "at", m.AvailableAt)
	case permanent:
		log.ErrorContext(ctx, "job failed permanently: not retried")
		return q.giveUp(ctx, d, settleTimeout)
	case exhausted:
		log.ErrorContext(ctx, "job failed")
		return q.giveUp(ctx, d, settleTimeout)
	default:
		if d.isBatchMember() && q.batchIsCancelled(ctx, d.batch.BatchID, settleTimeout) {
			return q.settleBatch(ctx, d, BatchSkipped, nil, settleTimeout)
		}

		m.AvailableAt = q.clock().UTC().Add(d.retryIn(m.Attempts, err))
		log.WarnContext(ctx, "job will be retried", "at", m.AvailableAt)
	}

	return bounded(ctx, settleTimeout, func(ctx context.Context) error { return q.driver.Release(ctx, m) })
}

// retryIn is the wait before the next attempt: what the handler asked for
// with RetryAfter, or its backoff.
func (d *delivery) retryIn(attempt int, err error) time.Duration {
	if delay, asked := retryDelay(err); asked {
		return delay
	}

	backoff := defaults().backoff
	if d.known && d.h.opts.backoff != nil {
		backoff = d.h.opts.backoff
	}

	return backoff(attempt)
}

// bounded runs one driver call with at most timeout (0 = no bound).
func bounded(ctx context.Context, timeout time.Duration, call func(context.Context) error) error {
	if timeout <= 0 {
		return call(ctx)
	}

	sctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	return call(sctx)
}

// succeed removes a job that worked, storing the next step of its chain or
// settling its batch in the same operation.
func (q *Queue) succeed(ctx context.Context, d *delivery, timeout time.Duration) error {
	if d.isBatchMember() {
		return q.settleBatch(ctx, d, BatchSucceeded, nil, timeout)
	}

	next, ok := q.nextStep(d)
	if !ok {
		return bounded(ctx, timeout, func(ctx context.Context) error { return q.driver.Ack(ctx, d.msg) })
	}

	c, ok := q.driver.(Chainer)
	if !ok {
		return fmt.Errorf("%w: %s", ErrChainUnsupported, d.job.Kind)
	}

	err := bounded(ctx, timeout, func(ctx context.Context) error {
		return c.AckAndPush(ctx, d.msg, []*Message{next})
	})
	if err == nil {
		q.observeDispatched(ctx, next)
	}

	return err
}

// giveUp moves a job to the failed jobs, storing the Catch job of its chain or
// settling its batch in the same operation. A job that lost its values stores
// none: the Catch job would run without them too.
func (q *Queue) giveUp(ctx context.Context, d *delivery, timeout time.Duration) error {
	if d.isBatchMember() {
		return q.settleBatch(ctx, d, BatchFailed, failureOf(d.msg, d.job.Kind, d.msg.LastError), timeout)
	}

	catch, ok := q.catchStep(d)
	c, chainer := q.driver.(Chainer)
	ok = ok && !valuesLost(d.msg)

	// Without a Chainer the chain was refused before it ran: fail it as it
	// is, with everything still in the payload.
	if !ok || !chainer {
		return bounded(ctx, timeout, func(ctx context.Context) error { return q.driver.Fail(ctx, d.msg) })
	}

	err := bounded(ctx, timeout, func(ctx context.Context) error {
		return c.FailAndPush(ctx, d.msg, []*Message{catch})
	})
	if err == nil {
		q.observeDispatched(ctx, catch)
	}

	return err
}

func (q *Queue) observeDispatched(ctx context.Context, m *Message) {
	view := *m
	view.Kind, view.Payload, _ = unwrapDisplay(m)
	q.observe(ctx, &view, JobDispatched, 0, nil, false)
}
