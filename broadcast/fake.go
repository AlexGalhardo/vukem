package broadcast

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
)

// Fake records broadcast events and published messages in memory for tests.
// Pass it directly where a publisher is needed (such as notify.Broadcast),
// or attach it to a [*Server] with [Server.RecordTo]. Read typed events
// with [Dispatched]. Safe for concurrent use.
type Fake struct {
	mu       sync.Mutex
	messages []Message
	events   []Event
}

// NewFake returns an empty Fake recorder.
func NewFake() *Fake { return &Fake{} }

// Broadcast validates event and records it along with one [Message] per
// channel, using the same naming and payload rules as [Server.Broadcast].
func (f *Fake) Broadcast(_ context.Context, event Event) error {
	if event == nil {
		return errors.New("broadcast: nil event")
	}

	name := eventName(event)

	var payload any = event
	if p, ok := event.(payloader); ok {
		payload = p.BroadcastWith()
	}

	channels := event.Channels()
	if len(channels) == 0 {
		return fmt.Errorf("broadcast: %s has no channels", name)
	}

	data, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("broadcast: encode %s: %w", name, err)
	}

	var msgs []Message

	for _, ch := range channels {
		if !validChannel(ch) {
			return fmt.Errorf("broadcast: invalid channel %q", ch)
		}

		if !ValidName(name) || strings.HasPrefix(name, "presence:") {
			return fmt.Errorf("broadcast: invalid or reserved event name %q", name)
		}

		msgs = append(msgs, Message{Channel: ch, Event: name, Data: slices.Clone(data)})
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.events = append(f.events, event)
	f.messages = append(f.messages, msgs...)

	return nil
}

// Publish validates channel and event and records the JSON-encoded message.
// *Fake therefore satisfies notify.Publisher directly.
func (f *Fake) Publish(_ context.Context, channel, event string, data any) error {
	if !validChannel(channel) {
		return fmt.Errorf("broadcast: invalid channel %q", channel)
	}

	if !ValidName(event) || strings.HasPrefix(event, "presence:") {
		return fmt.Errorf("broadcast: invalid or reserved event name %q", event)
	}

	b, err := json.Marshal(data)
	if err != nil {
		return fmt.Errorf("broadcast: encode %s: %w", event, err)
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.messages = append(f.messages, Message{Channel: channel, Event: event, Data: b})

	return nil
}

// Messages returns a copy of every recorded message in order.
func (f *Fake) Messages() []Message {
	f.mu.Lock()
	defer f.mu.Unlock()

	out := make([]Message, len(f.messages))
	for i, m := range f.messages {
		out[i] = Message{Channel: m.Channel, Event: m.Event, Data: slices.Clone(m.Data)}
	}

	return out
}

// OnChannel returns the recorded messages sent to channel, in order.
func (f *Fake) OnChannel(channel string) []Message {
	msgs := f.Messages()

	var out []Message

	for _, m := range msgs {
		if m.Channel == channel {
			out = append(out, m)
		}
	}

	return out
}

// Reset clears all recorded events and messages.
func (f *Fake) Reset() {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.messages = nil
	f.events = nil
}

// Dispatched returns the recorded events of type E passed to Broadcast, in order.
func Dispatched[E Event](f *Fake) []E {
	f.mu.Lock()
	defer f.mu.Unlock()

	var out []E

	for _, e := range f.events {
		if v, ok := e.(E); ok {
			out = append(out, v)
		}
	}

	return out
}
