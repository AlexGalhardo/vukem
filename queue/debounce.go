package queue

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// Debounce collapses a burst of dispatches into one run: while a job of the same kind with the same key is waiting,
// another dispatch replaces its payload with the newer one and pushes it delay into the future, instead of storing a
// second job. maxWait bounds how long the pushing can go on, counted from the first dispatch of the waiting job, so a
// constant stream still runs; 0 means ten times delay, and a value below delay means delay.
//
// A job that is running is not touched: the next dispatch stores a new one. A job waiting for a retry is replaced,
// with its attempts reset, since the newer payload supersedes it. The key is scoped to the job kind and to the
// scoping propagators ([Propagator].Scope), so each tenant debounces its own jobs.
//
//	err := q.Dispatch(ctx, Reindex{ID: id}, queue.Debounce(strconv.Itoa(id), 30*time.Second, 5*time.Minute))
//
// It replaces [Delay] and cannot be combined with [Unique] or a chain. The driver must be a [Debouncer]; an Inline
// driver (Sync) cannot wait and returns [ErrInlineDelay].
func Debounce(key string, delay, maxWait time.Duration) Option {
	return func(o *options) { o.debounce = &debounce{key: key, delay: delay, maxWait: maxWait} }
}

type debounce struct {
	key            string
	delay, maxWait time.Duration
}

// defaultMaxWaitFactor gives the maximum wait of a Debounce without one.
const defaultMaxWaitFactor = 10

func (d *debounce) wait() time.Duration {
	if d.maxWait <= 0 {
		return defaultMaxWaitFactor * d.delay
	}

	return max(d.maxWait, d.delay)
}

// Debouncer is implemented by drivers that can replace a waiting job (Memory, Database and Fake do). Debounce on any
// other driver fails with [ErrDebounceUnsupported].
type Debouncer interface {
	// PushDebounced stores m, or replaces the waiting job stored under its key, keeping that job's creation time:
	// the replacement is available at m.AvailableAt, but no later than maxWait after the creation. It sets m.ID to
	// the id of the stored job. ex is the transaction to work in, or nil.
	PushDebounced(ctx context.Context, ex database.Executor, m *Message, maxWait time.Duration) error
}

// Errors of a [Debounce] dispatch.
var (
	ErrDebounceUnsupported = errors.New("queue: this driver does not support Debounce")
	ErrDebounceOption      = errors.New("queue: Debounce needs a positive delay and cannot be combined with Unique")
)

// debouncePrefix starts the id of a debounced job.
const debouncePrefix = "d:"

// debounceSlots is how many jobs of one key can be running at once while a newer one still has a place to wait
// in. Beyond it a dispatch stores an ordinary delayed job.
const debounceSlots = 8

func debounced(m *Message) bool { return strings.HasPrefix(m.ID, debouncePrefix) }

// slotIDs returns the ids the jobs of the key of id can be stored under. A running job keeps its id until it
// settles, so the one waiting behind it needs another.
func slotIDs(id string) []string {
	base, marked := strings.CutSuffix(id, valuesSuffix)

	ids := make([]string, debounceSlots)
	for i := range ids {
		ids[i] = base + ":" + strconv.Itoa(i)
		if marked {
			ids[i] += valuesSuffix
		}
	}

	return ids
}

// pushDebounced stores or replaces m in the transaction of ex, if any.
func (q *Queue) pushDebounced(ctx context.Context, ex database.Executor, m *Message, maxWait time.Duration) error {
	d, ok := q.driver.(Debouncer)
	if !ok {
		return ErrDebounceUnsupported
	}

	return d.PushDebounced(ctx, ex, m, maxWait)
}
