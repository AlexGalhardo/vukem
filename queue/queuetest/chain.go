package queuetest

import (
	"errors"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/queue"
)

// testChainer checks that a Chainer settles a job and stores its followers together, or not at all.
func testChainer(t *testing.T, d queue.Driver, o Options) {
	t.Helper()

	c, ok := d.(queue.Chainer)
	if !ok {
		t.Skip("driver does not support chains")
	}

	ctx := t.Context()
	now := time.Now().Add(-time.Minute)

	message := func(id string) *queue.Message {
		return &queue.Message{
			ID: id, Kind: "queuetest_chain", Queue: "chain", Payload: []byte(`{}`), Timeout: time.Second,
			AvailableAt: now, CreatedAt: now,
		}
	}

	pop := func(id string) *queue.Message {
		t.Helper()

		m, err := d.Pop(ctx, []string{"chain"})
		if err != nil || m == nil || m.ID != id {
			t.Fatalf("pop = %+v, %v, want %s", m, err, id)
		}

		return m
	}

	forget := func(id string) {
		t.Helper()

		if fs, ok := d.(queue.FailedStore); ok {
			if n, err := fs.Forget(ctx, id); n != 1 || err != nil {
				t.Fatalf("forget %s = %d, %v, want the failed job", id, n, err)
			}
		}
	}

	// Earlier subtests may leave delayed jobs behind.
	before, err := o.Pending(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if err := d.Push(ctx, message("chain-1")); err != nil {
		t.Fatal(err)
	}

	if err := c.AckAndPush(ctx, pop("chain-1"), []*queue.Message{message("chain-2")}); err != nil {
		t.Fatal(err)
	}

	if err := c.FailAndPush(ctx, pop("chain-2"), []*queue.Message{message("chain-3")}); err != nil {
		t.Fatal(err)
	}

	forget("chain-2")

	m := pop("chain-3")

	if o.Advance == nil {
		if err := d.Ack(ctx, m); err != nil {
			t.Fatal(err)
		}
	} else {
		o.Advance(time.Hour) // past timeout + grace

		taken := pop("chain-3")

		// The worker that lost the reservation stores nothing.
		err := c.AckAndPush(ctx, m, []*queue.Message{message("chain-4")})
		if !errors.Is(err, queue.ErrReservationLost) {
			t.Fatalf("stale AckAndPush = %v, want ErrReservationLost", err)
		}

		if err := c.FailAndPush(ctx, taken, nil); err != nil {
			t.Fatal(err)
		}

		forget("chain-3")
	}

	if n, err := o.Pending(ctx); err != nil || n != before {
		t.Fatalf("pending = %d, %v, want %d", n, err, before)
	}
}
