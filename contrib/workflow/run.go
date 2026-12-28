package workflow

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"time"

	"github.com/AlexGalhardo/vukem/database"
	"github.com/AlexGalhardo/vukem/queue"
)

// errYield is returned internally by Sleep and Wait when the workflow parks
// and releases the worker. Callers must propagate errors from Sleep and Wait.
var errYield = errors.New("workflow: yield")

// errLeaseBusy signals that another worker holds a live lease on the run.
var errLeaseBusy = errors.New("workflow: run lease held by another worker")

type recordedStep struct {
	seq      int
	name     string
	kind     StepKind
	status   StepStatus
	output   json.RawMessage
	waitID   string
	wakeAtMS int64
}

// Run is the durable execution handle passed to a workflow handler.
type Run struct {
	engine     *Engine
	ctx        context.Context
	id         string
	name       string
	leaseOwner string
	// carried are the values stored on the run, for the jobs it queues.
	carried    queue.Carried
	history    []recordedStep
	cursor     int
	seenNames  map[string]struct{}
	progressed bool
}

// ID returns the unique identifier of this workflow run.
func (r *Run) ID() string { return r.id }

// Name returns the registered workflow name.
func (r *Run) Name() string { return r.name }

// Context returns the context of the current advance attempt.
func (r *Run) Context() context.Context { return r.ctx }

// Now returns the engine clock time.
func (r *Run) Now() time.Time { return r.engine.clock() }

// IdempotencyKey returns a deterministic key scoped to this run and stepName
// for passing to external APIs (since a step executes at least once if a crash
// occurs between a side effect and commit).
func (r *Run) IdempotencyKey(stepName string) string {
	return "wf:" + r.id + ":" + stepName
}

// checkNext enforces determinism rules before executing or replaying a step:
// step names must be non-empty and unique within the run, and replayed steps
// must match the recorded name and kind at the current sequence position.
func (r *Run) checkNext(name string, kind StepKind) (recorded *recordedStep, seq int, err error) {
	if name == "" {
		return nil, 0, ErrInvalidStepName
	}

	if _, dup := r.seenNames[name]; dup {
		return nil, 0, fmt.Errorf("%w: %q", ErrDuplicateStepName, name)
	}

	r.seenNames[name] = struct{}{}

	seq = r.cursor
	if seq < len(r.history) {
		rec := &r.history[seq]
		if rec.name != name || rec.kind != kind {
			return nil, seq, fmt.Errorf("%w: step %d recorded %s %q, got %s %q",
				ErrStepMismatch, seq, rec.kind, rec.name, kind, name)
		}

		return rec, seq, nil
	}

	return nil, seq, nil
}

// Do runs a named side-effecting step with no return value. Once committed,
// fn is not called again on replay.
func (r *Run) Do(name string, fn func(ctx context.Context) error) error {
	_, err := Step(r, name, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, fn(ctx)
	})

	return err
}

// Step runs a named step returning a JSON-serializable value T. On replay, the
// stored value is decoded and returned without calling fn again.
func Step[T any](r *Run, name string, fn func(ctx context.Context) (T, error)) (T, error) {
	var zero T

	if fn == nil {
		return zero, fmt.Errorf("workflow: step %q has a nil function: %w", name, queue.ErrPermanent)
	}

	rec, seq, err := r.checkNext(name, StepKindDo)
	if err != nil {
		return zero, err
	}

	if rec != nil && rec.status == StepCompleted {
		r.cursor++

		if len(rec.output) == 0 {
			return zero, nil
		}

		var out T
		if err := json.Unmarshal(rec.output, &out); err != nil {
			return zero, fmt.Errorf("workflow: decode step %q output: %w: %w", name, err, queue.ErrPermanent)
		}

		return out, nil
	}

	val, err := fn(r.ctx)
	if err != nil {
		return zero, err
	}

	encoded, err := json.Marshal(val)
	if err != nil {
		return zero, fmt.Errorf("workflow: encode step %q output: %w: %w", name, err, queue.ErrPermanent)
	}

	if err := r.commitCompletedStep(seq, name, StepKindDo, encoded); err != nil {
		return zero, err
	}

	r.history = append(r.history, recordedStep{
		seq:    seq,
		name:   name,
		kind:   StepKindDo,
		status: StepCompleted,
		output: encoded,
	})
	r.cursor++
	r.progressed = true

	return val, nil
}

func (r *Run) commitCompletedStep(seq int, name string, kind StepKind, output []byte) error {
	nowMS := r.engine.clock().UnixMilli()

	return r.engine.db.Tx(r.ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()

		if err := r.engine.verifyLeaseTx(r.ctx, tx, r.id, r.leaseOwner); err != nil {
			return err
		}

		// Reset attempts once a new step commits progress.
		if _, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`UPDATE {r} SET attempts = 0, last_error = '', updated_at = ? WHERE id = ? AND lease_owner = ?`),
			nowMS, r.id, r.leaseOwner); err != nil {
			return err
		}

		_, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`INSERT INTO {s} (run_id, seq, name, kind, status, output, wait_id, wake_at, created_at, completed_at)
			VALUES (?, ?, ?, ?, ?, ?, '', 0, ?, ?)`),
			r.id, seq, name, string(kind), string(StepCompleted), string(output), nowMS, nowMS)

		return err
	})
}

// Sleep durably pauses the workflow for d without holding a worker. Once the
// wake time passes, replay continues past Sleep.
func (r *Run) Sleep(name string, d time.Duration) error {
	rec, seq, err := r.checkNext(name, StepKindSleep)
	if err != nil {
		return err
	}

	now := r.engine.clock()
	nowMS := now.UnixMilli()

	if rec != nil {
		if rec.status == StepCompleted {
			r.cursor++
			return nil
		}

		if rec.wakeAtMS > nowMS {
			// Spurious early wake: stay sleeping.
			if err := r.parkSleeping(rec.wakeAtMS); err != nil {
				return err
			}

			return errYield
		}

		// Sleep elapsed: mark step completed and continue.
		if err := r.engine.db.Tx(r.ctx, func(tx *database.Tx) error {
			dl := tx.Dialect()
			if err := r.engine.verifyLeaseTx(r.ctx, tx, r.id, r.leaseOwner); err != nil {
				return err
			}

			_, err := tx.ExecContext(r.ctx, r.engine.q(dl,
				`UPDATE {s} SET status = ?, completed_at = ? WHERE run_id = ? AND seq = ?`),
				string(StepCompleted), nowMS, r.id, seq)

			return err
		}); err != nil {
			return err
		}

		rec.status = StepCompleted
		r.cursor++
		r.progressed = true

		return nil
	}

	if d <= 0 {
		if err := r.commitCompletedStep(seq, name, StepKindSleep, nil); err != nil {
			return err
		}

		r.history = append(r.history, recordedStep{
			seq:    seq,
			name:   name,
			kind:   StepKindSleep,
			status: StepCompleted,
		})
		r.cursor++
		r.progressed = true

		return nil
	}

	wakeAt := now.Add(d)
	wakeMS := wakeAt.UnixMilli()

	if err := r.engine.db.Tx(r.ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		if err := r.engine.verifyLeaseTx(r.ctx, tx, r.id, r.leaseOwner); err != nil {
			return err
		}

		if _, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`INSERT INTO {s} (run_id, seq, name, kind, status, output, wait_id, wake_at, created_at, completed_at)
			VALUES (?, ?, ?, ?, ?, '', '', ?, ?, 0)`),
			r.id, seq, name, string(StepKindSleep), string(StepSleeping), wakeMS, nowMS); err != nil {
			return err
		}

		if _, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`UPDATE {r} SET status = ?, attempts = 0, last_error = '', lease_owner = '', lease_until = 0,
				wake_at = ?, updated_at = ? WHERE id = ? AND lease_owner = ?`),
			string(StatusSleeping), wakeMS, nowMS, r.id, r.leaseOwner); err != nil {
			return err
		}

		return r.engine.dispatch(r.ctx, tx, r.carried, r.id, queue.Delay(d))
	}); err != nil {
		return err
	}

	return errYield
}

func (r *Run) parkSleeping(wakeMS int64) error {
	nowMS := r.engine.clock().UnixMilli()

	return r.engine.db.Tx(r.ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		if err := r.engine.verifyLeaseTx(r.ctx, tx, r.id, r.leaseOwner); err != nil {
			return err
		}

		_, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`UPDATE {r} SET status = ?, lease_owner = '', lease_until = 0, wake_at = ?, updated_at = ?
			WHERE id = ? AND lease_owner = ?`),
			string(StatusSleeping), wakeMS, nowMS, r.id, r.leaseOwner)

		return err
	})
}

// WaitOptions configure [Wait].
type WaitOptions struct {
	// Timeout bounds how long the workflow waits for [Resume]. Zero waits
	// indefinitely. When Timeout elapses, Wait returns [ErrWaitTimeout].
	Timeout time.Duration
	// OnToken receives the freshly generated single-use resume token so the
	// workflow can deliver it (email, webhook, notification). It is not called
	// on replay once the wait completes. Never log or store the raw token in
	// plaintext. If OnToken returns an error before the token is consumed, the
	// wait is rolled back and retried.
	OnToken func(ctx context.Context, token string) error
}

// Wait pauses the workflow until [Resume] is called with the generated
// single-use token, or until opts.Timeout elapses (returning [ErrWaitTimeout]).
// On replay after Resume, Wait returns the stored payload without calling
// opts.OnToken again.
func Wait[T any](r *Run, name string, opts WaitOptions) (T, error) {
	var zero T

	if opts.OnToken == nil {
		return zero, fmt.Errorf("workflow: wait %q needs WaitOptions.OnToken: %w", name, queue.ErrPermanent)
	}

	rec, seq, err := r.checkNext(name, StepKindWait)
	if err != nil {
		return zero, err
	}

	now := r.engine.clock()
	nowMS := now.UnixMilli()

	if rec != nil {
		switch rec.status {
		case StepCompleted:
			r.cursor++

			if len(rec.output) == 0 {
				return zero, nil
			}

			var out T
			if err := json.Unmarshal(rec.output, &out); err != nil {
				return zero, fmt.Errorf("workflow: decode wait %q payload: %w: %w", name, err, queue.ErrPermanent)
			}

			return out, nil
		case StepTimedOut:
			r.cursor++
			return zero, ErrWaitTimeout
		case StepWaiting:
			if rec.wakeAtMS > 0 && nowMS >= rec.wakeAtMS {
				if err := r.timeoutWait(seq, rec.waitID, nowMS); err != nil {
					return zero, err
				}

				rec.status = StepTimedOut
				r.cursor++
				r.progressed = true

				return zero, ErrWaitTimeout
			}

			// Still waiting for Resume; park without modifying the wait.
			if err := r.parkWaiting(rec.wakeAtMS); err != nil {
				return zero, err
			}

			return zero, errYield
		}
	}

	waitID := newRandomHex(16)
	secret := newRandomToken(32)
	rawToken := waitID + "." + secret
	tokenHash := sha256Hex(secret)

	var expiresMS int64
	if opts.Timeout > 0 {
		expiresMS = now.Add(opts.Timeout).UnixMilli()
	}

	// Persist the wait row and transition the run to waiting before calling
	// OnToken so a fast or synchronous Resume inside OnToken succeeds immediately.
	if err := r.engine.db.Tx(r.ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		if err := r.engine.verifyLeaseTx(r.ctx, tx, r.id, r.leaseOwner); err != nil {
			return err
		}

		if _, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`INSERT INTO {s} (run_id, seq, name, kind, status, output, wait_id, wake_at, created_at, completed_at)
			VALUES (?, ?, ?, ?, ?, '', ?, ?, ?, 0)`),
			r.id, seq, name, string(StepKindWait), string(StepWaiting), waitID, expiresMS, nowMS); err != nil {
			return err
		}

		if _, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`INSERT INTO {w} (id, run_id, step_seq, token_hash, expires_at, consumed_at, created_at)
			VALUES (?, ?, ?, ?, ?, 0, ?)`),
			waitID, r.id, seq, tokenHash, expiresMS, nowMS); err != nil {
			return err
		}

		if _, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`UPDATE {r} SET status = ?, attempts = 0, last_error = '', lease_owner = '', lease_until = 0,
				wake_at = ?, updated_at = ? WHERE id = ? AND lease_owner = ?`),
			string(StatusWaiting), expiresMS, nowMS, r.id, r.leaseOwner); err != nil {
			return err
		}

		if opts.Timeout > 0 {
			if err := r.engine.dispatch(r.ctx, tx, r.carried, r.id, queue.Delay(opts.Timeout)); err != nil {
				return err
			}
		}

		return nil
	}); err != nil {
		return zero, err
	}

	if err := callOnToken(r.ctx, opts.OnToken, rawToken); err != nil {
		// Roll back the unconsumed wait so the workflow can retry delivery.
		consumed, rbErr := r.rollbackUnconsumedWait(seq, waitID)
		if rbErr != nil {
			return zero, rbErr
		}

		if consumed {
			// Someone already resumed with the token; yield cleanly.
			return zero, errYield
		}

		// Strip the raw token if OnToken accidentally echoed it in its error.
		return zero, sanitizeTokenError(err, rawToken, secret)
	}

	return zero, errYield
}

func callOnToken(ctx context.Context, fn func(context.Context, string) error, rawToken string) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("workflow: OnToken panicked: %v", p)
		}
	}()

	return fn(ctx, rawToken)
}

func (r *Run) timeoutWait(seq int, waitID string, nowMS int64) error {
	return r.engine.db.Tx(r.ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		if err := r.engine.verifyLeaseTx(r.ctx, tx, r.id, r.leaseOwner); err != nil {
			return err
		}

		if waitID != "" {
			if _, err := tx.ExecContext(r.ctx, r.engine.q(dl,
				`UPDATE {w} SET consumed_at = ? WHERE id = ? AND consumed_at = 0`),
				nowMS, waitID); err != nil {
				return err
			}
		}

		_, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`UPDATE {s} SET status = ?, completed_at = ? WHERE run_id = ? AND seq = ?`),
			string(StepTimedOut), nowMS, r.id, seq)

		return err
	})
}

func (r *Run) parkWaiting(wakeMS int64) error {
	nowMS := r.engine.clock().UnixMilli()

	return r.engine.db.Tx(r.ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		if err := r.engine.verifyLeaseTx(r.ctx, tx, r.id, r.leaseOwner); err != nil {
			return err
		}

		_, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`UPDATE {r} SET status = ?, lease_owner = '', lease_until = 0, wake_at = ?, updated_at = ?
			WHERE id = ? AND lease_owner = ?`),
			string(StatusWaiting), wakeMS, nowMS, r.id, r.leaseOwner)

		return err
	})
}

func (r *Run) rollbackUnconsumedWait(seq int, waitID string) (alreadyConsumed bool, err error) {
	nowMS := r.engine.clock().UnixMilli()
	leaseUntil := r.engine.clock().Add(r.engine.leaseTTL).UnixMilli()

	err = r.engine.db.Tx(r.ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		lock := rowLock(dl)

		var consumedAt int64

		qerr := tx.QueryRowContext(r.ctx, r.engine.q(dl,
			`SELECT consumed_at FROM {w} WHERE id = ?`+lock), waitID).Scan(&consumedAt)
		if errors.Is(qerr, sql.ErrNoRows) || consumedAt > 0 {
			alreadyConsumed = true
			return nil
		}

		if qerr != nil {
			return qerr
		}

		if _, err := tx.ExecContext(r.ctx, r.engine.q(dl, `DELETE FROM {w} WHERE id = ?`), waitID); err != nil {
			return err
		}

		if _, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`DELETE FROM {s} WHERE run_id = ? AND seq = ?`), r.id, seq); err != nil {
			return err
		}

		// Re-acquire our lease so handleAdvance can record the retry cleanly.
		_, err := tx.ExecContext(r.ctx, r.engine.q(dl,
			`UPDATE {r} SET status = ?, lease_owner = ?, lease_until = ?, wake_at = 0, updated_at = ?
			WHERE id = ? AND status = ?`),
			string(StatusRunning), r.leaseOwner, leaseUntil, nowMS, r.id, string(StatusWaiting))

		return err
	})

	return alreadyConsumed, err
}

// Resume delivers payload to the pending wait identified by token, consuming
// the token atomically and re-enqueuing the workflow run.
//
// Tokens are single-use, stored as SHA-256 hashes and verified in constant
// time. Invalid, already-used, expired or cancelled-run tokens fail closed
// without echoing the token value.
//
// The token is what authorizes, so a ctx without a scope resumes any run: the
// handler of an e-mail link or a webhook. A ctx with a scope, such as the
// request of a signed-in tenant, is refused with [ErrInvalidToken] on the run of
// another scope, and the token stays usable. Either way the run goes on with the
// values stored on it, never with those of ctx.
func Resume[T any](ctx context.Context, e *Engine, token string, payload T) error {
	if e == nil {
		return errors.New("workflow: engine is required")
	}

	waitID, secret, ok := strings.Cut(token, ".")
	if !ok || waitID == "" || secret == "" || strings.Contains(secret, ".") {
		return ErrInvalidToken
	}

	encoded, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("workflow: encode resume payload: %w", err)
	}

	wantHash := sha256Hex(secret)
	nowMS := e.clock().UnixMilli()

	caller, err := e.callerScope(ctx)
	if err != nil {
		return err
	}

	return e.db.Tx(ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		lock := rowLock(dl)

		var (
			runID      string
			stepSeq    int
			storedHash string
			expiresAt  int64
			consumedAt int64
		)

		err := tx.QueryRowContext(ctx, e.q(dl,
			`SELECT run_id, step_seq, token_hash, expires_at, consumed_at FROM {w} WHERE id = ?`+lock),
			waitID).Scan(&runID, &stepSeq, &storedHash, &expiresAt, &consumedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrInvalidToken
		}

		if err != nil {
			return err
		}

		// Constant-time comparison against the stored SHA-256 digest.
		if len(storedHash) != len(wantHash) ||
			subtle.ConstantTimeCompare([]byte(storedHash), []byte(wantHash)) != 1 {
			return ErrInvalidToken
		}

		var runStatus, scope, stored string
		if err := tx.QueryRowContext(ctx, e.q(dl,
			`SELECT status, scope, carried FROM {r} WHERE id = ?`+lock), runID).
			Scan(&runStatus, &scope, &stored); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrRunNotFound
			}

			return err
		}

		// Before anything that would tell a stranger the state of the wait.
		if caller != "" && scope != "" && caller != scope {
			return ErrInvalidToken
		}

		if consumedAt > 0 {
			return ErrTokenUsed
		}

		if expiresAt > 0 && nowMS >= expiresAt {
			return ErrWaitTimeout
		}

		if Status(runStatus).Terminal() {
			return ErrRunTerminal
		}

		res, err := tx.ExecContext(ctx, e.q(dl,
			`UPDATE {w} SET consumed_at = ? WHERE id = ? AND consumed_at = 0`), nowMS, waitID)
		if err != nil {
			return err
		}

		if n, rerr := res.RowsAffected(); rerr != nil {
			return rerr
		} else if n == 0 {
			return ErrTokenUsed
		}

		if _, err := tx.ExecContext(ctx, e.q(dl,
			`UPDATE {s} SET status = ?, output = ?, completed_at = ? WHERE run_id = ? AND seq = ?`),
			string(StepCompleted), string(encoded), nowMS, runID, stepSeq); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, e.q(dl,
			`UPDATE {r} SET status = ?, wake_at = 0, updated_at = ? WHERE id = ?`),
			string(StatusPending), nowMS, runID); err != nil {
			return err
		}

		carried, err := restore(scope, stored)
		if err != nil {
			return err
		}

		return e.dispatch(ctx, tx, carried, runID)
	})
}

type leaseClaim struct {
	name     string
	input    json.RawMessage
	attempts int
	owner    string
	history  []recordedStep
}

func (e *Engine) acquireLease(ctx context.Context, runID string) (*leaseClaim, error) {
	now := e.clock()
	nowMS := now.UnixMilli()
	leaseUntil := now.Add(e.leaseTTL).UnixMilli()
	owner := newRandomHex(16)

	var claim *leaseClaim

	err := e.db.Tx(ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		lock := rowLock(dl)

		var (
			name       string
			inputStr   string
			statusStr  string
			attempts   int
			leaseOwner string
			untilMS    int64
			wakeMS     int64
		)

		err := tx.QueryRowContext(ctx, e.q(dl,
			`SELECT name, input, status, attempts, lease_owner, lease_until, wake_at
			FROM {r} WHERE id = ?`+lock), runID).Scan(
			&name, &inputStr, &statusStr, &attempts, &leaseOwner, &untilMS, &wakeMS,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrRunNotFound
		}

		if err != nil {
			return err
		}

		status := Status(statusStr)
		if status.Terminal() {
			return nil
		}

		switch status {
		case StatusRunning:
			if leaseOwner != "" && untilMS > nowMS {
				return errLeaseBusy
			}
		case StatusSleeping:
			if wakeMS > nowMS {
				return nil
			}
		case StatusWaiting:
			if wakeMS == 0 || wakeMS > nowMS {
				return nil
			}
		}

		if _, err := tx.ExecContext(ctx, e.q(dl,
			`UPDATE {r} SET status = ?, lease_owner = ?, lease_until = ?, updated_at = ? WHERE id = ?`),
			string(StatusRunning), owner, leaseUntil, nowMS, runID); err != nil {
			return err
		}

		rows, err := tx.QueryContext(ctx, e.q(dl,
			`SELECT seq, name, kind, status, output, wait_id, wake_at
			FROM {s} WHERE run_id = ? ORDER BY seq ASC`), runID)
		if err != nil {
			return err
		}

		var history []recordedStep

		for rows.Next() {
			var (
				rs               recordedStep
				kind, st, outStr string
			)

			if err := rows.Scan(&rs.seq, &rs.name, &kind, &st, &outStr, &rs.waitID, &rs.wakeAtMS); err != nil {
				_ = rows.Close()
				return err
			}

			rs.kind = StepKind(kind)
			rs.status = StepStatus(st)
			if outStr != "" {
				rs.output = json.RawMessage(outStr)
			}

			history = append(history, rs)
		}

		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}

		if err := rows.Close(); err != nil {
			return err
		}

		claim = &leaseClaim{
			name:     name,
			input:    json.RawMessage(inputStr),
			attempts: attempts,
			owner:    owner,
			history:  history,
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return claim, nil
}

func (e *Engine) verifyLeaseTx(ctx context.Context, tx *database.Tx, runID, owner string) error {
	dl := tx.Dialect()

	var (
		status     string
		leaseOwner string
	)

	err := tx.QueryRowContext(ctx, e.q(dl,
		`SELECT status, lease_owner FROM {r} WHERE id = ?`+rowLock(dl)), runID).Scan(&status, &leaseOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrRunNotFound
	}

	if err != nil {
		return err
	}

	if Status(status) == StatusCancelled {
		return ErrRunCancelled
	}

	if Status(status) != StatusRunning || leaseOwner != owner {
		return ErrLeaseLost
	}

	return nil
}

func (e *Engine) trackActive(runID string, cancel context.CancelCauseFunc) func() {
	e.activeMu.Lock()
	e.active[runID] = cancel
	e.activeMu.Unlock()

	return func() {
		e.activeMu.Lock()
		delete(e.active, runID)
		e.activeMu.Unlock()
	}
}

func (e *Engine) cancelActive(runID string) {
	e.activeMu.Lock()
	cancel := e.active[runID]
	e.activeMu.Unlock()

	if cancel != nil {
		cancel(ErrRunCancelled)
	}
}

// identify returns the values stored on run id, after checking that the job's
// context has them: a step never runs as anyone but the run. The scope and the
// values of a run never change, so they are read without its lease.
func (e *Engine) identify(ctx context.Context, id string) (queue.Carried, bool, error) {
	var scope, stored string

	err := e.db.QueryRowWriteContext(ctx, e.q(e.db.Dialect(), `SELECT scope, carried FROM {r} WHERE id = ?`), id).
		Scan(&scope, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return queue.Carried{}, false, nil
	}

	if err != nil {
		return queue.Carried{}, false, err
	}

	carried, err := restore(scope, stored)
	if err != nil {
		return queue.Carried{}, false, e.db.Tx(ctx, func(tx *database.Tx) error {
			return e.failUnreadableTx(ctx, tx, id, err)
		})
	}

	job, err := e.callerScope(ctx)
	if err != nil {
		return queue.Carried{}, false, err
	}

	if job != scope {
		// Either this process misses a propagator or the job is not the
		// engine's. The job fails and the run stays as it is: queue:retry or
		// RecoverStalled take it up again.
		return queue.Carried{}, false, fmt.Errorf("workflow: run %s: the job does not have its scope: %w: %w",
			id, queue.ErrValuesLost, queue.ErrPermanent)
	}

	return carried, true, nil
}

func (e *Engine) handleAdvance(ctx context.Context, p advancePayload) error {
	carried, ok, err := e.identify(ctx, p.RunID)
	if !ok {
		return err
	}

	claim, err := e.acquireLease(ctx, p.RunID)
	if errors.Is(err, ErrRunNotFound) || errors.Is(err, errLeaseBusy) {
		return nil
	}

	if err != nil {
		return err
	}

	if claim == nil {
		return nil
	}

	fn, ok := e.handler(claim.name)
	if !ok {
		return e.failRun(ctx, p.RunID, claim.owner, claim.attempts+1,
			fmt.Errorf("%w: %q", ErrUnknownWorkflow, claim.name))
	}

	runCtx, cancelRun := context.WithCancelCause(ctx)
	defer cancelRun(nil)
	defer e.trackActive(p.RunID, cancelRun)()

	run := &Run{
		engine:     e,
		ctx:        runCtx,
		id:         p.RunID,
		name:       claim.name,
		leaseOwner: claim.owner,
		carried:    carried,
		history:    claim.history,
		seenNames:  map[string]struct{}{},
	}

	runErr := e.invoke(fn, run, claim.input)

	switch {
	case errors.Is(runErr, errYield):
		return nil
	case errors.Is(runErr, ErrLeaseLost) || errors.Is(runErr, ErrRunCancelled):
		return nil
	case errors.Is(context.Cause(runCtx), ErrRunCancelled):
		return nil
	case runErr == nil:
		if run.cursor < len(run.history) {
			mismatch := fmt.Errorf("%w: workflow %q completed after %d step(s), but history has %d",
				ErrStepMismatch, claim.name, run.cursor, len(run.history))

			return e.failRun(ctx, p.RunID, claim.owner, claim.attempts+1, mismatch)
		}

		return e.completeRun(ctx, p.RunID, claim.owner)
	}

	// Determine whether to fail permanently or retry the workflow run.
	attempts := claim.attempts + 1
	if run.progressed {
		attempts = 1
	}

	permanent := errors.Is(runErr, ErrNonDeterministic) ||
		errors.Is(runErr, ErrInvalidStepName) ||
		errors.Is(runErr, ErrWaitTimeout) ||
		errors.Is(runErr, queue.ErrPermanent) ||
		attempts > e.maxRetries

	if permanent {
		return e.failRun(ctx, p.RunID, claim.owner, attempts, runErr)
	}

	return e.retryRun(ctx, run, attempts, runErr)
}

func (e *Engine) invoke(fn func(*Run, json.RawMessage) error, run *Run, input json.RawMessage) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("workflow: panic in %s: %v\n%s", run.name, p, debug.Stack())
		}
	}()

	return fn(run, input)
}

func (e *Engine) completeRun(ctx context.Context, runID, owner string) error {
	nowMS := e.clock().UnixMilli()

	err := e.db.Tx(ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		if err := e.verifyLeaseTx(ctx, tx, runID, owner); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, e.q(dl,
			`UPDATE {r} SET status = ?, lease_owner = '', lease_until = 0, wake_at = 0,
				completed_at = ?, updated_at = ? WHERE id = ? AND lease_owner = ?`),
			string(StatusCompleted), nowMS, nowMS, runID, owner)

		return err
	})
	if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrRunCancelled) {
		return nil
	}

	return err
}

func (e *Engine) failRun(ctx context.Context, runID, owner string, attempts int, runErr error) error {
	nowMS := e.clock().UnixMilli()

	e.log.ErrorContext(ctx, "workflow run failed", "run_id", runID, "attempts", attempts, "err", runErr)

	err := e.db.Tx(ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		if err := e.verifyLeaseTx(ctx, tx, runID, owner); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, e.q(dl,
			`UPDATE {r} SET status = ?, attempts = ?, last_error = ?, lease_owner = '', lease_until = 0,
				wake_at = 0, completed_at = ?, updated_at = ? WHERE id = ? AND lease_owner = ?`),
			string(StatusFailed), attempts, runErr.Error(), nowMS, nowMS, runID, owner); err != nil {
			return err
		}

		_, err := tx.ExecContext(ctx, e.q(dl,
			`UPDATE {w} SET consumed_at = ? WHERE run_id = ? AND consumed_at = 0`), nowMS, runID)

		return err
	})
	if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrRunCancelled) {
		return nil
	}

	return err
}

func (e *Engine) retryRun(ctx context.Context, run *Run, attempts int, runErr error) error {
	runID, owner := run.id, run.leaseOwner
	now := e.clock()
	delay := max(e.backoff(attempts), 0)
	wakeMS := now.Add(delay).UnixMilli()
	nowMS := now.UnixMilli()

	e.log.WarnContext(ctx, "workflow run will retry", "run_id", runID, "attempt", attempts, "delay", delay, "err", runErr)

	err := e.db.Tx(ctx, func(tx *database.Tx) error {
		dl := tx.Dialect()
		if err := e.verifyLeaseTx(ctx, tx, runID, owner); err != nil {
			return err
		}

		if _, err := tx.ExecContext(ctx, e.q(dl,
			`UPDATE {r} SET status = ?, attempts = ?, last_error = ?, lease_owner = '', lease_until = 0,
				wake_at = ?, updated_at = ? WHERE id = ? AND lease_owner = ?`),
			string(StatusPending), attempts, runErr.Error(), wakeMS, nowMS, runID, owner); err != nil {
			return err
		}

		return e.dispatch(ctx, tx, run.carried, runID, queue.Delay(delay))
	})
	if errors.Is(err, ErrLeaseLost) || errors.Is(err, ErrRunCancelled) {
		return nil
	}

	return err
}

func newRandomHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("workflow: crypto/rand failed: " + err.Error())
	}

	return hex.EncodeToString(b)
}

func newRandomToken(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic("workflow: crypto/rand failed: " + err.Error())
	}

	return base64.RawURLEncoding.EncodeToString(b)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func sanitizeTokenError(err error, rawToken, secret string) error {
	if err == nil {
		return nil
	}

	msg := err.Error()
	if !strings.Contains(msg, rawToken) && !strings.Contains(msg, secret) {
		return err
	}

	msg = strings.ReplaceAll(msg, rawToken, "[REDACTED]")
	msg = strings.ReplaceAll(msg, secret, "[REDACTED]")

	return errors.New(msg)
}
