// Package schedule runs recurring tasks: functions, app commands and
// queue jobs, on cron expressions or helpers such as DailyAt.
//
//	s.Command("reports:send").DailyAt("08:00").WithoutOverlapping()
//	s.Job(jobs.PruneSessions{}).Hourly()
//	s.Func("ping", func(ctx context.Context) error { ... }).EveryFiveMinutes()
//
// Run it in process with Work (vukem schedule:work) or from one cron
// entry calling RunDue every minute (vukem schedule:run). [Schedule]
// holds the [Task] list, [Cron] parses five-field expressions, and
// WithoutOverlapping takes a lock in the Options.Locks cache.
//
// See https://github.com/AlexGalhardo/vukem/blob/main/docs/subsystems.md#scheduler.
package schedule

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/AlexGalhardo/vukem/cache"
	"github.com/AlexGalhardo/vukem/queue"
)

// Options configure a Schedule.
type Options struct {
	// Location is the default time zone of expressions (default UTC).
	Location *time.Location
	// Log receives task outcomes (default slog.Default()).
	Log *slog.Logger
	// Locks backs WithoutOverlapping (default an in-memory store, which
	// only protects one process; use the database or Redis cache store
	// when several servers run the schedule).
	Locks *cache.Cache
	// Namespace keeps the locks of WithoutOverlapping and OnOneServer apart
	// when several apps share one lock store (app.Schedule passes the
	// normalized APP_NAME). Empty keeps the keys of v0.24.0.
	Namespace string
	// Commands runs app commands for Command tasks.
	Commands func(ctx context.Context, name string, args []string) error
	// Queue dispatches Job tasks.
	Queue func() (*queue.Queue, error)
	// StopTimeout is how long Work waits for running tasks once its
	// context is cancelled before cancelling theirs (default 30s). Tasks
	// must honor ctx; one that ignores it still holds Work.
	StopTimeout time.Duration
}

// Schedule holds the tasks.
type Schedule struct {
	o     Options
	tasks []*Task
}

// New returns an empty schedule.
func New(o Options) *Schedule {
	if o.Location == nil {
		o.Location = time.UTC
	}

	if o.Log == nil {
		o.Log = slog.Default()
	}

	if o.Locks == nil {
		o.Locks = cache.New(cache.NewMemory(1000), "")
	}

	if o.StopTimeout <= 0 {
		o.StopTimeout = 30 * time.Second
	}

	return &Schedule{o: o}
}

// Task is a scheduled unit of work; configure it with the chained methods.
type Task struct {
	name     string
	run      func(ctx context.Context) error
	cron     Cron
	everySec int
	loc      *time.Location
	overlap  bool
	lockTTL  time.Duration
	oneHost  bool
}

// Func schedules fn under name.
func (s *Schedule) Func(name string, fn func(ctx context.Context) error) *Task {
	t := &Task{name: name, run: fn, cron: MustParseCron("* * * * *")}
	s.tasks = append(s.tasks, t)

	return t
}

// Command schedules an app command with args.
func (s *Schedule) Command(name string, args ...string) *Task {
	label := strings.TrimSpace(name + " " + strings.Join(args, " "))

	return s.Func(label, func(ctx context.Context) error {
		if s.o.Commands == nil {
			return errors.New("schedule: no command runner configured")
		}

		return s.o.Commands(ctx, name, args)
	})
}

// Job schedules dispatching j onto the queue.
func (s *Schedule) Job(j queue.Job, opts ...queue.Option) *Task {
	return s.Func("job:"+j.Kind(), func(ctx context.Context) error {
		if s.o.Queue == nil {
			return errors.New("schedule: no queue configured")
		}

		q, err := s.o.Queue()
		if err != nil {
			return err
		}

		return q.Dispatch(ctx, j, opts...)
	})
}

// Tasks returns the tasks in registration order.
func (s *Schedule) Tasks() []*Task { return s.tasks }

// Name returns the task's label.
func (t *Task) Name() string { return t.name }

// Expression returns the cron expression, or "every Ns" for sub-minute tasks.
func (t *Task) Expression() string {
	if t.everySec > 0 {
		interval := "every " + strconv.Itoa(t.everySec) + "s"
		if t.cron.expr == "* * * * *" {
			return interval
		}

		return interval + " (" + t.cron.expr + ")"
	}

	return t.cron.String()
}

// Interval returns the sub-minute interval set by [Task.EverySeconds], or
// zero for tasks scheduled on a minute-level cron expression.
func (t *Task) Interval() time.Duration { return time.Duration(t.everySec) * time.Second }

// Cron sets a cron expression; it panics on a bad expression, so mistakes
// surface at boot.
func (t *Task) Cron(expr string) *Task {
	t.cron = MustParseCron(expr)
	t.everySec = 0

	return t
}

// EverySeconds runs the task every n seconds, aligned to the clock (0, n,
// 2n, … within each minute). n must be a positive divisor of 60 under 60
// (1, 2, 3, 4, 5, 6, 10, 12, 15, 20, 30); any other value panics at boot.
// Sub-minute tasks require [Schedule.Work] (serve or schedule:work);
// schedule:run refuses them instead of running them silently once a minute.
func (t *Task) EverySeconds(n int) *Task {
	if n == 60 {
		panic("schedule: EverySeconds(60): use EveryMinute")
	}

	if n <= 0 || n > 60 || 60%n != 0 {
		panic(fmt.Sprintf(
			"schedule: EverySeconds(%d) must be a positive divisor of 60 under 60 (1, 2, 3, 4, 5, 6, 10, 12, 15, 20, 30)",
			n,
		))
	}

	t.cron = MustParseCron("* * * * *")
	t.everySec = n

	return t
}

// Every runs the task every d, aligned to the clock (d must be a whole
// number of minutes dividing an hour or a day, e.g. 5m, 15m, 2h). It
// panics on any other d.
func (t *Task) Every(d time.Duration) *Task {
	m := int(d / time.Minute)

	switch {
	case d%time.Minute != 0 || m < 1:
		panic(fmt.Sprintf("schedule: Every(%s) needs whole minutes", d))
	case m < 60 && 60%m == 0:
		return t.Cron("*/" + strconv.Itoa(m) + " * * * *")
	case m == 24*60:
		return t.Cron("0 0 * * *")
	case m%60 == 0 && 24%(m/60) == 0:
		return t.Cron("0 */" + strconv.Itoa(m/60) + " * * *")
	default:
		panic(fmt.Sprintf("schedule: Every(%s) must divide an hour or a day; use Cron", d))
	}
}

// EveryMinute runs the task every minute.
func (t *Task) EveryMinute() *Task { return t.Cron("* * * * *") }

// EveryFiveMinutes runs the task every five minutes.
func (t *Task) EveryFiveMinutes() *Task { return t.Cron("*/5 * * * *") }

// Hourly runs the task at the start of every hour.
func (t *Task) Hourly() *Task { return t.Cron("0 * * * *") }

// HourlyAt runs the task every hour at minute; it panics unless minute is
// in 0-59.
func (t *Task) HourlyAt(minute int) *Task { return t.Cron(strconv.Itoa(minute) + " * * * *") }

// Daily runs the task at midnight.
func (t *Task) Daily() *Task { return t.Cron("0 0 * * *") }

// DailyAt runs the task every day at "HH:MM"; it panics on a malformed
// time.
func (t *Task) DailyAt(hhmm string) *Task {
	h, m := clock(hhmm)
	return t.Cron(m + " " + h + " * * *")
}

// Weekdays restricts the task to Monday-Friday (keeps its time or sub-minute interval).
func (t *Task) Weekdays() *Task {
	f := strings.Fields(t.cronFields())
	t.cron = MustParseCron(f[0] + " " + f[1] + " " + f[2] + " " + f[3] + " 1-5")

	return t
}

// WeeklyOn runs the task on weekday (0 = Sunday) at "HH:MM"; it panics on
// a malformed time or weekday.
func (t *Task) WeeklyOn(weekday time.Weekday, hhmm string) *Task {
	h, m := clock(hhmm)
	return t.Cron(m + " " + h + " * * " + strconv.Itoa(int(weekday)))
}

// MonthlyOn runs the task on day of the month at "HH:MM"; it panics on a
// malformed time or a day outside 1-31.
func (t *Task) MonthlyOn(day int, hhmm string) *Task {
	h, m := clock(hhmm)
	return t.Cron(m + " " + h + " " + strconv.Itoa(day) + " * *")
}

// In sets the time zone of the task's expression.
func (t *Task) In(loc *time.Location) *Task {
	t.loc = loc
	return t
}

// WithoutOverlapping skips a run while the previous one still holds the
// lock (released when it ends, or after ttl; default 24h).
func (t *Task) WithoutOverlapping(ttl ...time.Duration) *Task {
	t.overlap, t.lockTTL = true, 24*time.Hour
	if len(ttl) > 0 {
		t.lockTTL = ttl[0]
	}

	return t
}

// OnOneServer runs each occurrence of the task on one server only: the
// first scheduler to take the occurrence's lock (task name and minute) in
// Options.Locks runs it, the others skip it. The lock store must be shared
// by the servers ([cache.Shared]: the database or Redis cache, or a
// wrapper that declares [cache.Sharer] or exposes Unwrap); with an
// in-process or undeclared store, where every server could run the task,
// Validate fails and the task refuses to run (fail closed).
func (t *Task) OnOneServer() *Task {
	t.oneHost = true
	return t
}

// ErrLocksNotShared is returned for OnOneServer tasks when Options.Locks is
// not shared by the servers ([cache.Shared] is false): the memory cache, or
// a store that does not declare [cache.Sharer].
var ErrLocksNotShared = errors.New(
	"schedule: OnOneServer needs a lock store shared by the servers " +
		"(CACHE_STORE=database, Redis, or a custom store implementing cache.Sharer)",
)

// ErrSubMinuteNeedsWork is returned by schedule:run when the schedule has a
// task registered with [Task.EverySeconds]: an external minute cron would
// silently run it only once a minute instead of at its interval.
var ErrSubMinuteNeedsWork = errors.New(
	"schedule: sub-minute tasks require schedule:work (or serve with SCHEDULE_IN_SERVE=true), not schedule:run",
)

// Validate reports configuration that cannot work: an OnOneServer task with
// a lock store that is not shared by the servers ([cache.Shared]).
func (s *Schedule) Validate() error {
	if !cache.Shared(s.o.Locks.Store()) {
		for _, t := range s.tasks {
			if t.oneHost {
				return fmt.Errorf("%w: task %q", ErrLocksNotShared, t.name)
			}
		}
	}

	return nil
}

// oneHostTTL keeps an occurrence's lock well past its minute, so a server
// whose clock lags a little still finds it taken. Sub-minute tasks use a
// shorter TTL to keep high-frequency lock keys bounded.
const (
	oneHostTTL          = time.Hour
	oneHostSubMinuteTTL = 5 * time.Minute
)

func (t *Task) cronFields() string {
	if m, ok := macros[strings.ToLower(t.cron.expr)]; ok {
		return m
	}

	return t.cron.expr
}

func clock(hhmm string) (h, m string) {
	hs, ms, ok := strings.Cut(hhmm, ":")
	hv, err1 := strconv.Atoi(hs)
	mv, err2 := strconv.Atoi(ms)

	if !ok || err1 != nil || err2 != nil || hv < 0 || hv > 23 || mv < 0 || mv > 59 {
		panic(fmt.Sprintf("schedule: bad time %q, want HH:MM", hhmm))
	}

	return strconv.Itoa(hv), strconv.Itoa(mv)
}

// ns is the lock key namespace segment ("" or "<namespace>:").
func (s *Schedule) ns() string {
	if s.o.Namespace == "" {
		return ""
	}

	return s.o.Namespace + ":"
}

func (s *Schedule) loc(t *Task) *time.Location {
	if t.loc != nil {
		return t.loc
	}

	return s.o.Location
}

// Due returns the tasks due at now (to the minute for cron tasks, and at
// matching clock-aligned seconds for [Task.EverySeconds] tasks).
func (s *Schedule) Due(now time.Time) []*Task {
	return s.dueAt(now, true)
}

func (s *Schedule) dueAt(now time.Time, includeMinute bool) []*Task {
	var out []*Task

	for _, t := range s.tasks {
		if !includeMinute && t.everySec == 0 {
			continue
		}

		if s.due(t, now) {
			out = append(out, t)
		}
	}

	return out
}

// due follows Vixie cron across DST changes: a task with a fixed hour runs
// once per wall-clock day (not twice when the clock goes back, and right
// after the jump when it goes forward over its time); a wildcard hour
// follows real time.
func (s *Schedule) due(t *Task, now time.Time) bool {
	if t.everySec > 0 && now.Second()%t.everySec != 0 {
		return false
	}

	loc := s.loc(t)
	local := now.In(loc)

	if t.cron.hourStar {
		return t.cron.Matches(local)
	}

	if hourAgo := now.Add(-time.Hour).In(loc); hourAgo.Hour() == local.Hour() && hourAgo.Minute() == local.Minute() {
		return false // the second pass of a repeated hour
	}

	if t.cron.Matches(local) {
		return true
	}

	// Matches reads only the date and clock fields, so skipped wall minutes
	// can be checked as UTC times.
	prev, cur := wallClock(now.Add(-time.Minute).In(loc)), wallClock(local)
	for m := prev.Add(time.Minute); m.Before(cur); m = m.Add(time.Minute) {
		if t.cron.Matches(m) {
			return true
		}
	}

	return false
}

func wallClock(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), t.Hour(), t.Minute(), 0, 0, time.UTC)
}

// Next returns when t runs next strictly after now.
func (s *Schedule) Next(t *Task, now time.Time) time.Time {
	loc := s.loc(t)
	if t.everySec == 0 {
		return t.cron.Next(now.In(loc))
	}

	cur := now.In(loc)
	nextSec := (cur.Second()/t.everySec + 1) * t.everySec
	base := time.Date(cur.Year(), cur.Month(), cur.Day(), cur.Hour(), cur.Minute(), 0, 0, loc)
	candidate := base.Add(time.Duration(nextSec) * time.Second)

	if t.cron.Matches(candidate) {
		return candidate
	}

	return t.cron.Next(candidate.Add(-time.Second))
}

// RunDue runs the tasks due at now concurrently and waits for them. Task
// errors are logged and joined into the result.
func (s *Schedule) RunDue(ctx context.Context, now time.Time) error {
	return s.runTasks(ctx, s.Due(now), now)
}

func (s *Schedule) runTasks(ctx context.Context, tasks []*Task, now time.Time) error {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)

	for _, t := range tasks {
		wg.Go(func() {
			if err := s.runTask(ctx, t, now); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("%s: %w", t.name, err))
				mu.Unlock()
			}
		})
	}

	wg.Wait()

	return errors.Join(errs...)
}

// runTask runs one occurrence of t and logs its outcome, lock errors
// included: Work drops RunDue's result, so a failure that is only returned
// would skip the task silently.
func (s *Schedule) runTask(ctx context.Context, t *Task, now time.Time) (err error) {
	log := s.o.Log.With("task", t.name)

	defer func() {
		if err != nil {
			log.ErrorContext(ctx, "scheduled task failed", "err", err)
		}
	}()

	if t.oneHost {
		if !cache.Shared(s.o.Locks.Store()) {
			return ErrLocksNotShared
		}

		// Never released: the occurrence stays taken until the lock expires.
		// Seconds are added only for sub-minute tasks so minute-level keys
		// never change.
		format, ttl := "2006-01-02T15:04", oneHostTTL
		if t.everySec > 0 {
			format, ttl = "2006-01-02T15:04:05", oneHostSubMinuteTTL
		}

		key := "schedule:one:" + s.ns() + t.name + ":" + now.UTC().Format(format)

		ok, err := s.o.Locks.NewLock(key, ttl).TryAcquire(ctx)
		if err != nil {
			return fmt.Errorf("lock: %w", err)
		}

		if !ok {
			log.InfoContext(ctx, "scheduled task skipped: another server runs it")
			return nil
		}
	}

	if t.overlap {
		lock := s.o.Locks.NewLock("schedule:"+s.ns()+t.name, t.lockTTL)

		ok, err := lock.TryAcquire(ctx)
		if err != nil {
			return fmt.Errorf("lock: %w", err)
		}

		if !ok {
			log.InfoContext(ctx, "scheduled task skipped: still running")
			return nil
		}

		defer func() { _ = lock.Release(context.WithoutCancel(ctx)) }()
	}

	// took measures the run itself; now is the occurrence's minute, which
	// can be well before the call (schedule:run, a late tick).
	start := time.Now()

	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}

		if err == nil {
			log.InfoContext(ctx, "scheduled task done", "took", time.Since(start).Round(time.Millisecond))
		}
	}()

	return t.run(ctx)
}

// Work runs due tasks at each clock-aligned tick (every minute when all
// tasks are minute-level, or the greatest common divisor of sub-minute
// intervals and 60s) until ctx is cancelled, then waits for running tasks
// up to Options.StopTimeout and cancels their context. now is the clock
// (time.Now if nil).
func (s *Schedule) Work(ctx context.Context, now func() time.Time) error {
	if now == nil {
		now = time.Now
	}

	// Running tasks outlive ctx so a shutdown does not abort them mid-way;
	// they are cancelled only when the stop timeout expires.
	taskCtx, cancelTasks := context.WithCancel(context.WithoutCancel(ctx))
	defer cancelTasks()

	step := s.tickStep()

	var (
		wg   sync.WaitGroup
		last time.Time
	)

	for {
		cur := now()
		next := cur.Truncate(step).Add(step)
		if !last.IsZero() && !next.After(last) {
			next = last.Add(step)
		}

		wait := next.Sub(cur)
		if wait < 0 {
			wait = 0
		}

		timer := time.NewTimer(wait)

		select {
		case <-ctx.Done():
			timer.Stop()
			s.drain(ctx, &wg, cancelTasks)

			return nil
		case <-timer.C:
		}

		last = next
		at := next

		if due := s.dueAt(at, at.Second() == 0); len(due) > 0 {
			// runTask logs every failure; the joined error adds nothing here.
			wg.Go(func() { _ = s.runTasks(taskCtx, due, at) })
		}
	}
}

func (s *Schedule) tickStep() time.Duration {
	step := 60
	for _, t := range s.tasks {
		if t.everySec > 0 {
			step = gcd(step, t.everySec)
		}
	}

	return time.Duration(step) * time.Second
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}

	return a
}

func (s *Schedule) drain(ctx context.Context, wg *sync.WaitGroup, cancelTasks context.CancelFunc) {
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()

	stop := time.NewTimer(s.o.StopTimeout)
	defer stop.Stop()

	select {
	case <-done:
		return
	case <-stop.C:
	}

	s.o.Log.WarnContext(ctx, "scheduled tasks still running at shutdown: cancelling them",
		"stop_timeout", s.o.StopTimeout)
	cancelTasks()
	<-done
}
