package queue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// JobChain is jobs that run one after another; build it with [Chain].
type JobChain struct {
	jobs  []Job
	catch Job
}

// Chain returns a chain of jobs: each one is queued only when the one before it succeeded. Send it with
// [Queue.DispatchChain].
func Chain(jobs ...Job) JobChain { return JobChain{jobs: slices.Clone(jobs)} }

// Catch returns the chain with a job to run when one of its steps fails for good: out of retries, [ErrPermanent],
// cancelled with [Queue.Cancel] or of a kind the worker does not know. Its handler reads the failed step with
// [FailureFrom].
func (c JobChain) Catch(j Job) JobChain {
	c.catch = j
	return c
}

// Chainer is implemented by drivers that settle a job and store the ones that follow it in one atomic operation
// (Memory, Database and Fake do): a crash leaves either the job or its followers, never both or none. A chain sent
// to any other driver fails with [ErrChainUnsupported].
type Chainer interface {
	// AckAndPush removes done and stores next.
	AckAndPush(ctx context.Context, done *Message, next []*Message) error
	// FailAndPush moves failed to the failed jobs and stores next.
	FailAndPush(ctx context.Context, failed *Message, next []*Message) error
}

// Errors of [Queue.DispatchChain].
var (
	ErrChainUnsupported = errors.New("queue: this driver does not support job chains")
	ErrEmptyChain       = errors.New("queue: a chain needs at least one job")
	ErrChainOption      = errors.New("queue: Unique and Debounce do not apply to a chain")
)

// Failure is the step a chain stopped at.
type Failure struct {
	// ID, Kind and Error are those of the failed job; Error is cut at 4 KiB.
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Error string `json:"error"`
}

// FailureFrom returns the failed step, inside the handler of the Catch job of a chain; false anywhere else.
func FailureFrom(ctx context.Context) (Failure, bool) {
	s, ok := stateFrom(ctx)
	if !ok || s.failure == nil {
		return Failure{}, false
	}

	return *s.failure, true
}

// maxFailureText bounds the error a Catch job carries.
const maxFailureText = 4 << 10

func failureOf(m *Message, kind, text string) *Failure {
	if len(text) > maxFailureText {
		text = strings.ToValidUTF8(text[:maxFailureText], "")
	}

	return &Failure{ID: m.ID, Kind: kind, Error: text}
}

// chainPrefix marks the kind of a message whose payload is an envelope. A worker of a release without chains does
// not know such a kind, so it moves the job to the failed jobs with everything it carries instead of running the
// step and silently dropping the rest.
const chainPrefix = "vukem.chain:"

// envelope is what travels in the payload of a chained job.
type envelope struct {
	Payload json.RawMessage `json:"payload"`
	Next    []step          `json:"next,omitempty"`
	Catch   *step           `json:"catch,omitempty"`
	// Failure is set on the message of a Catch job.
	Failure *Failure `json:"failure,omitempty"`
}

// follows reports whether settling the job stores another one.
func (e *envelope) follows() bool { return e != nil && (len(e.Next) > 0 || e.Catch != nil) }

// step is a job that is not queued yet, with the options it was given.
type step struct {
	Kind       string          `json:"kind"`
	Payload    json.RawMessage `json:"payload"`
	Queue      string          `json:"queue"`
	MaxRetries int             `json:"max_retries"`
	Timeout    time.Duration   `json:"timeout"`
}

func stepOf(m *Message) step {
	return step{Kind: m.Kind, Payload: m.Payload, Queue: m.Queue, MaxRetries: m.MaxRetries, Timeout: m.Timeout}
}

// seal puts env into m when it has more to carry than the payload; a plain job stays readable by any worker.
func seal(m *Message, env envelope) error {
	if !env.follows() && env.Failure == nil {
		return nil
	}

	env.Payload = m.Payload

	b, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("queue: encode the chain of %s: %w", m.Kind, err)
	}

	m.Kind, m.Payload = chainPrefix+m.Kind, b

	return nil
}

// unwrapMessage returns the kind and payload the handler of m sees, and the envelope around them if there is one.
func unwrapMessage(m *Message) (kind string, payload json.RawMessage, env *envelope, err error) {
	kind, ok := strings.CutPrefix(m.Kind, chainPrefix)
	if !ok {
		return m.Kind, m.Payload, nil, nil
	}

	env = &envelope{}
	if err := json.Unmarshal(m.Payload, env); err != nil {
		return kind, m.Payload, nil, fmt.Errorf("queue: decode the chain of %s: %w", kind, err)
	}

	return kind, env.Payload, env, nil
}

// unwrapDisplay returns the user-facing kind and payload of a chain, batch or plain message.
func unwrapDisplay(m *Message) (kind string, payload json.RawMessage, err error) {
	if strings.HasPrefix(m.Kind, batchPrefix) {
		kind, payload, _, err = unwrapBatchMessage(m)
		return kind, payload, err
	}

	kind, payload, _, err = unwrapMessage(m)

	return kind, payload, err
}

// chains reports whether the driver can store followers atomically.
func (q *Queue) chains() bool {
	_, ok := q.driver.(Chainer)
	return ok
}

// follower returns the message of s, available now, carrying the meta of the job before it.
func (q *Queue) follower(s step, env envelope, meta map[string]string) (*Message, error) {
	now := q.clock().UTC()
	m := &Message{
		ID: newID(), Kind: s.Kind, Queue: s.Queue, Payload: s.Payload, MaxRetries: s.MaxRetries, Timeout: s.Timeout,
		AvailableAt: now, CreatedAt: now, Meta: meta,
	}
	if required(meta) {
		m.ID = markValues(m.ID)
	}

	return m, seal(m, env)
}

// nextStep is the message to store when the job of d succeeds.
func (q *Queue) nextStep(d *delivery) (*Message, bool) {
	if d.env == nil || len(d.env.Next) == 0 {
		return nil, false
	}

	m, err := q.follower(d.env.Next[0], envelope{Next: d.env.Next[1:], Catch: d.env.Catch}, d.msg.Meta)
	if err != nil {
		// Unreachable: everything in the envelope was decoded from JSON.
		q.log.Error("queue: build the next step", "id", d.msg.ID, "err", err)
		return nil, false
	}

	return m, true
}

// catchStep is the message to store when the job of d fails for good.
func (q *Queue) catchStep(d *delivery) (*Message, bool) {
	if d.env == nil || d.env.Catch == nil {
		return nil, false
	}

	m, err := q.follower(*d.env.Catch, envelope{Failure: failureOf(d.msg, d.job.Kind, d.msg.LastError)},
		d.msg.Meta)
	if err != nil {
		q.log.Error("queue: build the catch job", "id", d.msg.ID, "err", err)
		return nil, false
	}

	return m, true
}

// chained is a chain ready to be sent.
type chained struct {
	jobs   []*Message
	hs     []handler
	catch  *Message
	catchH handler
}

// prepare builds and checks every message of c, so that a typo does not fail in the middle of the chain.
func (q *Queue) prepare(ctx context.Context, c JobChain, opts []Option) (*chained, error) {
	if len(c.jobs) == 0 {
		return nil, ErrEmptyChain
	}

	out := &chained{}

	one := func(j Job) (*Message, handler, error) {
		if j == nil {
			return nil, handler{}, ErrEmptyChain
		}

		m, h, err := q.message(ctx, j.Kind(), j, opts)
		if err != nil {
			return nil, handler{}, err
		}

		if strings.HasPrefix(m.ID, "u:") || debounced(m) {
			return nil, handler{}, fmt.Errorf("%w: %s", ErrChainOption, m.Kind)
		}

		return m, h, nil
	}

	for i, j := range c.jobs {
		m, h, err := one(j)
		if err != nil {
			return nil, err
		}

		// A delay holds back the chain, not every step.
		if i > 0 {
			m.AvailableAt = m.CreatedAt
		}

		out.jobs, out.hs = append(out.jobs, m), append(out.hs, h)
	}

	if c.catch != nil {
		m, h, err := one(c.catch)
		if err != nil {
			return nil, err
		}

		m.AvailableAt = m.CreatedAt
		out.catch, out.catchH = m, h
	}

	if err := q.check(out.jobs[0]); err != nil {
		return nil, err
	}

	if !q.inline() && (len(out.jobs) > 1 || out.catch != nil) && !q.chains() {
		return nil, fmt.Errorf("%w: %s", ErrChainUnsupported, out.jobs[0].Kind)
	}

	return out, nil
}

// first returns the message that starts the chain on a driver with storage.
func (c *chained) first() (*Message, error) {
	env := envelope{}
	for _, m := range c.jobs[1:] {
		env.Next = append(env.Next, stepOf(m))
	}

	if c.catch != nil {
		s := stepOf(c.catch)
		env.Catch = &s
	}

	m := *c.jobs[0]

	return &m, seal(&m, env)
}

// sendChain stores the start of c, or runs it all on an Inline driver.
func (q *Queue) sendChain(ctx context.Context, c *chained) error {
	if q.inline() {
		return q.runChain(ctx, c)
	}

	m, err := c.first()
	if err != nil {
		return err
	}

	if err := q.driver.Push(ctx, m); err != nil {
		return err
	}

	q.observeDispatched(ctx, m)

	return nil
}

// runChain runs the steps one after another in the caller's goroutine, then the Catch job if one failed.
func (q *Queue) runChain(ctx context.Context, c *chained) error {
	for i, m := range c.jobs {
		err := q.runInline(ctx, c.hs[i], m, &attemptState{})
		if err == nil {
			continue
		}

		if c.catch != nil {
			state := &attemptState{failure: failureOf(m, m.Kind, err.Error())}
			err = errors.Join(err, q.runInline(ctx, c.catchH, c.catch, state))
		}

		return err
	}

	return nil
}

// DispatchChain queues the first job of c; each next one is queued when the one before succeeded, in the same
// driver operation that removes it, so a crash neither loses nor repeats a step (a step still runs at least once).
//
//	err := q.DispatchChain(ctx, queue.Chain(Extract{ID: id}, Transcribe{ID: id}, Summarize{ID: id}).
//		Catch(MarkFailed{ID: id}), queue.OnQueue("media"))
//
// Every kind must be registered. opts apply to every step, except Delay, which only holds back the first; Unique
// and Debounce are refused ([ErrChainOption]). A retried step does not start the next one. A step that fails for
// good stops the chain, keeping the remaining steps with it in the failed jobs: retrying it resumes the chain from
// there, and forgetting it drops them. A driver that is not a [Chainer] is refused with [ErrChainUnsupported]. An
// Inline driver (Sync) runs the whole chain before returning and stops at the first error.
func (q *Queue) DispatchChain(ctx context.Context, c JobChain, opts ...Option) error {
	chain, err := q.prepare(ctx, c, opts)
	if err != nil {
		return err
	}

	return q.sendChain(ctx, chain)
}

// DispatchChainTx is [Queue.DispatchChain] tied to the transaction of ex, with the rules of [Queue.DispatchTx].
func (q *Queue) DispatchChainTx(ctx context.Context, ex database.Executor, c JobChain, opts ...Option) error {
	chain, err := q.prepare(ctx, c, opts)
	if err != nil {
		return err
	}

	if tp, ok := q.driver.(TxPusher); ok {
		m, err := chain.first()
		if err != nil {
			return err
		}

		if err := tp.PushTx(ctx, ex, m); err != nil {
			return err
		}

		q.observeDispatched(ctx, m)

		return nil
	}

	return q.afterCommit(ctx, ex, chain.jobs[0], func(ctx context.Context) error { return q.sendChain(ctx, chain) })
}
