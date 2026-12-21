//go:build linux

package scheduler

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arpnghosh/hipe/internal/linuxinput"
	"github.com/arpnghosh/hipe/internal/queue"
)

// EventSink emits delayed key events to a virtual keyboard (e.g., uinput).
type EventSink interface {
	EmitKey(code uint16, value int32) error
}

// Stats captures lightweight operational counters for observability.
type Stats struct {
	Enqueued        uint64
	Emitted         uint64
	FilteredRepeats uint64
	Dropped         uint64
	EmitErrors      uint64
	QueueDepth      int
}

// Options configures a scheduler Engine.
type Options struct {
	Queue          *queue.RingBuffer
	Delay          *RandomDelay
	Sink           EventSink
	ForwardRepeats bool
	RescueKeys     []uint16
	OnRescue       func()
	Now            func() time.Time
}

// Engine sits between blocked physical keyboard events and the virtual uinput
// keyboard. Every accepted key event is queued in strict FIFO order and emitted
// after an independent cryptographically random delay from [min, max],
// obfuscating both dwell time (hold duration) and flight time (inter-key latency).
type Engine struct {
	queue          *queue.RingBuffer
	delay          *RandomDelay
	sink           EventSink
	forwardRepeats atomic.Bool
	rescueKeys     []uint16
	onRescue       func()
	nowFn          func() time.Time

	physMu      sync.Mutex
	physPressed [linuxinput.KeyBitBytes]byte

	virtMu      sync.Mutex
	virtPressed [linuxinput.KeyBitBytes]byte

	enqueued        atomic.Uint64
	emitted         atomic.Uint64
	filteredRepeats atomic.Uint64
	emitErrors      atomic.Uint64
	rescueTriggered atomic.Bool
}

// NewEngine constructs an Engine from opts.
func NewEngine(opts Options) *Engine {
	q := opts.Queue
	if q == nil {
		q = queue.NewRingBuffer(queue.DefaultCapacity)
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	var rescueCopy []uint16
	if len(opts.RescueKeys) > 0 {
		rescueCopy = make([]uint16, len(opts.RescueKeys))
		copy(rescueCopy, opts.RescueKeys)
	}

	e := &Engine{
		queue:      q,
		delay:      opts.Delay,
		sink:       opts.Sink,
		rescueKeys: rescueCopy,
		onRescue:   opts.OnRescue,
		nowFn:      nowFn,
	}
	e.forwardRepeats.Store(opts.ForwardRepeats)
	return e
}

// SetForwardRepeats atomically toggles forwarding of hardware repeat (value=2) events.
func (e *Engine) SetForwardRepeats(enabled bool) {
	e.forwardRepeats.Store(enabled)
}

// Delay returns the underlying RandomDelay so callers (e.g., SIGHUP reload) can
// update the delay bounds dynamically at runtime.
func (e *Engine) Delay() *RandomDelay {
	return e.delay
}

// Enqueue intercepts a raw EV_KEY event, checks for the emergency rescue chord,
// filters optional hardware autorepeats, and places the event in the FIFO queue.
// This method performs zero heap allocations on the hot path.
func (e *Engine) Enqueue(code uint16, value int32) bool {
	if code == linuxinput.KeyReserved || code > linuxinput.KeyMax {
		return false
	}
	if value < linuxinput.KeyRelease || value > linuxinput.KeyRepeat {
		return false
	}
	if value == linuxinput.KeyRepeat && !e.forwardRepeats.Load() {
		e.filteredRepeats.Add(1)
		return false
	}

	// Track physical key states for instant rescue-chord detection (bypasses
	// queued delay so the user can always abort immediately).
	triggerRescue := false
	e.physMu.Lock()
	switch value {
	case linuxinput.KeyPress:
		linuxinput.SetBit(e.physPressed[:], int(code))
		if len(e.rescueKeys) > 0 && !e.rescueTriggered.Load() {
			allHeld := true
			for _, rk := range e.rescueKeys {
				if !linuxinput.TestBit(e.physPressed[:], int(rk)) {
					allHeld = false
					break
				}
			}
			if allHeld {
				triggerRescue = e.rescueTriggered.CompareAndSwap(false, true)
			}
		}
	case linuxinput.KeyRelease:
		linuxinput.ClearBit(e.physPressed[:], int(code))
	}
	e.physMu.Unlock()

	if triggerRescue {
		if e.onRescue != nil {
			e.onRescue()
		}
		return false
	}

	ok := e.queue.Push(queue.QueuedEvent{
		Code:      code,
		Value:     value,
		ArrivedAt: e.nowFn(),
	})
	if ok {
		e.enqueued.Add(1)
	}
	return ok
}

// EnqueueReleaseAllPhysical synthesizes release events for every physically
// held key (e.g., when a USB keyboard is suddenly unplugged while keys are down).
func (e *Engine) EnqueueReleaseAllPhysical() {
	var snapshot [linuxinput.KeyBitBytes]byte
	e.physMu.Lock()
	snapshot = e.physPressed
	for i := range e.physPressed {
		e.physPressed[i] = 0
	}
	e.physMu.Unlock()

	now := e.nowFn()
	for code := 1; code <= int(linuxinput.KeyMax); code++ {
		if linuxinput.TestBit(snapshot[:], code) {
			if e.queue.Push(queue.QueuedEvent{
				Code:      uint16(code),
				Value:     linuxinput.KeyRelease,
				ArrivedAt: now,
			}) {
				e.enqueued.Add(1)
			}
		}
	}
}

// Run drains queued keyboard events in strict FIFO order, sleeping via a single
// reusable time.Timer for each randomized delay, and emits them through Sink.
// When ctx is cancelled or the queue is closed and drained, Run releases all
// currently pressed virtual keys before returning so no key is ever left stuck.
func (e *Engine) Run(ctx context.Context) error {
	defer e.ReleaseAllVirtualKeys()

	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
	defer timer.Stop()

	var lastEmit time.Time

	for {
		ev, ok := e.queue.Pop()
		if !ok {
			if e.queue.Closed() {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-e.queue.Notify():
				continue
			}
		}

		delay := e.delay.Next()
		base := ev.ArrivedAt
		if lastEmit.After(base) {
			base = lastEmit
		}
		target := base.Add(delay)

		if wait := target.Sub(e.nowFn()); wait > 0 {
			timer.Reset(wait)
			select {
			case <-timer.C:
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				return ctx.Err()
			}
		}

		if err := e.emit(ev.Code, ev.Value); err != nil {
			e.emitErrors.Add(1)
		}
		lastEmit = e.nowFn()
	}
}

func (e *Engine) emit(code uint16, value int32) error {
	err := e.sink.EmitKey(code, value)
	if err != nil {
		return err
	}
	e.emitted.Add(1)

	e.virtMu.Lock()
	switch value {
	case linuxinput.KeyPress:
		linuxinput.SetBit(e.virtPressed[:], int(code))
	case linuxinput.KeyRelease:
		linuxinput.ClearBit(e.virtPressed[:], int(code))
	}
	e.virtMu.Unlock()
	return nil
}

// ReleaseAllVirtualKeys emits synthetic KeyRelease (0) events for every key
// currently depressed on the virtual keyboard, guaranteeing clean teardown.
func (e *Engine) ReleaseAllVirtualKeys() {
	var snapshot [linuxinput.KeyBitBytes]byte
	e.virtMu.Lock()
	snapshot = e.virtPressed
	for i := range e.virtPressed {
		e.virtPressed[i] = 0
	}
	e.virtMu.Unlock()

	for code := 1; code <= int(linuxinput.KeyMax); code++ {
		if linuxinput.TestBit(snapshot[:], code) {
			_ = e.sink.EmitKey(uint16(code), linuxinput.KeyRelease)
		}
	}
}

// Stats returns a point-in-time snapshot of engine counters.
func (e *Engine) Stats() Stats {
	return Stats{
		Enqueued:        e.enqueued.Load(),
		Emitted:         e.emitted.Load(),
		FilteredRepeats: e.filteredRepeats.Load(),
		Dropped:         e.queue.Dropped(),
		EmitErrors:      e.emitErrors.Load(),
		QueueDepth:      e.queue.Len(),
	}
}
