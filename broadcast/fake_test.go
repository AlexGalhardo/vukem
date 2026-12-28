package broadcast_test

import (
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/broadcast"
)

func TestFakeBroadcastPublishAndDispatched(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	fake := broadcast.NewFake()

	if err := fake.Broadcast(ctx, PostPublished{ID: 1, Title: "Hello"}); err != nil {
		t.Fatal(err)
	}

	if err := fake.Broadcast(ctx, secretUpdated{Owner: "u7", Secret: "topsecret"}); err != nil {
		t.Fatal(err)
	}

	if err := fake.Publish(ctx, "alerts", "system.down", map[string]int{"code": 503}); err != nil {
		t.Fatal(err)
	}

	// Validation matches Server.
	if err := fake.Broadcast(ctx, nil); err == nil {
		t.Error("Broadcast(nil) = nil, want error")
	}

	if err := fake.Publish(ctx, "bad channel", "ev", nil); err == nil {
		t.Error("Publish(invalid channel) = nil, want error")
	}

	if err := fake.Publish(ctx, "alerts", "presence:here", nil); err == nil {
		t.Error("Publish(reserved event) = nil, want error")
	}

	if diff := cmp.Diff(
		[]PostPublished{{ID: 1, Title: "Hello"}},
		broadcast.Dispatched[PostPublished](fake),
	); diff != "" {
		t.Errorf("Dispatched[PostPublished] (-want +got):\n%s", diff)
	}

	if got := len(fake.Messages()); got != 3 {
		t.Fatalf("Messages() = %d, want 3", got)
	}

	userMsgs := fake.OnChannel("private-user.u7")
	if len(userMsgs) != 1 || userMsgs[0].Event != "secret.updated" || string(userMsgs[0].Data) != `{"owner":"u7"}` {
		t.Errorf("OnChannel(private-user.u7) = %+v", userMsgs)
	}

	fake.Reset()
	if len(fake.Messages()) != 0 || len(broadcast.Dispatched[PostPublished](fake)) != 0 {
		t.Error("Reset did not clear Fake")
	}
}

func TestFakeConcurrent(t *testing.T) {
	t.Parallel()

	fake := broadcast.NewFake()
	b := broadcast.New(broadcast.Config{})
	t.Cleanup(b.Close)
	b.RecordTo(fake)

	var wg sync.WaitGroup
	for i := range 24 {
		wg.Go(func() {
			if err := b.Broadcast(t.Context(), PostPublished{ID: i}); err != nil {
				t.Errorf("Broadcast = %v", err)
			}
		})
	}

	wg.Wait()

	if got := len(broadcast.Dispatched[PostPublished](fake)); got != 24 {
		t.Errorf("Dispatched = %d, want 24", got)
	}
}
