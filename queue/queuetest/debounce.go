package queuetest

import (
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/queue"
)

// testDebouncer checks that a Debouncer keeps one waiting job per key and leaves a reserved one alone.
func testDebouncer(t *testing.T, d queue.Driver, o Options) {
	t.Helper()

	deb, ok := d.(queue.Debouncer)
	if !ok {
		t.Skip("driver does not support Debounce")
	}

	ctx := t.Context()
	now := time.Now().Add(-time.Hour)

	before, err := o.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}

	push := func(payload string) string {
		t.Helper()

		m := &queue.Message{
			ID: "d:queuetest", Kind: "queuetest_debounce", Queue: "debounce", Payload: []byte(payload),
			Timeout: time.Minute, AvailableAt: now, CreatedAt: now,
		}
		if err := deb.PushDebounced(ctx, nil, m, time.Hour); err != nil {
			t.Fatal(err)
		}

		return m.ID
	}

	pop := func(want string) *queue.Message {
		t.Helper()

		m, err := d.Pop(ctx, []string{"debounce"})
		if err != nil || m == nil || string(m.Payload) != want {
			t.Fatalf("pop = %+v, %v, want payload %s", m, err, want)
		}

		return m
	}

	stored := func(want int) {
		t.Helper()

		if n, err := o.Pending(ctx); err != nil || n != before+want {
			t.Fatalf("pending = %d, %v, want %d", n, err, before+want)
		}
	}

	first := push(`1`)
	if again := push(`2`); again != first {
		t.Fatalf("second push stored %s, want %s", again, first)
	}

	stored(1)

	running := pop(`2`)

	if next := push(`3`); next == first {
		t.Fatalf("push during the run reused %s", next)
	}

	push(`4`)
	stored(2)

	if err := d.Ack(ctx, running); err != nil {
		t.Fatal(err)
	}

	if err := d.Ack(ctx, pop(`4`)); err != nil {
		t.Fatal(err)
	}

	stored(0)
}
