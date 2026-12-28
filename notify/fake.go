package notify

import (
	"context"
	"slices"
	"sync"

	"github.com/AlexGalhardo/vukem/database"
)

// Recorded is one notification captured by [Fake].
type Recorded struct {
	UserID       string
	Stored       Stored
	Notification Notification
}

// Fake records sent notifications in memory for tests. Attach it to a
// [*Notifier] with [Notifier.RecordTo] or pass [Fake.Channel] as a channel.
// Read typed notifications with [Sent] and [SentTo]. Safe for concurrent use.
type Fake struct {
	mu      sync.Mutex
	records []Recorded
}

// NewFake returns an empty Fake recorder.
func NewFake() *Fake { return &Fake{} }

func (f *Fake) record(s Stored, n Notification) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.records = append(f.records, Recorded{
		UserID:       s.UserID,
		Stored:       s,
		Notification: n,
	})
}

// Channel returns a [Channel] that records notifications into f. Inside a
// [*database.Tx] (SendTx) it records only after the transaction commits,
// matching [Broadcast] and [Telegram].
func (f *Fake) Channel() Channel {
	return func(_ context.Context, ex database.Executor, s Stored, n Notification) error {
		if tx, ok := ex.(*database.Tx); ok {
			tx.AfterCommit(func(context.Context) { f.record(s, n) })
			return nil
		}

		f.record(s, n)

		return nil
	}
}

// Records returns a copy of all recorded notifications in order.
func (f *Fake) Records() []Recorded {
	f.mu.Lock()
	defer f.mu.Unlock()

	return slices.Clone(f.records)
}

// Reset forgets all recorded notifications.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.records = nil
}

// Sent returns the recorded notifications of type N, in order.
func Sent[N Notification](f *Fake) []N {
	recs := f.Records()

	var out []N

	for i := range recs {
		if v, ok := recs[i].Notification.(N); ok {
			out = append(out, v)
		}
	}

	return out
}

// SentTo returns the recorded notifications of type N sent to userID, in order.
func SentTo[N Notification](f *Fake, userID string) []N {
	recs := f.Records()

	var out []N

	for i := range recs {
		if recs[i].UserID != userID {
			continue
		}

		if v, ok := recs[i].Notification.(N); ok {
			out = append(out, v)
		}
	}

	return out
}
