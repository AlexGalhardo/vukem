// Package workflow runs durable, multi-step flows over Vukem's [queue.Queue]
// and [database.DB] (experimental).
//
// A workflow is plain Go code whose completed steps are persisted in SQL.
// When a run sleeps for days, waits for an external resume token, or restarts
// after a worker crash, completed steps return their stored results without
// running again:
//
//	type Onboard struct{ UserID int64 `json:"user_id"` }
//	func (Onboard) Name() string { return "onboard" }
//	func (o Onboard) Handle(run *workflow.Run) error {
//		if err := run.Do("send welcome", o.sendWelcome); err != nil {
//			return err
//		}
//		return run.Sleep("wait", 72*time.Hour)
//	}
//
// Steps execute at least once: if a worker crashes after an external side
// effect and before the step commits, the step runs again on replay. Pass
// [Run.IdempotencyKey] to external APIs so replays remain idempotent.
//
// Replay is checked deterministically: repeating a step name in one run
// ([ErrDuplicateStepName]) or changing the order, name or kind of recorded
// steps ([ErrStepMismatch]) fails the run permanently without corrupting its
// stored history.
//
// Resume tokens from [Wait] are cryptographically random, single-use, stored
// only as SHA-256 hashes and compared in constant time.
//
// A run belongs to the context that started it. The values of the queue's
// propagators ([queue.Queue.Propagate]) are stored on the run, and every step
// runs with them, whoever resumes or recovers it. The propagators marked
// [queue.Propagator].Scope, such as a tenant, also scope [Engine.Inspect],
// [Engine.Cancel] and [Engine.List]; register the same propagators in every
// process that uses the engine.
//
// This package is experimental while its API settles in real applications.
package workflow

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
)

// Workflow is a durable flow whose struct fields are serialized as JSON input.
// Name must remain stable across deploys.
type Workflow interface {
	Name() string
	Handle(run *Run) error
}

// Registration binds a workflow name to its handler; build it with [Define]
// or [Handle].
type Registration struct {
	name string
	run  func(r *Run, input json.RawMessage) error
}

// Name returns the registered workflow name.
func (r Registration) Name() string { return r.name }

// Define registers a [Workflow] type W whose Name() identifies it and whose
// Handle method runs the flow.
func Define[W Workflow]() Registration {
	var zero W

	name := zero.Name()

	return Registration{
		name: name,
		run: func(r *Run, input json.RawMessage) error {
			var wf W
			if err := json.Unmarshal(input, &wf); err != nil {
				return fmt.Errorf("workflow: decode %s input: %w: %w", name, err, queue.ErrPermanent)
			}

			return wf.Handle(r)
		},
	}
}

// Handle registers a workflow named name whose JSON input decodes into In.
// Use Handle when the workflow closes over dependencies such as *database.DB
// or a mailer instead of placing them on the input struct.
func Handle[In any](name string, fn func(run *Run, input In) error) Registration {
	return Registration{
		name: name,
		run: func(r *Run, input json.RawMessage) error {
			var in In
			if err := json.Unmarshal(input, &in); err != nil {
				return fmt.Errorf("workflow: decode %s input: %w: %w", name, err, queue.ErrPermanent)
			}

			return fn(r, in)
		},
	}
}

// Status is the lifecycle state of a workflow run.
type Status string

// Lifecycle states of a workflow run.
const (
	StatusPending   Status = "pending"
	StatusRunning   Status = "running"
	StatusSleeping  Status = "sleeping"
	StatusWaiting   Status = "waiting"
	StatusCompleted Status = "completed"
	StatusFailed    Status = "failed"
	StatusCancelled Status = "cancelled"
)

// Terminal reports whether s is a final state (completed, failed or cancelled).
func (s Status) Terminal() bool {
	return s == StatusCompleted || s == StatusFailed || s == StatusCancelled
}

// StepStatus is the state of one recorded step.
type StepStatus string

// Recorded step states.
const (
	StepCompleted StepStatus = "completed"
	StepSleeping  StepStatus = "sleeping"
	StepWaiting   StepStatus = "waiting"
	StepTimedOut  StepStatus = "timed_out"
)

// StepKind is the kind of a recorded step.
type StepKind string

// Recorded step kinds.
const (
	StepKindDo    StepKind = "do"
	StepKindSleep StepKind = "sleep"
	StepKindWait  StepKind = "wait"
)

// RunSummary describes a workflow run without its full step list.
type RunSummary struct {
	ID          string
	Name        string
	Status      Status
	Attempts    int
	LastError   string
	WakeAt      time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
	CompletedAt time.Time
}

// StepInfo describes one recorded step of a workflow run.
type StepInfo struct {
	Seq         int
	Name        string
	Kind        StepKind
	Status      StepStatus
	Output      json.RawMessage
	WakeAt      time.Time
	CreatedAt   time.Time
	CompletedAt time.Time
}

// RunInfo is the full inspection view returned by [Engine.Inspect].
type RunInfo struct {
	RunSummary

	Input json.RawMessage
	Steps []StepInfo
}

// ListFilter narrows the runs returned by [Engine.List].
type ListFilter struct {
	Name   string
	Status Status
	// Limit bounds the number of rows returned (default 100 when <= 0).
	Limit int
}

// Sentinel errors returned by the workflow engine and replay checks.
var (
	ErrUnknownWorkflow   = errors.New("workflow: unknown workflow name")
	ErrDuplicateWorkflow = errors.New("workflow: workflow name already registered")
	ErrRunNotFound       = errors.New("workflow: run not found")
	ErrRunCancelled      = errors.New("workflow: run cancelled")
	ErrRunTerminal       = errors.New("workflow: run is already finished or cancelled")
	ErrNonDeterministic  = errors.New("workflow: non-deterministic replay")
	ErrDuplicateStepName = fmt.Errorf("%w: duplicate step name", ErrNonDeterministic)
	ErrStepMismatch      = fmt.Errorf("%w: step history mismatch", ErrNonDeterministic)
	ErrInvalidStepName   = errors.New("workflow: step name cannot be empty")
	ErrInvalidToken      = errors.New("workflow: invalid resume token")
	ErrTokenUsed         = fmt.Errorf("%w: token already used", ErrInvalidToken)
	ErrWaitTimeout       = errors.New("workflow: wait timed out")
	ErrLeaseLost         = errors.New("workflow: run lease lost to another worker")
)

// Options configure an [Engine].
type Options struct {
	// QueueName is the queue name used for workflow advance jobs (default "default").
	QueueName string
	// RunsTable, StepsTable and WaitsTable name the SQL tables
	// (defaults "workflow_runs", "workflow_steps", "workflow_waits").
	RunsTable  string
	StepsTable string
	WaitsTable string
	// LeaseTTL is how long a worker owns a run while advancing it (default 5m).
	LeaseTTL time.Duration
	// MaxStepRetries is how many times a failing step is retried before the run
	// moves to StatusFailed (default 3 when 0; negative means no retries).
	MaxStepRetries int
	// RetryBackoff returns the delay before retry attempt n (1-based).
	// Default: queue.Exponential(time.Second).
	RetryBackoff func(attempt int) time.Duration
	// Now returns the current time (default time.Now).
	Now func() time.Time
	// Logger logs workflow lifecycle events (default slog.Default()).
	Logger *slog.Logger
}

const (
	advanceJobKind  = "vukem.workflow.advance"
	defaultLeaseTTL = 5 * time.Minute
	defaultRetries  = 3
)

type advancePayload struct {
	RunID string `json:"run_id"`
}

// Engine schedules, advances, inspects and recovers durable workflow runs.
type Engine struct {
	db         *database.DB
	queue      *queue.Queue
	queueName  string
	runsTable  string
	stepsTable string
	waitsTable string
	leaseTTL   time.Duration
	maxRetries int
	backoff    func(int) time.Duration
	log        *slog.Logger

	now atomic.Pointer[func() time.Time]

	mu        sync.RWMutex
	workflows map[string]func(r *Run, input json.RawMessage) error

	activeMu sync.Mutex
	active   map[string]context.CancelCauseFunc
}

// New returns a workflow Engine on db and q and registers its internal advance
// job handler on q. Call [Engine.CreateTables] (or run [Migrations]) before
// starting runs.
func New(db *database.DB, q *queue.Queue, o Options) (*Engine, error) {
	if db == nil {
		return nil, errors.New("workflow: database is required")
	}

	if q == nil {
		return nil, errors.New("workflow: queue is required")
	}

	runs, steps, waits := tableNames(o)
	if err := checkTables(runs, steps, waits); err != nil {
		return nil, err
	}

	leaseTTL := o.LeaseTTL
	if leaseTTL <= 0 {
		leaseTTL = defaultLeaseTTL
	}

	maxRetries := defaultRetries
	if o.MaxStepRetries != 0 {
		maxRetries = max(o.MaxStepRetries, 0)
	}

	backoff := o.RetryBackoff
	if backoff == nil {
		backoff = queue.Exponential(time.Second)
	}

	nowFn := o.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	log := o.Logger
	if log == nil {
		log = slog.Default()
	}

	e := &Engine{
		db:         db,
		queue:      q,
		queueName:  cmp.Or(o.QueueName, "default"),
		runsTable:  runs,
		stepsTable: steps,
		waitsTable: waits,
		leaseTTL:   leaseTTL,
		maxRetries: maxRetries,
		backoff:    backoff,
		log:        log,
		workflows:  map[string]func(*Run, json.RawMessage) error{},
		active:     map[string]context.CancelCauseFunc{},
	}
	e.now.Store(&nowFn)

	if err := q.Register(queue.HandleKind(advanceJobKind, e.handleAdvance,
		queue.OnQueue(e.queueName),
		queue.Retries(0),
		queue.Timeout(leaseTTL),
	)); err != nil {
		return nil, fmt.Errorf("workflow: register queue job: %w", err)
	}

	return e, nil
}

// SetClock replaces Options.Now.
func (e *Engine) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}

	e.now.Store(&now)
}

func (e *Engine) clock() time.Time { return (*e.now.Load())().UTC() }

// Register adds workflow definitions to the engine. Each name may be
// registered once.
func (e *Engine) Register(regs ...Registration) error {
	e.mu.Lock()
	defer e.mu.Unlock()

	for _, reg := range regs {
		if reg.name == "" {
			return errors.New("workflow: workflow name is empty")
		}

		if reg.run == nil {
			return fmt.Errorf("workflow: %q has a nil handler", reg.name)
		}

		if _, dup := e.workflows[reg.name]; dup {
			return fmt.Errorf("%w: %q", ErrDuplicateWorkflow, reg.name)
		}

		e.workflows[reg.name] = reg.run
	}

	return nil
}

func (e *Engine) handler(name string) (func(*Run, json.RawMessage) error, bool) {
	e.mu.RLock()
	fn, ok := e.workflows[name]
	e.mu.RUnlock()

	return fn, ok
}

// Start creates a durable run for wf and enqueues its first advance job.
func (e *Engine) Start(ctx context.Context, wf Workflow) (string, error) {
	if wf == nil {
		return "", errors.New("workflow: workflow is nil")
	}

	return e.StartNamed(ctx, wf.Name(), wf)
}

// StartTx creates a durable run for wf inside the transaction of ex.
func (e *Engine) StartTx(ctx context.Context, ex database.Executor, wf Workflow) (string, error) {
	if wf == nil {
		return "", errors.New("workflow: workflow is nil")
	}

	return e.StartNamedTx(ctx, ex, wf.Name(), wf)
}

// StartNamed creates a durable run for a workflow registered with [Handle].
func (e *Engine) StartNamed(ctx context.Context, name string, input any) (string, error) {
	var id string

	err := e.db.Tx(ctx, func(tx *database.Tx) error {
		var err error

		id, err = e.StartNamedTx(ctx, tx, name, input)

		return err
	})
	if err != nil {
		return "", err
	}

	return id, nil
}

// StartNamedTx creates a durable run for name inside the transaction of ex.
func (e *Engine) StartNamedTx(ctx context.Context, ex database.Executor, name string, input any) (string, error) {
	if _, ok := e.handler(name); !ok {
		return "", fmt.Errorf("%w: %q", ErrUnknownWorkflow, name)
	}

	raw, err := json.Marshal(input)
	if err != nil {
		return "", fmt.Errorf("workflow: encode %s input: %w", name, err)
	}

	id := newRandomHex(16)
	nowMS := e.clock().UnixMilli()

	carried, err := e.queue.Carry(ctx)
	if err != nil {
		return "", fmt.Errorf("workflow: read the values of %s: %w", name, err)
	}

	stored, err := carried.Encode()
	if err != nil {
		return "", fmt.Errorf("workflow: store the values of %s: %w", name, err)
	}

	stmt := e.q(ex.Dialect(), `INSERT INTO {r} (
		id, name, input, status, attempts, last_error, lease_owner, lease_until,
		wake_at, created_at, updated_at, completed_at, scope, carried
	) VALUES (?, ?, ?, ?, 0, '', '', 0, 0, ?, ?, 0, ?, ?)`)

	if _, err := ex.ExecContext(ctx, stmt, id, name, string(raw), string(StatusPending), nowMS, nowMS,
		carried.Scope(), stored); err != nil {
		return "", fmt.Errorf("workflow: create run: %w", err)
	}

	if err := e.dispatch(ctx, ex, carried, id); err != nil {
		return "", fmt.Errorf("workflow: enqueue run: %w", err)
	}

	return id, nil
}

// Cancel marks run id cancelled, invalidates any open resume tokens and stops
// further advancement. Calling Cancel on an already terminal run is a no-op.
//
// The scope of ctx must be that of the run ([ErrRunNotFound] otherwise), so one
// tenant cannot cancel the runs of another; see [Engine.CancelUnscoped].
func (e *Engine) Cancel(ctx context.Context, id string) error {
	scope, err := e.callerScope(ctx)
	if err != nil {
		return err
	}

	return e.cancel(ctx, id, &scope)
}

// CancelUnscoped is [Engine.Cancel] for a run of any scope, for
// administration. Never give its id from the request of a tenant.
func (e *Engine) CancelUnscoped(ctx context.Context, id string) error {
	return e.cancel(ctx, id, nil)
}

// cancel cancels run id, within scope when it is not nil.
func (e *Engine) cancel(ctx context.Context, id string, scope *string) error {
	nowMS := e.clock().UnixMilli()

	err := e.db.Tx(ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		where, args := inScope(id, scope)

		var status string

		err := tx.QueryRowContext(ctx, e.q(dl, `SELECT status FROM {r}`+where+rowLock(dl)), args...).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRunNotFound
		}

		if err != nil {
			return err
		}

		if Status(status).Terminal() {
			return nil
		}

		if _, err := tx.ExecContext(ctx, e.q(dl,
			`UPDATE {r} SET status = ?, lease_owner = '', lease_until = 0, wake_at = 0,
				completed_at = ?, updated_at = ? WHERE id = ?`),
			string(StatusCancelled), nowMS, nowMS, id); err != nil {
			return err
		}

		// Invalidate every open resume token for this run so it cannot be used later.
		_, err = tx.ExecContext(ctx, e.q(dl,
			`UPDATE {w} SET consumed_at = ? WHERE run_id = ? AND consumed_at = 0`), nowMS, id)

		return err
	})
	if err != nil {
		return err
	}

	e.cancelActive(id)

	return nil
}

// Inspect returns the current state and recorded step history of run id.
//
// The scope of ctx must be that of the run ([ErrRunNotFound] otherwise), so one
// tenant cannot read the runs of another; see [Engine.InspectUnscoped].
func (e *Engine) Inspect(ctx context.Context, id string) (RunInfo, error) {
	scope, err := e.callerScope(ctx)
	if err != nil {
		return RunInfo{}, err
	}

	return e.inspect(ctx, id, &scope)
}

// InspectUnscoped is [Engine.Inspect] for a run of any scope, for
// administration. Never give its result to a tenant.
func (e *Engine) InspectUnscoped(ctx context.Context, id string) (RunInfo, error) {
	return e.inspect(ctx, id, nil)
}

// inspect reads run id, within scope when it is not nil.
func (e *Engine) inspect(ctx context.Context, id string, scope *string) (RunInfo, error) {
	dl := e.db.Dialect()

	var (
		info                             RunInfo
		status, inputStr                 string
		wakeMS, createdMS, updatedMS, cm int64
	)

	where, args := inScope(id, scope)

	err := e.db.QueryRowWriteContext(ctx, e.q(dl,
		`SELECT id, name, input, status, attempts, last_error, wake_at, created_at, updated_at, completed_at
		FROM {r}`+where), args...).Scan(
		&info.ID, &info.Name, &inputStr, &status, &info.Attempts, &info.LastError,
		&wakeMS, &createdMS, &updatedMS, &cm,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return RunInfo{}, ErrRunNotFound
	}

	if err != nil {
		return RunInfo{}, err
	}

	info.Status = Status(status)
	info.Input = json.RawMessage(inputStr)
	info.WakeAt = fromMS(wakeMS)
	info.CreatedAt = fromMS(createdMS)
	info.UpdatedAt = fromMS(updatedMS)
	info.CompletedAt = fromMS(cm)

	rows, err := e.db.QueryWriteContext(ctx, e.q(dl,
		`SELECT seq, name, kind, status, output, wake_at, created_at, completed_at
		FROM {s} WHERE run_id = ? ORDER BY seq ASC`), id)
	if err != nil {
		return RunInfo{}, err
	}
	defer rows.Close()

	for rows.Next() {
		var (
			step                  StepInfo
			kind, st, outStr      string
			swake, screated, scom int64
		)

		if err := rows.Scan(&step.Seq, &step.Name, &kind, &st, &outStr, &swake, &screated, &scom); err != nil {
			return RunInfo{}, err
		}

		step.Kind = StepKind(kind)
		step.Status = StepStatus(st)
		if outStr != "" {
			step.Output = json.RawMessage(outStr)
		}

		step.WakeAt = fromMS(swake)
		step.CreatedAt = fromMS(screated)
		step.CompletedAt = fromMS(scom)

		info.Steps = append(info.Steps, step)
	}

	if err := rows.Err(); err != nil {
		return RunInfo{}, err
	}

	return info, nil
}

// List returns the runs of the scope of ctx matching filter, newest first: a
// context without a scope lists the runs started without one. See
// [Engine.ListUnscoped].
func (e *Engine) List(ctx context.Context, filter ListFilter) ([]RunSummary, error) {
	scope, err := e.callerScope(ctx)
	if err != nil {
		return nil, err
	}

	return e.list(ctx, filter, &scope)
}

// ListUnscoped is [Engine.List] over the runs of every scope, for
// administration. Never give its result to a tenant.
func (e *Engine) ListUnscoped(ctx context.Context, filter ListFilter) ([]RunSummary, error) {
	return e.list(ctx, filter, nil)
}

// list reads the runs matching filter, within scope when it is not nil.
func (e *Engine) list(ctx context.Context, filter ListFilter, scope *string) ([]RunSummary, error) {
	dl := e.db.Dialect()

	limit := filter.Limit
	if limit <= 0 {
		limit = 100
	}

	var (
		conds []string
		args  []any
	)

	if scope != nil {
		conds = append(conds, "scope = ?")
		args = append(args, *scope)
	}

	if filter.Name != "" {
		conds = append(conds, "name = ?")
		args = append(args, filter.Name)
	}

	if filter.Status != "" {
		conds = append(conds, "status = ?")
		args = append(args, string(filter.Status))
	}

	where := ""
	if len(conds) > 0 {
		where = " WHERE " + joinAnd(conds)
	}

	args = append(args, limit)

	rows, err := e.db.QueryWriteContext(ctx, e.q(dl,
		`SELECT id, name, status, attempts, last_error, wake_at, created_at, updated_at, completed_at
		FROM {r}`+where+` ORDER BY created_at DESC, id ASC LIMIT ?`), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []RunSummary

	for rows.Next() {
		var (
			s                                RunSummary
			status                           string
			wakeMS, createdMS, updatedMS, cm int64
		)

		if err := rows.Scan(&s.ID, &s.Name, &status, &s.Attempts, &s.LastError,
			&wakeMS, &createdMS, &updatedMS, &cm); err != nil {
			return nil, err
		}

		s.Status = Status(status)
		s.WakeAt = fromMS(wakeMS)
		s.CreatedAt = fromMS(createdMS)
		s.UpdatedAt = fromMS(updatedMS)
		s.CompletedAt = fromMS(cm)

		out = append(out, s)
	}

	return out, rows.Err()
}

// RecoverStalled finds runs whose lease expired while running, whose sleep
// wake time has passed, or whose wait timeout has elapsed, resets them to
// pending and enqueues an advance job for each one. Call it from a periodic
// scheduled task or tick.
//
// It covers the runs of every scope. Each job takes the values stored on its
// run, never those of ctx. A run whose values are unreadable fails; a run this
// process cannot restore the scope of (a propagator is not registered) is left
// as it is. Both are reported in the error, which wraps
// [queue.ErrValuesLost], and do not stop the recovery of the others.
func (e *Engine) RecoverStalled(ctx context.Context) (int, error) {
	nowMS := e.clock().UnixMilli()
	recovered := 0

	var refused []error

	err := e.db.Tx(ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		lock := rowLock(dl)

		rows, err := tx.QueryContext(ctx, e.q(dl,
			`SELECT id, scope, carried FROM {r} WHERE
				(status = ? AND lease_until > 0 AND lease_until <= ?)
				OR (status = ? AND wake_at > 0 AND wake_at <= ?)
				OR (status = ? AND wake_at > 0 AND wake_at <= ?)
			ORDER BY updated_at ASC LIMIT 100`+lock),
			string(StatusRunning), nowMS,
			string(StatusSleeping), nowMS,
			string(StatusWaiting), nowMS,
		)
		if err != nil {
			return err
		}

		type stalled struct{ id, scope, stored string }

		var runs []stalled

		for rows.Next() {
			var s stalled
			if err := rows.Scan(&s.id, &s.scope, &s.stored); err != nil {
				_ = rows.Close()
				return err
			}

			runs = append(runs, s)
		}

		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}

		if err := rows.Close(); err != nil {
			return err
		}

		recovered, refused = 0, nil

		for _, s := range runs {
			carried, err := restore(s.scope, s.stored)
			if err != nil {
				refused = append(refused, fmt.Errorf("workflow: run %s failed: %w", s.id, err))

				if err := e.failUnreadableTx(ctx, tx, s.id, err); err != nil {
					return err
				}

				continue
			}

			err = e.dispatch(ctx, tx, carried, s.id)
			if errors.Is(err, queue.ErrValuesLost) {
				refused = append(refused, fmt.Errorf("workflow: run %s not recovered: %w", s.id, err))

				// To the back of the line, so it does not hold up the others.
				if _, err := tx.ExecContext(ctx, e.q(dl, `UPDATE {r} SET updated_at = ? WHERE id = ?`),
					nowMS, s.id); err != nil {
					return err
				}

				continue
			}

			if err != nil {
				return err
			}

			if _, err := tx.ExecContext(ctx, e.q(dl,
				`UPDATE {r} SET status = ?, lease_owner = '', lease_until = 0, updated_at = ? WHERE id = ?`),
				string(StatusPending), nowMS, s.id); err != nil {
				return err
			}

			recovered++
		}

		return nil
	})
	if err != nil {
		return 0, err
	}

	return recovered, errors.Join(refused...)
}

// PruneUnscoped deletes terminal runs (completed, failed or cancelled) of
// every scope whose completion time is before cutoff, along with their recorded
// steps and waits. Active runs are never pruned. A zero cutoff prunes nothing.
// It is maintenance: call it from a scheduled task, never for a tenant.
func (e *Engine) PruneUnscoped(ctx context.Context, before time.Time) (int64, error) {
	if before.IsZero() {
		return 0, nil
	}

	cut := before.UnixMilli()

	var deleted int64

	err := e.db.Tx(ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()

		rows, err := tx.QueryContext(ctx, e.q(dl,
			`SELECT id FROM {r} WHERE status IN (?, ?, ?) AND completed_at > 0 AND completed_at < ?`),
			string(StatusCompleted), string(StatusFailed), string(StatusCancelled), cut)
		if err != nil {
			return err
		}

		var ids []string

		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				_ = rows.Close()
				return err
			}

			ids = append(ids, id)
		}

		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}

		if err := rows.Close(); err != nil {
			return err
		}

		for _, id := range ids {
			if _, err := tx.ExecContext(ctx, e.q(dl, `DELETE FROM {w} WHERE run_id = ?`), id); err != nil {
				return err
			}

			if _, err := tx.ExecContext(ctx, e.q(dl, `DELETE FROM {s} WHERE run_id = ?`), id); err != nil {
				return err
			}

			res, err := tx.ExecContext(ctx, e.q(dl, `DELETE FROM {r} WHERE id = ?`), id)
			if err != nil {
				return err
			}

			if n, rerr := res.RowsAffected(); rerr == nil {
				deleted += n
			}
		}

		return nil
	})

	return deleted, err
}

// dispatch queues the advance job of run id with the values stored on it, never
// with those of ctx.
func (e *Engine) dispatch(ctx context.Context, ex database.Executor, c queue.Carried, id string,
	opts ...queue.Option,
) error {
	return e.queue.DispatchKindCarriedTx(ctx, ex, c, advanceJobKind, advancePayload{RunID: id},
		append([]queue.Option{queue.OnQueue(e.queueName)}, opts...)...)
}

// restore reads the values stored on a run of scope. It fails with
// [queue.ErrValuesLost] when they are missing, unreadable or of another scope.
func restore(scope, stored string) (queue.Carried, error) {
	c, err := queue.DecodeCarried(stored)
	if err != nil {
		return queue.Carried{}, err
	}

	if c.Scope() != scope {
		return queue.Carried{}, fmt.Errorf("%w: the run and its stored values have different scopes",
			queue.ErrValuesLost)
	}

	return c, nil
}

// callerScope is the scope of ctx, as the queue's propagators read it.
func (e *Engine) callerScope(ctx context.Context) (string, error) {
	c, err := e.queue.Carry(ctx)
	if err != nil {
		return "", fmt.Errorf("workflow: read the scope of the caller: %w", err)
	}

	return c.Scope(), nil
}

// inScope is the WHERE clause of run id, within scope when it is not nil.
func inScope(id string, scope *string) (string, []any) {
	if scope == nil {
		return " WHERE id = ?", []any{id}
	}

	return " WHERE id = ? AND scope = ?", []any{id, *scope}
}

// failUnreadableTx fails a run that can never advance: its values are lost.
func (e *Engine) failUnreadableTx(ctx context.Context, tx *database.Tx, id string, cause error) error {
	dl := tx.Dialect()
	nowMS := e.clock().UnixMilli()

	e.log.ErrorContext(ctx, "workflow run failed", "run_id", id, "err", cause)

	res, err := tx.ExecContext(ctx, e.q(dl,
		`UPDATE {r} SET status = ?, last_error = ?, lease_owner = '', lease_until = 0, wake_at = 0,
			completed_at = ?, updated_at = ? WHERE id = ? AND status NOT IN (?, ?, ?)`),
		string(StatusFailed), cause.Error(), nowMS, nowMS, id,
		string(StatusCompleted), string(StatusFailed), string(StatusCancelled))
	if err != nil {
		return err
	}

	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}

	_, err = tx.ExecContext(ctx, e.q(dl,
		`UPDATE {w} SET consumed_at = ? WHERE run_id = ? AND consumed_at = 0`), nowMS, id)

	return err
}

func rowLock(dl database.Dialect) string {
	if fam := database.MustCapabilities(dl).Family; fam == "postgres" || fam == "mysql" {
		return " FOR UPDATE"
	}

	return ""
}

func fromMS(v int64) time.Time {
	if v <= 0 {
		return time.Time{}
	}

	return time.UnixMilli(v).UTC()
}

func joinAnd(parts []string) string {
	out := parts[0]
	for _, p := range parts[1:] {
		out += " AND " + p
	}

	return out
}
