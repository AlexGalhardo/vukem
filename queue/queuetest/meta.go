package queuetest

import (
	"maps"
	"testing"
	"time"

	"github.com/AlexGalhardo/vukem/queue"
)

// testMeta checks that the driver keeps the propagated values of a message through every step.
func testMeta(t *testing.T, d queue.Driver) {
	t.Helper()

	ctx := t.Context()
	want := map[string]string{"tenant": "acme", "request": "r-1"}
	now := time.Now().Add(-time.Minute)

	if err := d.Push(ctx, &queue.Message{
		ID: "queuetest-meta", Kind: "queuetest_meta", Queue: "meta", Payload: []byte(`{}`),
		Timeout: time.Minute, AvailableAt: now, CreatedAt: now, Meta: maps.Clone(want),
	}); err != nil {
		t.Fatal(err)
	}

	pop := func() *queue.Message {
		t.Helper()

		m, err := d.Pop(ctx, []string{"meta"})
		if err != nil || m == nil {
			t.Fatalf("pop = %v, %v", m, err)
		}

		if !maps.Equal(m.Meta, want) {
			t.Fatalf("meta = %v, want %v", m.Meta, want)
		}

		return m
	}

	m := pop()
	if err := d.Release(ctx, m); err != nil {
		t.Fatal(err)
	}

	m = pop()

	fs, ok := d.(queue.FailedStore)
	if !ok {
		if err := d.Ack(ctx, m); err != nil {
			t.Fatal(err)
		}

		return
	}

	if err := d.Fail(ctx, m); err != nil {
		t.Fatal(err)
	}

	failed, err := fs.Failed(ctx)
	if err != nil || len(failed) != 1 || !maps.Equal(failed[0].Meta, want) {
		t.Fatalf("failed = %+v, %v, want the meta", failed, err)
	}

	if n, err := fs.Retry(ctx, "queuetest-meta"); n != 1 || err != nil {
		t.Fatalf("retry = %d, %v", n, err)
	}

	if err := d.Ack(ctx, pop()); err != nil {
		t.Fatal(err)
	}
}
