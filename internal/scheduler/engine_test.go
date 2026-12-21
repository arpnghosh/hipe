//go:build linux

package scheduler

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/arpnghosh/hipe/internal/linuxinput"
	"github.com/arpnghosh/hipe/internal/queue"
)

type recordedEvent struct {
	code      uint16
	value     int32
	emittedAt time.Time
}

type mockSink struct {
	mu     sync.Mutex
	events []recordedEvent
}

func (m *mockSink) EmitKey(code uint16, value int32) error {
	m.mu.Lock()
	m.events = append(m.events, recordedEvent{
		code:      code,
		value:     value,
		emittedAt: time.Now(),
	})
	m.mu.Unlock()
	return nil
}

func (m *mockSink) snapshot() []recordedEvent {
	m.mu.Lock()
	defer m.mu.Unlock()
	cp := make([]recordedEvent, len(m.events))
	copy(cp, m.events)
	return cp
}

func TestValidateDelayRange(t *testing.T) {
	tests := []struct {
		name    string
		min     time.Duration
		max     time.Duration
		wantErr bool
	}{
		{"valid default", DefaultMinDelay, DefaultMaxDelay, false},
		{"fixed zero", 0, 0, false},
		{"fixed non-zero", 40 * time.Millisecond, 40 * time.Millisecond, false},
		{"max boundary", 0, AbsoluteMaxDelay, false},
		{"negative min", -1 * time.Millisecond, 10 * time.Millisecond, true},
		{"exceeds max bound", 10 * time.Millisecond, AbsoluteMaxDelay + time.Millisecond, true},
		{"min greater than max", 50 * time.Millisecond, 20 * time.Millisecond, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateDelayRange(tc.min, tc.max)
			if (err != nil) != tc.wantErr {
				t.Errorf("ValidateDelayRange(%v, %v) err = %v, wantErr=%v", tc.min, tc.max, err, tc.wantErr)
			}
		})
	}
}

func TestRandomDelayBoundsAndDistribution(t *testing.T) {
	minD := 10 * time.Millisecond
	maxD := 50 * time.Millisecond
	gen, err := NewRandomDelay(minD, maxD)
	if err != nil {
		t.Fatalf("NewRandomDelay: %v", err)
	}

	const samples = 5000
	var sum float64
	for i := 0; i < samples; i++ {
		d := gen.Next()
		if d < minD || d > maxD {
			t.Fatalf("sample %v out of bounds [%v, %v]", d, minD, maxD)
		}
		sum += float64(d)
	}

	mean := sum / samples
	expectedMean := float64(minD+maxD) / 2.0
	if math.Abs(mean-expectedMean) > float64(2*time.Millisecond) {
		t.Errorf("mean = %v, want within 2ms of %v", time.Duration(mean), time.Duration(expectedMean))
	}

	// Dynamic runtime adjustment to fixed delay.
	fixed := 25 * time.Millisecond
	if err := gen.SetRange(fixed, fixed); err != nil {
		t.Fatalf("SetRange: %v", err)
	}
	if got := gen.Next(); got != fixed {
		t.Fatalf("fixed Next() = %v, want %v", got, fixed)
	}
}

func TestRandomDelayZeroAllocs(t *testing.T) {
	gen, err := NewRandomDelay(10*time.Millisecond, 50*time.Millisecond)
	if err != nil {
		t.Fatalf("NewRandomDelay: %v", err)
	}
	// Warm initial entropy pool fill, then verify steady-state allocations.
	_ = gen.Next()
	allocs := testing.AllocsPerRun(500, func() {
		_ = gen.Next()
	})
	if allocs != 0 {
		t.Fatalf("RandomDelay.Next allocs = %v, want 0", allocs)
	}
}

func TestEngineFIFOOrderingAndDelayObfuscation(t *testing.T) {
	minD := 4 * time.Millisecond
	maxD := 14 * time.Millisecond
	gen, err := NewRandomDelay(minD, maxD)
	if err != nil {
		t.Fatalf("NewRandomDelay: %v", err)
	}

	rb := queue.NewRingBuffer(64)
	sink := &mockSink{}
	eng := NewEngine(Options{
		Queue: rb,
		Delay: gen,
		Sink:  sink,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- eng.Run(ctx)
	}()

	// Simulate chorded Shift+A followed by B and C.
	seq := []struct {
		code  uint16
		value int32
	}{
		{linuxinput.KeyLeftShift, linuxinput.KeyPress},
		{linuxinput.KeyA, linuxinput.KeyPress},
		{linuxinput.KeyA, linuxinput.KeyRelease},
		{linuxinput.KeyLeftShift, linuxinput.KeyRelease},
		{linuxinput.KeyB, linuxinput.KeyPress},
		{linuxinput.KeyB, linuxinput.KeyRelease},
		{linuxinput.KeyC, linuxinput.KeyPress},
		{linuxinput.KeyC, linuxinput.KeyRelease},
	}

	start := time.Now()
	for _, s := range seq {
		if !eng.Enqueue(s.code, s.value) {
			t.Fatalf("Enqueue(%d, %d) returned false", s.code, s.value)
		}
	}
	rb.Close()

	if err := <-done; err != nil {
		t.Fatalf("Engine.Run returned error: %v", err)
	}

	got := sink.snapshot()
	if len(got) != len(seq) {
		t.Fatalf("emitted %d events, want %d", len(got), len(seq))
	}

	// Verify strict FIFO ordering and minimum per-event spacing.
	for i, want := range seq {
		if got[i].code != want.code || got[i].value != want.value {
			t.Fatalf("event[%d] = (%d,%d), want (%d,%d)", i, got[i].code, got[i].value, want.code, want.value)
		}
		if i == 0 {
			if delta := got[0].emittedAt.Sub(start); delta < minD-time.Millisecond {
				t.Errorf("first event emitted too early: %v < %v", delta, minD)
			}
		} else {
			delta := got[i].emittedAt.Sub(got[i-1].emittedAt)
			if delta < minD-time.Millisecond {
				t.Errorf("inter-event spacing[%d] = %v < min %v", i, delta, minD)
			}
		}
	}

	// Verify inter-event intervals are non-constant (randomized cadence).
	var minGap, maxGap time.Duration
	for i := 1; i < len(got); i++ {
		gap := got[i].emittedAt.Sub(got[i-1].emittedAt)
		if i == 1 || gap < minGap {
			minGap = gap
		}
		if gap > maxGap {
			maxGap = gap
		}
	}
	if maxGap-minGap < 500*time.Microsecond {
		t.Errorf("expected randomized spacing variance, got minGap=%v maxGap=%v", minGap, maxGap)
	}
}

func TestEngineRepeatFiltering(t *testing.T) {
	gen, _ := NewRandomDelay(0, 0)
	sink := &mockSink{}
	rb := queue.NewRingBuffer(32)
	eng := NewEngine(Options{
		Queue:          rb,
		Delay:          gen,
		Sink:           sink,
		ForwardRepeats: false,
	})

	if eng.Enqueue(linuxinput.KeyA, linuxinput.KeyRepeat) {
		t.Fatal("expected KeyRepeat to be filtered when ForwardRepeats=false")
	}
	if eng.Stats().FilteredRepeats != 1 {
		t.Fatalf("FilteredRepeats = %d, want 1", eng.Stats().FilteredRepeats)
	}

	eng.SetForwardRepeats(true)
	if !eng.Enqueue(linuxinput.KeyA, linuxinput.KeyRepeat) {
		t.Fatal("expected KeyRepeat to be accepted when ForwardRepeats=true")
	}
}

func TestEngineReleasesStuckKeysOnCancel(t *testing.T) {
	gen, _ := NewRandomDelay(0, 0)
	sink := &mockSink{}
	rb := queue.NewRingBuffer(32)
	eng := NewEngine(Options{
		Queue: rb,
		Delay: gen,
		Sink:  sink,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- eng.Run(ctx)
	}()

	// Press two keys without releasing them.
	eng.Enqueue(linuxinput.KeyLeftCtrl, linuxinput.KeyPress)
	eng.Enqueue(linuxinput.KeyA, linuxinput.KeyPress)

	// Wait until both presses are emitted to the virtual sink.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if len(sink.snapshot()) >= 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}

	// Cancel abruptly: Engine.Run MUST release all held virtual keys.
	cancel()
	<-done

	got := sink.snapshot()
	released := make(map[uint16]bool)
	for _, ev := range got {
		if ev.value == linuxinput.KeyRelease {
			released[ev.code] = true
		}
	}
	if !released[linuxinput.KeyLeftCtrl] || !released[linuxinput.KeyA] {
		t.Fatalf("expected synthetic releases for stuck keys, got events: %+v", got)
	}
}

func TestEngineRescueChordTriggersImmediately(t *testing.T) {
	gen, _ := NewRandomDelay(200*time.Millisecond, 300*time.Millisecond)
	sink := &mockSink{}
	rb := queue.NewRingBuffer(32)

	rescued := make(chan struct{}, 1)
	eng := NewEngine(Options{
		Queue: rb,
		Delay: gen,
		Sink:  sink,
		RescueKeys: []uint16{
			linuxinput.KeyLeftShift,
			linuxinput.KeyRightShift,
			linuxinput.KeyEsc,
		},
		OnRescue: func() {
			rescued <- struct{}{}
		},
	})

	eng.Enqueue(linuxinput.KeyLeftShift, linuxinput.KeyPress)
	eng.Enqueue(linuxinput.KeyRightShift, linuxinput.KeyPress)
	select {
	case <-rescued:
		t.Fatal("rescue triggered prematurely with only 2 of 3 keys")
	default:
	}

	// Pressing final chord key must trigger rescue synchronously.
	eng.Enqueue(linuxinput.KeyEsc, linuxinput.KeyPress)
	select {
	case <-rescued:
	default:
		t.Fatal("expected rescue callback to fire on full chord")
	}
}

func TestEngineEnqueueZeroAllocs(t *testing.T) {
	gen, _ := NewRandomDelay(10*time.Millisecond, 20*time.Millisecond)
	rb := queue.NewRingBuffer(64)
	eng := NewEngine(Options{
		Queue: rb,
		Delay: gen,
		Sink:  &mockSink{},
		RescueKeys: []uint16{
			linuxinput.KeyLeftShift,
			linuxinput.KeyRightShift,
			linuxinput.KeyEsc,
		},
	})

	allocs := testing.AllocsPerRun(500, func() {
		eng.Enqueue(linuxinput.KeyA, linuxinput.KeyPress)
		_, _ = rb.Pop()
		eng.Enqueue(linuxinput.KeyA, linuxinput.KeyRelease)
		_, _ = rb.Pop()
	})
	if allocs != 0 {
		t.Fatalf("Engine.Enqueue allocs = %v, want 0", allocs)
	}
}

func BenchmarkRandomDelayNext(b *testing.B) {
	gen, _ := NewRandomDelay(DefaultMinDelay, DefaultMaxDelay)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = gen.Next()
	}
}

func BenchmarkEngineEnqueue(b *testing.B) {
	gen, _ := NewRandomDelay(DefaultMinDelay, DefaultMaxDelay)
	rb := queue.NewRingBuffer(queue.DefaultCapacity)
	eng := NewEngine(Options{Queue: rb, Delay: gen, Sink: &mockSink{}})
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		eng.Enqueue(linuxinput.KeyA, linuxinput.KeyPress)
		_, _ = rb.Pop()
	}
}
