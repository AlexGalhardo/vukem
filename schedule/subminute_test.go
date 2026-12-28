package schedule_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/cache"
	"github.com/AlexGalhardo/vukem/schedule"
)

func TestEverySecondsValidation(t *testing.T) {
	t.Parallel()

	s := newSchedule(schedule.Options{})
	noop := func(context.Context) error { return nil }

	for _, n := range []int{1, 2, 3, 4, 5, 6, 10, 12, 15, 20, 30} {
		task := s.Func("ok", noop).EverySeconds(n)
		if got, want := task.Interval(), time.Duration(n)*time.Second; got != want {
			t.Errorf("EverySeconds(%d).Interval() = %v, want %v", n, got, want)
		}

		if want := "every " + task.Interval().String(); task.Expression() != want {
			t.Errorf("EverySeconds(%d).Expression() = %q, want %q", n, task.Expression(), want)
		}
	}

	// Chaining Weekdays preserves the sub-minute interval; Cron resets it.
	wd := s.Func("wd", noop).EverySeconds(10).Weekdays()
	if wd.Interval() != 10*time.Second || wd.Expression() != "every 10s (* * * * 1-5)" {
		t.Errorf("EverySeconds(10).Weekdays() = (%v, %q)", wd.Interval(), wd.Expression())
	}

	reset := s.Func("reset", noop).EverySeconds(10).EveryMinute()
	if reset.Interval() != 0 || reset.Expression() != "* * * * *" {
		t.Errorf("EverySeconds(10).EveryMinute() = (%v, %q)", reset.Interval(), reset.Expression())
	}

	for _, bad := range []int{-10, -1, 0, 7, 8, 9, 11, 13, 14, 25, 45, 59, 60, 120} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("EverySeconds(%d) did not panic", bad)
				}
			}()

			s.Func("bad", noop).EverySeconds(bad)
		}()
	}
}

func TestEverySecondsDueAndNext(t *testing.T) {
	t.Parallel()

	s := newSchedule(schedule.Options{})
	noop := func(context.Context) error { return nil }

	t10 := s.Func("s10", noop).EverySeconds(10)
	t15 := s.Func("s15", noop).EverySeconds(15)
	wd := s.Func("wd10", noop).EverySeconds(10).Weekdays()

	dueNames := func(at time.Time) []string {
		var out []string
		for _, task := range s.Due(at) {
			out = append(out, task.Name())
		}

		return out
	}

	// Monday 2026-01-05
	mon := func(minute, sec int) time.Time {
		return time.Date(2026, 1, 5, 12, minute, sec, 0, time.UTC)
	}

	if diff := cmp.Diff([]string{"s10", "s15", "wd10"}, dueNames(mon(0, 0))); diff != "" {
		t.Errorf("due at :00 (-want +got):\n%s", diff)
	}

	if diff := cmp.Diff([]string{"s10", "wd10"}, dueNames(mon(0, 10))); diff != "" {
		t.Errorf("due at :10 (-want +got):\n%s", diff)
	}

	if diff := cmp.Diff([]string{"s15"}, dueNames(mon(0, 15))); diff != "" {
		t.Errorf("due at :15 (-want +got):\n%s", diff)
	}

	if diff := cmp.Diff([]string{"s10", "s15", "wd10"}, dueNames(mon(0, 30))); diff != "" {
		t.Errorf("due at :30 (-want +got):\n%s", diff)
	}

	if got := dueNames(mon(0, 7)); len(got) != 0 {
		t.Errorf("due at :07 = %v, want none", got)
	}

	// Next across seconds, fractional seconds, minute borders and weekends.
	tests := []struct {
		name string
		task *schedule.Task
		from time.Time
		want time.Time
	}{
		{"on boundary", t10, mon(0, 0), mon(0, 10)},
		{"mid interval", t10, mon(0, 3).Add(500 * time.Millisecond), mon(0, 10)},
		{"across minute border", t10, mon(0, 50), mon(1, 0)},
		{"15s across minute border", t15, mon(0, 45), mon(1, 0)},
		{
			"weekdays jumps weekend",
			wd,
			time.Date(2026, 1, 2, 23, 59, 55, 0, time.UTC), // Friday 23:59:55
			time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),    // Monday 00:00:00
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			if got := s.Next(tt.task, tt.from); !got.Equal(tt.want) {
				t.Errorf("Next(%s) = %s, want %s", tt.from, got, tt.want)
			}
		})
	}
}

func TestWorkSubMinuteAcrossMinuteBoundariesAndLongRun(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var (
			mu    sync.Mutex
			s10   []time.Time
			s15   []time.Time
			every []time.Time
		)

		s := newSchedule(schedule.Options{})
		s.Func("ten", func(context.Context) error {
			mu.Lock()
			s10 = append(s10, time.Now().UTC())
			mu.Unlock()
			return nil
		}).EverySeconds(10)
		s.Func("fifteen", func(context.Context) error {
			mu.Lock()
			s15 = append(s15, time.Now().UTC())
			mu.Unlock()
			return nil
		}).EverySeconds(15)
		s.Func("minute", func(context.Context) error {
			mu.Lock()
			every = append(every, time.Now().UTC())
			mu.Unlock()
			return nil
		}).EveryMinute()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- s.Work(ctx, nil) }()

		// Run for 10 full minutes + 5 seconds (605s):
		// - every 10s: 60 occurrences (:10..10:00)
		// - every 15s: 40 occurrences (:15..10:00)
		// - every 1m:  10 occurrences (01:00..10:00)
		time.Sleep(10*time.Minute + 5*time.Second)
		cancel()

		if err := <-done; err != nil {
			t.Fatalf("Work() = %v", err)
		}

		mu.Lock()
		defer mu.Unlock()

		if len(s10) != 60 || len(s15) != 40 || len(every) != 10 {
			t.Fatalf("counts = (10s:%d, 15s:%d, 1m:%d), want (60, 40, 10)", len(s10), len(s15), len(every))
		}

		// Verify strict alignment and no duplicates or gaps.
		for i := 1; i < len(s10); i++ {
			if d := s10[i].Sub(s10[i-1]); d != 10*time.Second {
				t.Fatalf("10s gap at %d: %v (%s -> %s), want 10s", i, d, s10[i-1], s10[i])
			}
		}

		for i := 1; i < len(s15); i++ {
			if d := s15[i].Sub(s15[i-1]); d != 15*time.Second {
				t.Fatalf("15s gap at %d: %v (%s -> %s), want 15s", i, d, s15[i-1], s15[i])
			}
		}

		for i, ts := range every {
			if ts.Second() != 0 {
				t.Errorf("minute task %d ran at second %d, want 0", i, ts.Second())
			}

			if i > 0 && ts.Sub(every[i-1]) != time.Minute {
				t.Fatalf("minute gap at %d: %v, want 1m", i, ts.Sub(every[i-1]))
			}
		}
	})
}

func TestWorkSubMinuteWithoutOverlapping(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		var starts atomic.Int32

		s := newSchedule(schedule.Options{})
		s.Func("slow10", func(context.Context) error {
			starts.Add(1)
			time.Sleep(25 * time.Second) // spans the next two 10s ticks
			return nil
		}).EverySeconds(10).WithoutOverlapping()

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- s.Work(ctx, nil) }()

		// Ticks at :10, :20, :30, :40, :50, 1:00.
		// Starts at :10 (runs until :35, skips :20 and :30), then :40 (runs until 1:05, skips :50 and 1:00).
		time.Sleep(time.Minute + 2*time.Second)
		cancel()

		if err := <-done; err != nil {
			t.Fatalf("Work() = %v", err)
		}

		if got := starts.Load(); got != 2 {
			t.Errorf("starts = %d, want 2", got)
		}
	})
}

// recordingStore wraps a shared store and records every key passed to Add,
// proving minute-level OnOneServer keys are unchanged while sub-minute keys
// include seconds.
type recordingStore struct {
	cache.Store
	mu   sync.Mutex
	keys []string
}

func (r *recordingStore) Shared() bool { return true }

func (r *recordingStore) Add(ctx context.Context, key string, value []byte, ttl time.Duration) (bool, error) {
	r.mu.Lock()
	r.keys = append(r.keys, key)
	r.mu.Unlock()
	return r.Store.Add(ctx, key, value, ttl)
}

func TestSubMinuteOnOneServerAndKeyFormat(t *testing.T) {
	t.Parallel()

	rec := &recordingStore{Store: cache.NewMemory(0)}
	locks := cache.New(rec, "")

	var subRuns, minRuns atomic.Int32

	servers := make([]*schedule.Schedule, 3)
	for i := range servers {
		servers[i] = newSchedule(schedule.Options{Locks: locks, Namespace: "shop"})
		servers[i].Func("poll", func(context.Context) error {
			subRuns.Add(1)
			return nil
		}).EverySeconds(10).OnOneServer()
		servers[i].Func("draw", func(context.Context) error { minRuns.Add(1); return nil }).EveryMinute().OnOneServer()

		if err := servers[i].Validate(); err != nil {
			t.Fatalf("Validate() = %v", err)
		}
	}

	// Run at :00, :10, :20 across all 3 servers.
	for i, ts := range []time.Time{
		time.Date(2026, 10, 16, 11, 0, 0, 0, time.UTC),
		time.Date(2026, 10, 16, 11, 0, 10, 0, time.UTC),
		time.Date(2026, 10, 16, 11, 0, 20, 0, time.UTC),
	} {
		for _, s := range servers {
			if err := s.RunDue(t.Context(), ts); err != nil {
				t.Fatal(err)
			}
		}

		if got, want := subRuns.Load(), int32(i+1); got != want {
			t.Fatalf("at %s: subRuns = %d, want %d", ts, got, want)
		}

		// Minute task runs once for the 11:00 minute regardless of seconds.
		if got := minRuns.Load(); got != 1 {
			t.Fatalf("at %s: minRuns = %d, want 1", ts, got)
		}
	}

	rec.mu.Lock()
	keys := append([]string(nil), rec.keys...)
	rec.mu.Unlock()

	wantSub := "lock:schedule:one:shop:poll:2026-10-16T11:00:10"
	wantMin := "lock:schedule:one:shop:draw:2026-10-16T11:00"

	var sawSub, sawMin bool
	for _, k := range keys {
		if k == wantSub {
			sawSub = true
		}

		if k == wantMin {
			sawMin = true
		}

		if strings.HasPrefix(k, "lock:schedule:one:shop:draw:") && k != wantMin {
			t.Errorf("minute-level key changed format: got %q, want %q", k, wantMin)
		}
	}

	if !sawSub || !sawMin {
		t.Errorf("keys = %v; want %q and %q", keys, wantSub, wantMin)
	}
}

func TestSubMinuteOnOneServerRefusesUnsharedStore(t *testing.T) {
	t.Parallel()

	s := newSchedule(schedule.Options{})
	s.Func("poll", func(context.Context) error { return nil }).EverySeconds(10).OnOneServer()

	if err := s.Validate(); !errors.Is(err, schedule.ErrLocksNotShared) {
		t.Fatalf("Validate() = %v, want ErrLocksNotShared", err)
	}
}
