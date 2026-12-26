// Package notify provides the non-blocking in-process EventBus, SQLite-backed
// OutboxWorker with deduplication and upsert resolution, and outbound NotificationSinks
// (Webhook HMAC-SHA256, WebPush, and Desktop).
package notify

import (
	"sync"
	"sync/atomic"
)

// DefaultSubscriberBuffer is the default per-subscriber EventBus channel capacity.
const DefaultSubscriberBuffer = 64

// Event represents a session, flow, or system event broadcast over EventBus.
type Event struct {
	Seq       int64  `json:"seq"`
	SessionID string `json:"session_id"`
	TurnSeq   int    `json:"turn_seq"`
	Layer     int    `json:"layer"`
	Kind      string `json:"kind"`
	Summary   string `json:"summary"`
	Payload   string `json:"payload,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

// Subscription receives events from EventBus until closed or evicted for being slow.
type Subscription struct {
	bus     *EventBus
	id      uint64
	ch      chan Event
	closed  bool
	evicted atomic.Bool
}

// C returns the read-only event channel for this subscription.
func (s *Subscription) C() <-chan Event {
	return s.ch
}

// Evicted reports whether the subscriber was dropped because its buffer filled up.
func (s *Subscription) Evicted() bool {
	return s.evicted.Load()
}

// Close unsubscribes and closes the subscription channel. Safe to call multiple times.
func (s *Subscription) Close() {
	s.bus.unsubscribe(s)
}

// EventBus is a non-blocking, goroutine-free in-process pub/sub bus that evicts
// slow subscribers instead of blocking Publish.
type EventBus struct {
	mu           sync.Mutex
	nextID       uint64
	defaultBuf   int
	subs         map[uint64]*Subscription
	evictedCount atomic.Int64
}

// NewEventBus constructs an EventBus with the given default subscriber buffer size.
func NewEventBus(defaultBuf int) *EventBus {
	if defaultBuf <= 0 {
		defaultBuf = DefaultSubscriberBuffer
	}
	return &EventBus{
		defaultBuf: defaultBuf,
		subs:       make(map[uint64]*Subscription),
	}
}

// Subscribe registers a new subscriber with bufferSize (defaults when <= 0).
func (b *EventBus) Subscribe(bufferSize int) *Subscription {
	if bufferSize <= 0 {
		bufferSize = b.defaultBuf
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.nextID++
	sub := &Subscription{
		bus: b,
		id:  b.nextID,
		ch:  make(chan Event, bufferSize),
	}
	b.subs[sub.id] = sub
	return sub
}

func (b *EventBus) unsubscribe(sub *Subscription) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if sub.closed {
		return
	}
	sub.closed = true
	delete(b.subs, sub.id)
	close(sub.ch)
}

// Publish delivers ev to every active subscriber without blocking.
// Any subscriber whose buffer is full is immediately evicted and its channel closed.
func (b *EventBus) Publish(ev Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, sub := range b.subs {
		if sub.closed {
			delete(b.subs, id)
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			sub.evicted.Store(true)
			sub.closed = true
			delete(b.subs, id)
			close(sub.ch)
			b.evictedCount.Add(1)
		}
	}
}

// PublishEphemeral delivers ev to every non-closed subscriber only when its buffer
// occupancy is strictly below 75% (len(ch) < (cap(ch)*3)/4). When a subscriber is
// at or above 75% full, ev is dropped silently without evicting or closing the subscriber.
func (b *EventBus) PublishEphemeral(ev Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for id, sub := range b.subs {
		if sub.closed {
			delete(b.subs, id)
			continue
		}
		if len(sub.ch) >= (cap(sub.ch)*3)/4 {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
		}
	}
}

// SubscriberCount returns the current number of active subscribers.
func (b *EventBus) SubscriberCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.subs)
}

// EvictedCount returns the total number of subscribers evicted due to slow reads.
func (b *EventBus) EvictedCount() int64 {
	return b.evictedCount.Load()
}
