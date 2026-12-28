package queue

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// Batch describes a group of jobs dispatched together and tracked under one id.
// Send it with [Queue.DispatchBatch] or [Queue.DispatchBatchTx].
//
// Then, Catch and Finally are jobs, not functions, so they survive a restart.
// Inside any job of the batch (member jobs and callbacks), [BatchIDFrom]
// returns the batch id; inside Catch (and Finally after a failure),
// [FailureFrom] returns the first failed member job.
type Batch struct {
	// Name is an optional label recorded on the batch and returned in [BatchStatus].
	Name string
	// Jobs are the jobs to run. Every kind must be registered. An empty slice
	// creates a finished batch that immediately queues Then and Finally.
	Jobs []Job
	// Then runs once when every job in the batch succeeds and the batch was not cancelled.
	Then Job
	// Catch runs once on the first member job that fails for good.
	Catch Job
	// Finally runs once when the batch finishes, whether it succeeded, failed or was cancelled.
	Finally Job
	// AllowFailures lets the remaining jobs keep running after one fails.
	// When false (the default), the first final failure cancels the batch so
	// waiting jobs do not start.
	AllowFailures bool
}

// BatchStatus is the state of a job batch at the moment it was read with [Queue.BatchStatus].
type BatchStatus struct {
	ID            string
	Name          string
	Total         int
	Pending       int
	Failed        int
	Cancelled     bool
	AllowFailures bool
	CreatedAt     time.Time
	CancelledAt   time.Time
	FinishedAt    time.Time
}

// Finished reports whether the batch has no pending work left.
func (s BatchStatus) Finished() bool { return !s.FinishedAt.IsZero() }

// Processed returns how many jobs of the batch have settled (succeeded, failed
// or skipped on cancel).
func (s BatchStatus) Processed() int { return max(s.Total-s.Pending, 0) }

// Progress returns the settled fraction in [0, 1]; an empty batch returns 1.
func (s BatchStatus) Progress() float64 {
	if s.Total <= 0 {
		return 1
	}

	return min(max(float64(s.Processed())/float64(s.Total), 0), 1)
}

// BatchOutcome describes how a batch member job settled.
type BatchOutcome int

const (
	// BatchSucceeded marks a member job that finished without error.
	BatchSucceeded BatchOutcome = iota
	// BatchFailed marks a member job that failed for good.
	BatchFailed
	// BatchSkipped marks a member job skipped because its batch was cancelled.
	BatchSkipped
)

// BatchRecord is the initial state of a batch handed to [Batcher.CreateBatch].
type BatchRecord struct {
	ID            string
	Name          string
	Scope         string
	Total         int
	AllowFailures bool
	Then          *Message
	Catch         *Message
	Finally       *Message
	Meta          map[string]string
	CreatedAt     time.Time
	FinishedAt    time.Time
}

// Batcher is implemented by drivers that track job batches atomically (Memory,
// Database and Fake do). [Queue.DispatchBatch], [Queue.BatchStatus],
// [Queue.CancelBatch] and [Queue.PruneBatches] fail with [ErrBatchUnsupported]
// on any other driver.
type Batcher interface {
	// CreateBatch stores rec and enqueues jobs atomically. ex is the
	// transaction to work in, or nil.
	CreateBatch(ctx context.Context, ex database.Executor, rec *BatchRecord, jobs []*Message) error
	// BatchStatus returns the state of the batch id in scope, or [ErrBatchNotFound].
	BatchStatus(ctx context.Context, id, scope string) (BatchStatus, error)
	// BatchCancelled reports whether the batch id has been cancelled.
	BatchCancelled(ctx context.Context, id string) (bool, error)
	// CancelBatch marks the batch id in scope cancelled, drops its waiting
	// member jobs and enqueues Finally if none remain running. It returns the
	// messages enqueued, or [ErrBatchNotFound] when missing or outside scope.
	CancelBatch(ctx context.Context, id, scope string) ([]*Message, error)
	// SettleBatchJob settles member job m (index of batchID) with outcome and
	// optional failure in one atomic operation, enqueuing any triggered
	// callbacks (Catch, Then, Finally) and returning them.
	SettleBatchJob(ctx context.Context, m *Message, batchID string, index int,
		outcome BatchOutcome, failure *Failure) ([]*Message, error)
	// PruneBatches deletes finished or cancelled batches whose terminal time is
	// before cutoff, returning how many were removed.
	PruneBatches(ctx context.Context, cutoff time.Time) (int64, error)
}

// Errors returned by batch operations.
var (
	ErrBatchUnsupported = errors.New("queue: this driver does not support job batches")
	ErrBatchNotFound    = errors.New("queue: batch not found")
	ErrBatchOption      = errors.New("queue: Unique and Debounce do not apply to a batch, and jobs cannot be nil")
	ErrNoBatchTable     = errors.New("queue: the job_batches table is missing: run the queue migration")
	ErrScopedPrune      = errors.New("queue: PruneBatches deletes the batches of every scope: call it without one")
)

// errBatchCancelled is the context cause set when CancelBatch stops an
// in-process member job. It wraps ErrCancelled so handlers see ErrCancelled
// while the worker knows not to count it as a job failure.
var errBatchCancelled = fmt.Errorf("queue: batch cancelled: %w", ErrCancelled)

// batchPrefix marks the kind of a message that belongs to a batch. A worker of
// a release without batches does not know this kind and moves it to failed jobs
// instead of silently running it without updating batch counters.
const batchPrefix = "vukem.batch:"

// batchEnvelope travels in the payload of a batch member or callback message.
type batchEnvelope struct {
	Payload json.RawMessage `json:"payload"`
	BatchID string          `json:"batch_id"`
	// Index is 0..Total-1 for member jobs and -1 for Then/Catch/Finally callbacks.
	Index   int      `json:"index"`
	Failure *Failure `json:"failure,omitempty"`
}

func sealBatch(m *Message, env batchEnvelope) error {
	env.Payload = m.Payload

	b, err := json.Marshal(env)
	if err != nil {
		return fmt.Errorf("queue: encode batch envelope for %s: %w", m.Kind, err)
	}

	m.Kind, m.Payload = batchPrefix+m.Kind, b

	return nil
}

func unwrapBatchMessage(m *Message) (kind string, payload json.RawMessage, env *batchEnvelope, err error) {
	kind, ok := strings.CutPrefix(m.Kind, batchPrefix)
	if !ok {
		return m.Kind, m.Payload, nil, nil
	}

	env = &batchEnvelope{}
	if err := json.Unmarshal(m.Payload, env); err != nil {
		return kind, m.Payload, nil, fmt.Errorf("queue: decode batch envelope for %s: %w", kind, err)
	}

	return kind, env.Payload, env, nil
}

// WithBatchFailure returns a shallow copy of callback message m stamped with
// failure so [FailureFrom] returns it in the callback handler. Drivers
// implementing [Batcher] call it when enqueuing Catch or Finally after a failure.
func WithBatchFailure(m *Message, failure *Failure) (*Message, error) {
	if m == nil {
		return nil, nil
	}

	cp := *m
	if failure == nil {
		return &cp, nil
	}

	kind, payload, env, err := unwrapBatchMessage(&cp)
	if err != nil {
		return nil, err
	}

	if env == nil {
		return &cp, nil
	}

	nextEnv := *env
	nextEnv.Failure = failure
	cp.Kind, cp.Payload = kind, payload

	if err := sealBatch(&cp, nextEnv); err != nil {
		return nil, err
	}

	return &cp, nil
}

// BatchIDFrom returns the batch id inside a batch member job or a batch's
// Then, Catch or Finally handler; false anywhere else.
func BatchIDFrom(ctx context.Context) (string, bool) {
	s, ok := stateFrom(ctx)
	if !ok || s.batchID == "" {
		return "", false
	}

	return s.batchID, true
}

// hashScope returns a canonical, unambiguous scope string from scoping
// propagator key-value pairs, or "" when none are present.
func hashScope(scope []string) string {
	if len(scope) == 0 {
		return ""
	}

	var b []byte
	for _, part := range scope {
		b = binary.AppendUvarint(b, uint64(len(part)))
		b = append(b, part...)
	}

	sum := sha256.Sum256(b)

	return hex.EncodeToString(sum[:])
}

func batchJobID(batchID string, index int, hasMeta bool) string {
	id := "b:" + batchID + ":" + strconv.Itoa(index)
	if hasMeta {
		id = markValues(id)
	}

	return id
}

func batchCallbackID(prefix, batchID string, hasMeta bool) string {
	id := prefix + batchID
	if hasMeta {
		id = markValues(id)
	}

	return id
}

func parseBatchJobIndex(batchID, jobID string) (int, bool) {
	rest, ok := strings.CutPrefix(jobID, "b:"+batchID+":")
	if !ok {
		return 0, false
	}

	rest = strings.TrimSuffix(rest, valuesSuffix)

	idx, err := strconv.Atoi(rest)
	if err != nil || idx < 0 {
		return 0, false
	}

	return idx, true
}

func newSettledBits(total int) []byte {
	if total <= 0 {
		return nil
	}

	return make([]byte, (total+7)/8)
}

func markSettled(bits []byte, index int) bool {
	if index < 0 || index/8 >= len(bits) {
		return false
	}

	mask := byte(1 << (index % 8))
	if bits[index/8]&mask != 0 {
		return false
	}

	bits[index/8] |= mask

	return true
}

type preparedBatch struct {
	rec      *BatchRecord
	jobs     []*Message
	jobHs    []handler
	thenH    handler
	catchH   handler
	finallyH handler
	// inlineMsgs holds the unwrapped messages for Sync execution.
	inlineJobs []*Message
	inlineThen *Message
	inlineCat  *Message
	inlineFin  *Message
}

func (q *Queue) prepareBatch(ctx context.Context, b Batch, opts []Option) (*preparedBatch, error) {
	meta, scopeParts, err := q.extractMeta(ctx)
	if err != nil {
		return nil, err
	}

	now := q.clock().UTC()
	id := newID()
	hasMeta := required(meta)

	pb := &preparedBatch{
		rec: &BatchRecord{
			ID:            id,
			Name:          b.Name,
			Scope:         hashScope(scopeParts),
			Total:         len(b.Jobs),
			AllowFailures: b.AllowFailures,
			Meta:          meta,
			CreatedAt:     now,
		},
	}

	for i, j := range b.Jobs {
		if j == nil {
			return nil, fmt.Errorf("%w: job %d is nil", ErrBatchOption, i)
		}

		w, p, h, err := q.buildBatchMessage(j, opts, meta, now, id, batchJobID(id, i, hasMeta), i, true)
		if err != nil {
			return nil, err
		}

		pb.jobs = append(pb.jobs, w)
		pb.inlineJobs = append(pb.inlineJobs, p)
		pb.jobHs = append(pb.jobHs, h)
	}

	if err := q.prepareBatchCallbacks(b, opts, meta, now, id, hasMeta, pb); err != nil {
		return nil, err
	}

	if q.inline() {
		for _, m := range pb.inlineJobs {
			if m.AvailableAt.After(m.CreatedAt) {
				return nil, fmt.Errorf("%w: %s", ErrInlineDelay, m.Kind)
			}
		}

		return pb, nil
	}

	if _, ok := q.driver.(Batcher); !ok {
		return nil, ErrBatchUnsupported
	}

	return pb, nil
}

func (q *Queue) buildBatchMessage(
	j Job, opts []Option, meta map[string]string, now time.Time, batchID, msgID string, index int, keepDelay bool,
) (wrapped, plain *Message, h handler, err error) {
	m, h, err := q.build(j.Kind(), j, opts)
	if err != nil {
		return nil, nil, handler{}, err
	}

	if strings.HasPrefix(m.ID, "u:") || debounced(m) {
		return nil, nil, handler{}, fmt.Errorf("%w: %s", ErrBatchOption, m.Kind)
	}

	delay := max(m.AvailableAt.Sub(m.CreatedAt), 0)

	m.ID = msgID
	m.Meta = meta
	m.CreatedAt = now
	m.AvailableAt = now
	if keepDelay {
		m.AvailableAt = now.Add(delay)
	}

	plainCopy := *m

	wrappedCopy := *m
	if err := sealBatch(&wrappedCopy, batchEnvelope{BatchID: batchID, Index: index}); err != nil {
		return nil, nil, handler{}, err
	}

	return &wrappedCopy, &plainCopy, h, nil
}

func (q *Queue) prepareBatchCallbacks(
	b Batch, opts []Option, meta map[string]string, now time.Time, id string, hasMeta bool, pb *preparedBatch,
) error {
	if b.Then != nil {
		w, p, h, err := q.buildBatchMessage(b.Then, opts, meta, now, id, batchCallbackID("bt:", id, hasMeta), -1, false)
		if err != nil {
			return err
		}

		pb.rec.Then, pb.inlineThen, pb.thenH = w, p, h
	}

	if b.Catch != nil {
		w, p, h, err := q.buildBatchMessage(
			b.Catch, opts, meta, now, id, batchCallbackID("bc:", id, hasMeta), -1, false,
		)
		if err != nil {
			return err
		}

		pb.rec.Catch, pb.inlineCat, pb.catchH = w, p, h
	}

	if b.Finally != nil {
		w, p, h, err := q.buildBatchMessage(
			b.Finally, opts, meta, now, id, batchCallbackID("bf:", id, hasMeta), -1, false,
		)
		if err != nil {
			return err
		}

		pb.rec.Finally, pb.inlineFin, pb.finallyH = w, p, h
	}

	if len(b.Jobs) == 0 {
		pb.rec.FinishedAt = now
		if pb.rec.Then != nil {
			pb.jobs = append(pb.jobs, pb.rec.Then)
		}

		if pb.rec.Finally != nil {
			pb.jobs = append(pb.jobs, pb.rec.Finally)
		}
	}

	return nil
}

func (q *Queue) sendBatch(ctx context.Context, pb *preparedBatch) error {
	if q.inline() {
		return q.runBatchInline(ctx, pb)
	}

	b, ok := q.driver.(Batcher)
	if !ok {
		return ErrBatchUnsupported
	}

	if err := b.CreateBatch(ctx, nil, pb.rec, pb.jobs); err != nil {
		return err
	}

	for _, m := range pb.jobs {
		q.observeDispatched(ctx, m)
	}

	return nil
}

func (q *Queue) runBatchInline(ctx context.Context, pb *preparedBatch) error {
	var (
		errs         []error
		firstFailure *Failure
	)

	for i, m := range pb.inlineJobs {
		state := &attemptState{batchID: pb.rec.ID}

		err := q.runInline(ctx, pb.jobHs[i], m, state)
		if err == nil {
			continue
		}

		errs = append(errs, err)

		if firstFailure == nil {
			firstFailure = failureOf(m, m.Kind, err.Error())
			if pb.inlineCat != nil {
				catState := &attemptState{batchID: pb.rec.ID, failure: firstFailure}
				if cerr := q.runInline(ctx, pb.catchH, pb.inlineCat, catState); cerr != nil {
					errs = append(errs, cerr)
				}
			}
		}

		if !pb.rec.AllowFailures {
			break
		}
	}

	if firstFailure == nil && pb.inlineThen != nil {
		thenState := &attemptState{batchID: pb.rec.ID}
		if terr := q.runInline(ctx, pb.thenH, pb.inlineThen, thenState); terr != nil {
			errs = append(errs, terr)
		}
	}

	if pb.inlineFin != nil {
		finState := &attemptState{batchID: pb.rec.ID, failure: firstFailure}
		if ferr := q.runInline(ctx, pb.finallyH, pb.inlineFin, finState); ferr != nil {
			errs = append(errs, ferr)
		}
	}

	return errors.Join(errs...)
}

// DispatchBatch creates a tracked batch and enqueues its jobs. It returns the
// batch id for [Queue.BatchStatus] and [Queue.CancelBatch].
//
// Every job kind (including Then, Catch and Finally) must be registered. opts
// apply to every job of the batch, except Delay, which only holds back the
// member jobs; Unique and Debounce are refused ([ErrBatchOption]). An empty
// batch finishes at once and queues Then and Finally. A driver that is not a
// [Batcher] fails with [ErrBatchUnsupported]; an Inline driver (Sync) runs the
// batch inline and returns its combined errors.
func (q *Queue) DispatchBatch(ctx context.Context, b Batch, opts ...Option) (string, error) {
	pb, err := q.prepareBatch(ctx, b, opts)
	if err != nil {
		return "", err
	}

	if err := q.sendBatch(ctx, pb); err != nil {
		return "", err
	}

	return pb.rec.ID, nil
}

// DispatchBatchTx is [Queue.DispatchBatch] tied to the transaction of ex, with
// the rules of [Queue.DispatchTx].
func (q *Queue) DispatchBatchTx(ctx context.Context, ex database.Executor, b Batch, opts ...Option) (string, error) {
	pb, err := q.prepareBatch(ctx, b, opts)
	if err != nil {
		return "", err
	}

	if _, ok := q.driver.(TxPusher); ok {
		batcher, ok := q.driver.(Batcher)
		if !ok {
			return "", ErrBatchUnsupported
		}

		if err := batcher.CreateBatch(ctx, ex, pb.rec, pb.jobs); err != nil {
			return "", err
		}

		for _, m := range pb.jobs {
			q.observeDispatched(ctx, m)
		}

		return pb.rec.ID, nil
	}

	var firstMsg *Message
	if len(pb.jobs) > 0 {
		firstMsg = pb.jobs[0]
	} else {
		firstMsg = &Message{ID: pb.rec.ID, Kind: "vukem.batch"}
	}

	if err := q.afterCommit(ctx, ex, firstMsg, func(ctx context.Context) error {
		return q.sendBatch(ctx, pb)
	}); err != nil {
		return "", err
	}

	return pb.rec.ID, nil
}

func (q *Queue) callerScope(ctx context.Context) (string, error) {
	_, scopeParts, err := q.extractMeta(ctx)
	if err != nil {
		return "", err
	}

	return hashScope(scopeParts), nil
}

// BatchStatus returns the current status of the batch id. When scoping
// propagators ([Propagator].Scope) are registered, the context scope must match
// the dispatching scope or [ErrBatchNotFound] is returned.
func (q *Queue) BatchStatus(ctx context.Context, id string) (BatchStatus, error) {
	b, ok := q.driver.(Batcher)
	if !ok {
		return BatchStatus{}, ErrBatchUnsupported
	}

	scope, err := q.callerScope(ctx)
	if err != nil {
		return BatchStatus{}, err
	}

	return b.BatchStatus(ctx, id, scope)
}

// CancelBatch cancels the batch id: waiting member jobs are dropped before they
// start, running member jobs in this process have their context cancelled with
// [ErrCancelled], and Finally is queued once no member jobs remain in flight.
// Calling CancelBatch on a finished or already-cancelled batch is a no-op.
// When scoping propagators are registered, the context scope must match the
// dispatching scope or [ErrBatchNotFound] is returned.
func (q *Queue) CancelBatch(ctx context.Context, id string) error {
	b, ok := q.driver.(Batcher)
	if !ok {
		return ErrBatchUnsupported
	}

	scope, err := q.callerScope(ctx)
	if err != nil {
		return err
	}

	callbacks, err := b.CancelBatch(ctx, id, scope)
	if err != nil {
		return err
	}

	// Cancel in-process running jobs only after the store confirmed ownership.
	q.cancelBatchRunning(id)

	for _, cb := range callbacks {
		q.observeDispatched(ctx, cb)
	}

	return nil
}

// PruneBatches deletes finished or cancelled batches whose completion or
// cancellation time is before before, returning how many were deleted. Active
// batches are never pruned. A zero cutoff prunes nothing.
//
// It is maintenance over the batches of every scope, so a ctx that has a scope
// ([Propagator].Scope), such as a tenant's request, fails with [ErrScopedPrune].
func (q *Queue) PruneBatches(ctx context.Context, before time.Time) (int64, error) {
	b, ok := q.driver.(Batcher)
	if !ok {
		return 0, ErrBatchUnsupported
	}

	scope, err := q.callerScope(ctx)
	if err != nil {
		return 0, err
	}

	if scope != "" {
		return 0, ErrScopedPrune
	}

	if before.IsZero() {
		return 0, nil
	}

	return b.PruneBatches(ctx, before)
}

// settleBatch settles a batch member job atomically and emits observer events
// for any callbacks the driver queued.
func (q *Queue) settleBatch(ctx context.Context, d *delivery, outcome BatchOutcome,
	failure *Failure, timeout time.Duration,
) error {
	b, ok := q.driver.(Batcher)
	if !ok {
		if outcome == BatchFailed {
			return bounded(ctx, timeout, func(ctx context.Context) error { return q.driver.Fail(ctx, d.msg) })
		}

		return bounded(ctx, timeout, func(ctx context.Context) error { return q.driver.Ack(ctx, d.msg) })
	}

	var callbacks []*Message

	err := bounded(ctx, timeout, func(ctx context.Context) error {
		var serr error

		callbacks, serr = b.SettleBatchJob(ctx, d.msg, d.batch.BatchID, d.batch.Index, outcome, failure)

		return serr
	})
	if err == nil {
		for _, cb := range callbacks {
			q.observeDispatched(ctx, cb)
		}
	}

	return err
}

// cloneCallback copies m and stamps AvailableAt and CreatedAt with now.
func cloneCallback(m *Message, now time.Time) *Message {
	if m == nil {
		return nil
	}

	cp := *m
	cp.Payload = slices.Clone(m.Payload)
	cp.AvailableAt = now
	cp.CreatedAt = now

	return &cp
}
