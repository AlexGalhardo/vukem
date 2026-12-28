package queue

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/AlexGalhardo/vukem/database"
)

// Memory keeps messages in process: jobs are lost on restart. Use it for
// tests and single-process apps that can afford that.
type Memory struct {
	now func() time.Time

	mu       sync.Mutex
	ready    []*Message
	reserved map[string]*Message
	failed   []Message
	batches  map[string]*memoryBatch
}

// NewMemory returns an empty in-memory driver.
func NewMemory() *Memory {
	return &Memory{now: time.Now, reserved: map[string]*Message{}}
}

// SetClock sets the clock Pop compares availability with (default
// time.Now); it implements Clock.
func (d *Memory) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}

	d.mu.Lock()
	d.now = now
	d.mu.Unlock()
}

// SupportsUnique implements Uniquer.
func (*Memory) SupportsUnique() bool { return true }

// Push implements Driver.
func (d *Memory) Push(_ context.Context, m *Message) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if strings.HasPrefix(m.ID, "u:") {
		if _, running := d.reserved[m.ID]; running ||
			slices.ContainsFunc(d.ready, func(r *Message) bool { return r.ID == m.ID }) {
			return ErrDuplicate
		}
	}

	cp := *m
	d.ready = append(d.ready, &cp)

	return nil
}

// PushDebounced implements Debouncer; ex is ignored.
func (d *Memory) PushDebounced(_ context.Context, _ database.Executor, m *Message, maxWait time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	ids := slotIDs(m.ID)

	if i := slices.IndexFunc(d.ready, func(r *Message) bool { return slices.Contains(ids, r.ID) }); i >= 0 {
		m.ID = d.ready[i].ID
		cp := *m

		// A job that has not started keeps its creation time, which bounds
		// the pushing back; one waiting for a retry starts over.
		if d.ready[i].Attempts == 0 {
			cp.CreatedAt = d.ready[i].CreatedAt
			if last := cp.CreatedAt.Add(maxWait); cp.AvailableAt.After(last) {
				cp.AvailableAt = last
			}
		}

		d.ready[i] = &cp

		return nil
	}

	if i := slices.IndexFunc(ids, func(id string) bool { _, running := d.reserved[id]; return !running }); i >= 0 {
		m.ID = ids[i]
	} else {
		m.ID = newID()
	}

	cp := *m
	d.ready = append(d.ready, &cp)

	return nil
}

// Pop implements Driver: the earliest available message of the first
// queue in queues that has one.
func (d *Memory) Pop(_ context.Context, queues []string) (*Message, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	now := d.now()

	for _, name := range queues {
		best := -1

		for i, m := range d.ready {
			if m.Queue != name || m.AvailableAt.After(now) {
				continue
			}

			if best < 0 || m.AvailableAt.Before(d.ready[best].AvailableAt) {
				best = i
			}
		}

		if best >= 0 {
			m := d.ready[best]
			d.ready = slices.Delete(d.ready, best, best+1)
			d.reserved[m.ID] = m
			cp := *m

			return &cp, nil
		}
	}

	return nil, nil
}

// Ack implements Driver.
func (d *Memory) Ack(_ context.Context, m *Message) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.reserved, m.ID)

	return nil
}

// Release implements Driver.
func (d *Memory) Release(_ context.Context, m *Message) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.reserved, m.ID)

	cp := *m
	d.ready = append(d.ready, &cp)

	return nil
}

// Fail implements Driver.
func (d *Memory) Fail(_ context.Context, m *Message) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.reserved, m.ID)
	d.failed = append(d.failed, *m)

	return nil
}

// AckAndPush implements Chainer.
func (d *Memory) AckAndPush(_ context.Context, m *Message, next []*Message) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.reserved, m.ID)
	d.add(next)

	return nil
}

// FailAndPush implements Chainer.
func (d *Memory) FailAndPush(_ context.Context, m *Message, next []*Message) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	delete(d.reserved, m.ID)
	d.failed = append(d.failed, *m)
	d.add(next)

	return nil
}

// add stores copies of ms; d.mu is held.
func (d *Memory) add(ms []*Message) {
	for _, m := range ms {
		cp := *m
		d.ready = append(d.ready, &cp)
	}
}

// Pending returns the number of waiting (including delayed) messages.
func (d *Memory) Pending() int {
	d.mu.Lock()
	defer d.mu.Unlock()

	return len(d.ready)
}

// Failed returns the failed messages.
func (d *Memory) Failed() []Message {
	d.mu.Lock()
	defer d.mu.Unlock()

	return slices.Clone(d.failed)
}
