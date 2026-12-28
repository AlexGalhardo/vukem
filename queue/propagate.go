package queue

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// Propagator carries one value of the dispatching context to the context of the job, such as a tenant or a request
// id. Nothing travels unless the app registers a propagator for it with [Queue.Propagate].
//
// The value is stored in clear with the job and in the failed jobs. Never propagate a password, a token, a session
// id or any other secret; carry the id of what the handler must load instead.
type Propagator struct {
	// Key names the value in the stored job. It must be stable across deploys, like a job kind.
	Key string
	// Extract reads the value from the context of the dispatch; false leaves the job without it.
	Extract func(ctx context.Context) (string, bool)
	// Inject returns a context derived from ctx that holds value.
	Inject func(ctx context.Context, value string) context.Context
	// Scope says the value separates jobs of one kind from each other, as a tenant does: the key of [Unique] is then
	// one key per value, so the job of one tenant never counts as a duplicate of another's. Leave it false for
	// values that differ between dispatches of the same work, such as a request id, or Unique would stop matching.
	Scope bool
}

// MaxMetaBytes bounds the keys and values the propagators add to one job.
const MaxMetaBytes = 8 << 10

// ErrMetaTooLarge is returned by a dispatch whose propagated values exceed [MaxMetaBytes].
var ErrMetaTooLarge = errors.New("queue: propagated values are too large")

// ErrDuplicatePropagator is returned by [Queue.Propagate] for a key registered twice.
var ErrDuplicatePropagator = errors.New("queue: propagator key already registered")

// Propagate registers the values that travel from the dispatcher to the job. Call it before the queue is used, in
// every process that dispatches or works; apps built with vukem.New use vukem.WithQueuePropagator.
//
// The database driver stores them in the meta column of the jobs table, which [Database.CreateTables] and
// [Migrations] add. Without the column, a dispatch that has a value to carry fails with [ErrNoMetaColumn]: a job
// that expects a tenant is never queued without it.
func (q *Queue) Propagate(propagators ...Propagator) error {
	q.mu.Lock()
	defer q.mu.Unlock()

	all := slices.Clone(q.propagators)

	for _, p := range propagators {
		if p.Key == "" || p.Extract == nil || p.Inject == nil {
			return fmt.Errorf("queue: propagator %q needs a key, Extract and Inject", p.Key)
		}

		if slices.ContainsFunc(all, func(o Propagator) bool { return o.Key == p.Key }) {
			return fmt.Errorf("%w: %q", ErrDuplicatePropagator, p.Key)
		}

		all = append(all, p)
	}

	q.propagators = all

	return nil
}

func (q *Queue) propagatorList() []Propagator {
	q.mu.RLock()
	defer q.mu.RUnlock()

	return q.propagators
}

// extractMeta returns the values of ctx the registered propagators carry, and
// the scope: the keys and values of those that scope uniqueness, by key.
func (q *Queue) extractMeta(ctx context.Context) (map[string]string, []string, error) {
	var (
		meta map[string]string
		size int
	)

	for _, p := range q.propagatorList() {
		v, ok := p.Extract(ctx)
		if !ok {
			continue
		}

		if meta == nil {
			meta = map[string]string{}
		}

		meta[p.Key] = v
		size += len(p.Key) + len(v)
	}

	if size > MaxMetaBytes {
		return nil, nil, fmt.Errorf("%w: %d bytes over the keys %v", ErrMetaTooLarge, size,
			slices.Sorted(maps.Keys(meta)))
	}

	return meta, q.scopeOf(meta), nil
}

// scopeOf returns the keys and values of meta whose propagator scopes, by key.
func (q *Queue) scopeOf(meta map[string]string) []string {
	var keys []string

	for _, p := range q.propagatorList() {
		if _, ok := meta[p.Key]; ok && p.Scope {
			keys = append(keys, p.Key)
		}
	}

	slices.Sort(keys)

	scope := make([]string, 0, 2*len(keys))
	for _, key := range keys {
		scope = append(scope, key, meta[key])
	}

	return scope
}

// valuesSuffix ends the id of a job that was dispatched with values. The id is the one field every release and every
// driver keeps, so a job whose values were lost on the way (a table without the column, a worker of an older
// release) is recognized and never runs without them.
const valuesSuffix = "+v"

// ErrValuesLost is the failure of a job that was dispatched with propagated values and no longer has them. It is
// permanent: the job stays in the failed jobs and [Database.Retry] refuses it. Dispatch the work again instead.
// [Queue.DispatchKindCarriedTx] and [DecodeCarried] return it for values that can no longer be restored.
var ErrValuesLost = errors.New("queue: the job lost its propagated values")

// markValues records in id that the job has values.
func markValues(id string) string {
	if strings.HasSuffix(id, valuesSuffix) {
		return id
	}

	return id + valuesSuffix
}

// valuesLost reports a job that should have values and has none.
func valuesLost(m *Message) bool { return len(m.Meta) == 0 && strings.HasSuffix(m.ID, valuesSuffix) }

// scopedID is the id of a unique or debounced job dispatched inside a scope. Every part is length-prefixed, so no
// two sets of parts encode alike, and the "s:" keeps it apart from the ids of unscoped jobs.
func scopedID(prefix, kind, key string, scope []string) string {
	var b []byte

	for _, part := range append([]string{kind, key}, scope...) {
		b = binary.AppendUvarint(b, uint64(len(part)))
		b = append(b, part...)
	}

	sum := sha256.Sum256(b)

	return prefix + "s:" + hex.EncodeToString(sum[:16])
}

// injectMeta puts the values of meta into ctx. A key without a propagator here is ignored.
func (q *Queue) injectMeta(ctx context.Context, meta map[string]string) context.Context {
	if len(meta) == 0 {
		return ctx
	}

	for _, p := range q.propagatorList() {
		if v, ok := meta[p.Key]; ok {
			ctx = p.Inject(ctx, v)
		}
	}

	return ctx
}
