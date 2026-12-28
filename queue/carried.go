package queue

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/AlexGalhardo/vukem/database"
)

// Carried holds what the propagators of a queue read from one context: the values that travel with a job, and the
// scope they put it in. Work that spans several jobs, such as a durable workflow run, takes it once with
// [Queue.Carry], stores it, and dispatches every later job with [Queue.DispatchKindCarriedTx], so that no job takes
// the values of whoever happens to dispatch it.
//
// It has no exported fields, so decoding a request into a struct can never fill it: it comes from [Queue.Carry] or
// [DecodeCarried], and [Queue.DispatchKindCarriedTx] refuses the zero value.
type Carried struct {
	meta     map[string]string
	scope    string
	captured bool
}

// Scope identifies the values of the propagators with [Propagator].Scope, such as a tenant: two contexts have the
// same scope when those values are equal, and it is "" when there are none. Compare it to decide whether a caller may
// see or change stored work. It is a hash, so it does not reveal the values.
func (c Carried) Scope() string { return c.scope }

// carriedForm is the stored form of [Carried].
type carriedForm struct {
	Version int               `json:"v"`
	Scope   string            `json:"scope,omitempty"`
	Meta    map[string]string `json:"meta,omitempty"`
}

const carriedVersion = 1

// Encode returns c in the form to store, never "". It holds the values in clear, as the jobs tables do.
func (c Carried) Encode() (string, error) {
	if !c.captured {
		return "", errNotCarried
	}

	b, err := json.Marshal(carriedForm{Version: carriedVersion, Scope: c.scope, Meta: c.meta})
	if err != nil {
		return "", fmt.Errorf("queue: encode the carried values: %w", err)
	}

	return string(b), nil
}

var errNotCarried = fmt.Errorf("%w: a Carried comes from Queue.Carry or DecodeCarried", ErrValuesLost)

// DecodeCarried reads what [Carried.Encode] returned. Anything else, "" included, fails with [ErrValuesLost].
func DecodeCarried(s string) (Carried, error) {
	var f carriedForm
	if err := json.Unmarshal([]byte(s), &f); err != nil {
		return Carried{}, fmt.Errorf("%w: decode the stored values: %w", ErrValuesLost, err)
	}

	if f.Version != carriedVersion || f.Scope != "" && len(f.Meta) == 0 {
		return Carried{}, fmt.Errorf("%w: the stored values are not readable", ErrValuesLost)
	}

	return Carried{meta: f.Meta, scope: f.Scope, captured: true}, nil
}

// Carry reads the values and the scope of ctx, as a dispatch from ctx would take them.
func (q *Queue) Carry(ctx context.Context) (Carried, error) {
	meta, scope, err := q.extractMeta(ctx)
	if err != nil {
		return Carried{}, err
	}

	return Carried{meta: meta, scope: hashScope(scope), captured: true}, nil
}

// DispatchKindCarriedTx is [Queue.DispatchKindTx] with the values of c in the place of those of ctx: ctx serves the
// dispatch only, and nothing of it reaches the job, not even with an Inline driver (Sync).
//
// It fails with [ErrValuesLost], storing nothing, when c is the zero value or when the propagators of q no longer give
// its values the scope they were taken with (a propagator was removed, or its Scope changed): a job of one tenant is
// never queued as a job without one.
func (q *Queue) DispatchKindCarriedTx(ctx context.Context, ex database.Executor, c Carried, kind string, payload any,
	opts ...Option,
) error {
	if !c.captured {
		return errNotCarried
	}

	scope := q.scopeOf(c.meta)
	if c.scope != "" && hashScope(scope) != c.scope {
		return fmt.Errorf("%w: the registered propagators cannot restore the scope of the %s job", ErrValuesLost, kind)
	}

	m, h, err := q.build(kind, payload, opts)
	if err != nil {
		return err
	}

	stamp(m, h, c.meta, scope, opts)

	return q.sendTx(ctx, ex, m, h, detach)
}

// detach returns a context that ends with ctx and holds none of its values, for a job that runs inline.
func detach(ctx context.Context) (context.Context, context.CancelFunc) {
	out, cancel := context.WithCancelCause(context.Background())
	stop := context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })

	return out, func() {
		stop()
		cancel(context.Canceled)
	}
}
