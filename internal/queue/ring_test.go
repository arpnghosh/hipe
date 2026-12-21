package queue

import (
	"sync"
	"testing"
	"time"
)

func TestRingBufferFIFOWrapAround(t *testing.T) {
	rb := NewRingBuffer(MinCapacity)
	if rb.Cap() != MinCapacity {
		t.Fatalf("Cap() = %d, want %d", rb.Cap(), MinCapacity)
	}

	// Push and pop across multiple full wrap-arounds.
	now := time.Now()
	for round := 0; round < 5; round++ {
		for i := 0; i < 20; i++ {
			code := uint16(round*20 + i + 1)
			if !rb.Push(QueuedEvent{Code: code, Value: 1, ArrivedAt: now}) {
				t.Fatalf("round %d push %d unexpectedly failed", round, i)
			}
		}
		for i := 0; i < 20; i++ {
			want := uint16(round*20 + i + 1)
			ev, ok := rb.Pop()
			if !ok {
				t.Fatalf("round %d pop %d unexpectedly empty", round, i)
			}
			if ev.Code != want {
				t.Fatalf("FIFO order broken: got %d, want %d", ev.Code, want)
			}
		}
		if rb.Len() != 0 {
			t.Fatalf("expected empty queue, got Len() = %d", rb.Len())
		}
	}
}

func TestRingBufferReleaseHeadroomPreventsStuckKeys(t *testing.T) {
	rb := NewRingBuffer(32)
	now := time.Now()

	// Fill with KeyPress (Value=1) until rejected by release headroom.
	presses := 0
	for i := 0; i < 40; i++ {
		if rb.Push(QueuedEvent{Code: uint16(i + 1), Value: 1, ArrivedAt: now}) {
			presses++
		}
	}
	if presses >= rb.Cap() {
		t.Fatalf("expected presses (%d) to leave release headroom below cap (%d)", presses, rb.Cap())
	}
	if rb.Dropped() == 0 {
		t.Fatal("expected dropped counter > 0 after overflow")
	}

	// KeyRelease (Value=0) MUST still be accepted into the reserved headroom!
	releasesAccepted := 0
	for rb.Push(QueuedEvent{Code: 30, Value: 0, ArrivedAt: now}) {
		releasesAccepted++
	}
	if releasesAccepted == 0 {
		t.Fatal("expected release events to be accepted into reserved headroom")
	}
	if rb.Len() != rb.Cap() {
		t.Fatalf("expected buffer completely filled to cap=%d, got %d", rb.Cap(), rb.Len())
	}
}

func TestRingBufferCloseSemantics(t *testing.T) {
	rb := NewRingBuffer(32)
	if !rb.Push(QueuedEvent{Code: 30, Value: 1}) {
		t.Fatal("Push before Close failed")
	}
	rb.Close()
	if !rb.Closed() {
		t.Fatal("Closed() = false after Close()")
	}
	if rb.Push(QueuedEvent{Code: 30, Value: 0}) {
		t.Fatal("Push after Close should fail")
	}
	// Existing buffered items remain poppable.
	ev, ok := rb.Pop()
	if !ok || ev.Code != 30 {
		t.Fatalf("Pop after Close = (%+v, %v), want code 30", ev, ok)
	}
	if _, ok := rb.Pop(); ok {
		t.Fatal("expected empty queue after draining")
	}
}

func TestRingBufferConcurrency(t *testing.T) {
	rb := NewRingBuffer(128)
	const total = 1000

	var wg sync.WaitGroup
	wg.Add(1)
	received := make([]uint16, 0, total)
	go func() {
		defer wg.Done()
		for {
			if ev, ok := rb.Pop(); ok {
				received = append(received, ev.Code)
				continue
			}
			if rb.Closed() {
				return
			}
			<-rb.Notify()
		}
	}()

	for i := 1; i <= total; i++ {
		for !rb.Push(QueuedEvent{Code: uint16(i), Value: 0}) {
			time.Sleep(time.Microsecond)
		}
	}
	rb.Close()
	wg.Wait()

	if len(received) != total {
		t.Fatalf("received %d items, want %d", len(received), total)
	}
	for i, code := range received {
		if code != uint16(i+1) {
			t.Fatalf("out of order at index %d: got %d, want %d", i, code, i+1)
		}
	}
}

func TestRingBufferZeroAllocs(t *testing.T) {
	rb := NewRingBuffer(64)
	ev := QueuedEvent{Code: 30, Value: 1}
	allocs := testing.AllocsPerRun(1000, func() {
		rb.Push(ev)
		_, _ = rb.Pop()
	})
	if allocs != 0 {
		t.Fatalf("Push/Pop allocs = %v, want 0", allocs)
	}
}

func BenchmarkRingBufferPushPop(b *testing.B) {
	rb := NewRingBuffer(DefaultCapacity)
	ev := QueuedEvent{Code: 30, Value: 1}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rb.Push(ev)
		_, _ = rb.Pop()
	}
}
