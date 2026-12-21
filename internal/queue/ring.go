// Package queue provides a fixed-capacity, zero-allocation FIFO ring buffer
// designed for bounded-memory keyboard event queueing.
package queue

import (
	"sync"
	"time"
)

// DefaultCapacity is the default number of queued key events (~8 KiB total).
const DefaultCapacity = 256

// MinCapacity is the smallest supported ring buffer capacity.
const MinCapacity = 32

// QueuedEvent represents a blocked keyboard event waiting in the FIFO queue
// before being emitted to the virtual keyboard after its randomized delay.
type QueuedEvent struct {
	Code      uint16
	Value     int32
	ArrivedAt time.Time
}

// RingBuffer is a concurrency-safe, fixed-capacity FIFO queue that allocates
// its backing array once at initialization and performs zero heap allocations
// on Push and Pop.
//
// To guarantee that key-release events (Value == 0) are never lost during heavy
// bursts—which would otherwise leave keys stuck pressed—the buffer reserves a
// small release headroom at the top of its capacity exclusively for releases.
type RingBuffer struct {
	mu              sync.Mutex
	items           []QueuedEvent
	head            int
	tail            int
	count           int
	releaseHeadroom int
	closed          bool
	dropped         uint64
	notify          chan struct{}
}

// NewRingBuffer allocates a fixed-capacity FIFO ring buffer.
func NewRingBuffer(capacity int) *RingBuffer {
	if capacity < MinCapacity {
		capacity = MinCapacity
	}
	headroom := capacity / 8
	if headroom < 4 {
		headroom = 4
	}
	if headroom > 16 {
		headroom = 16
	}
	return &RingBuffer{
		items:           make([]QueuedEvent, capacity),
		releaseHeadroom: headroom,
		notify:          make(chan struct{}, 1),
	}
}

// Push enqueues ev in FIFO order with zero heap allocations.
// It returns false if the queue is closed or full (accounting for release
// headroom on non-release events).
func (r *RingBuffer) Push(ev QueuedEvent) bool {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return false
	}

	limit := len(r.items)
	if ev.Value != 0 {
		// Reserve top slots exclusively for key-release events to avoid stuck keys.
		limit -= r.releaseHeadroom
	}
	if r.count >= limit {
		r.dropped++
		r.mu.Unlock()
		return false
	}

	r.items[r.tail] = ev
	r.tail++
	if r.tail == len(r.items) {
		r.tail = 0
	}
	r.count++
	r.mu.Unlock()

	select {
	case r.notify <- struct{}{}:
	default:
	}
	return true
}

// Pop removes and returns the oldest event in FIFO order with zero allocations.
func (r *RingBuffer) Pop() (QueuedEvent, bool) {
	r.mu.Lock()
	if r.count == 0 {
		r.mu.Unlock()
		return QueuedEvent{}, false
	}

	ev := r.items[r.head]
	r.head++
	if r.head == len(r.items) {
		r.head = 0
	}
	r.count--
	r.mu.Unlock()
	return ev, true
}

// Notify returns a channel signaled whenever new events are pushed or the
// queue is closed.
func (r *RingBuffer) Notify() <-chan struct{} {
	return r.notify
}

// Close prevents further pushes and wakes any waiting consumer.
func (r *RingBuffer) Close() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()

	select {
	case r.notify <- struct{}{}:
	default:
	}
}

// Closed reports whether Close has been called.
func (r *RingBuffer) Closed() bool {
	r.mu.Lock()
	c := r.closed
	r.mu.Unlock()
	return c
}

// Len returns the current number of queued events.
func (r *RingBuffer) Len() int {
	r.mu.Lock()
	n := r.count
	r.mu.Unlock()
	return n
}

// Cap returns the fixed capacity of the ring buffer.
func (r *RingBuffer) Cap() int {
	return len(r.items)
}

// Dropped returns the cumulative count of events rejected due to overflow.
func (r *RingBuffer) Dropped() uint64 {
	r.mu.Lock()
	d := r.dropped
	r.mu.Unlock()
	return d
}
