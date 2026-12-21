//go:build linux

package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/arpnghosh/hipe/internal/config"
	"github.com/arpnghosh/hipe/internal/linuxinput"
	"github.com/arpnghosh/hipe/internal/queue"
	"github.com/arpnghosh/hipe/internal/scheduler"
)

func TestRunVersionAndCancelledContext(t *testing.T) {
	var buf bytes.Buffer
	if err := Run(context.Background(), []string{"-version"}, &buf); err != nil {
		t.Fatalf("Run(-version) error = %v", err)
	}
	if !strings.HasPrefix(buf.String(), "hipe ") {
		t.Errorf("unexpected version output: %q", buf.String())
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	buf.Reset()
	if err := Run(ctx, []string{"-config", ""}, &buf); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run(cancelled) error = %v, want context.Canceled", err)
	}
}

type recordingSink struct {
	mu     sync.Mutex
	events []linuxinput.InputEvent
}

func (s *recordingSink) EmitKey(code uint16, value int32) error {
	s.mu.Lock()
	s.events = append(s.events, linuxinput.InputEvent{
		Type:  linuxinput.EvKey,
		Code:  code,
		Value: value,
	})
	s.mu.Unlock()
	return nil
}

func (s *recordingSink) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.events)
}

func (s *recordingSink) snapshot() []linuxinput.InputEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]linuxinput.InputEvent, len(s.events))
	copy(cp, s.events)
	return cp
}

func TestRunFDLoopEndToEndWithEpollAndPipes(t *testing.T) {
	// Two independent Linux pipes simulate two grabbed physical keyboards.
	r1, w1, err := linuxinput.Pipe2(syscall.O_NONBLOCK | syscall.O_CLOEXEC)
	if err != nil {
		t.Fatalf("Pipe2(1): %v", err)
	}
	defer linuxinput.Close(r1)
	defer linuxinput.Close(w1)

	r2, w2, err := linuxinput.Pipe2(syscall.O_NONBLOCK | syscall.O_CLOEXEC)
	if err != nil {
		t.Fatalf("Pipe2(2): %v", err)
	}
	defer linuxinput.Close(r2)
	defer linuxinput.Close(w2)

	rb := queue.NewRingBuffer(64)
	delayGen, err := scheduler.NewRandomDelay(2*time.Millisecond, 6*time.Millisecond)
	if err != nil {
		t.Fatalf("NewRandomDelay: %v", err)
	}
	sink := &recordingSink{}
	eng := scheduler.NewEngine(scheduler.Options{
		Queue: rb,
		Delay: delayGen,
		Sink:  sink,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = eng.Run(ctx)
	}()
	go func() {
		defer wg.Done()
		_ = RunFDLoop(ctx, []int{r1, r2}, eng)
	}()

	// Write mixed EV_MSC, EV_KEY, EV_SYN events across both simulated keyboards.
	kbd1Events := []linuxinput.InputEvent{
		{Type: linuxinput.EvMsc, Code: 4, Value: 0x70004}, // ignored by engine
		{Type: linuxinput.EvKey, Code: linuxinput.KeyA, Value: linuxinput.KeyPress},
		{Type: linuxinput.EvSyn, Code: linuxinput.SynReport, Value: 0},
		{Type: linuxinput.EvKey, Code: linuxinput.KeyA, Value: linuxinput.KeyRelease},
		{Type: linuxinput.EvSyn, Code: linuxinput.SynReport, Value: 0},
	}
	kbd2Events := []linuxinput.InputEvent{
		{Type: linuxinput.EvKey, Code: linuxinput.KeyB, Value: linuxinput.KeyPress},
		{Type: linuxinput.EvKey, Code: linuxinput.KeyB, Value: linuxinput.KeyRepeat}, // filtered
		{Type: linuxinput.EvKey, Code: linuxinput.KeyB, Value: linuxinput.KeyRelease},
	}

	if err := linuxinput.WriteEvents(w1, kbd1Events); err != nil {
		t.Fatalf("WriteEvents(kbd1): %v", err)
	}
	if err := linuxinput.WriteEvents(w2, kbd2Events); err != nil {
		t.Fatalf("WriteEvents(kbd2): %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if sink.len() >= 4 {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}

	cancel()
	rb.Close()
	wg.Wait()

	got := sink.snapshot()
	if len(got) != 4 {
		t.Fatalf("emitted %d events (%+v), want 4", len(got), got)
	}
	if eng.Stats().FilteredRepeats != 1 {
		t.Errorf("FilteredRepeats = %d, want 1", eng.Stats().FilteredRepeats)
	}
}

func TestServiceLiveConfigReload(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "hipe.conf")
	if err := os.WriteFile(confPath, []byte("min_delay_ms = 10\nmax_delay_ms = 20\n"), 0o600); err != nil {
		t.Fatalf("write initial config: %v", err)
	}

	cfg := config.Default()
	cfg.ConfigPath = confPath
	cfg.MinDelay = 10 * time.Millisecond
	cfg.MaxDelay = 20 * time.Millisecond

	delayGen, err := scheduler.NewRandomDelay(cfg.MinDelay, cfg.MaxDelay)
	if err != nil {
		t.Fatalf("NewRandomDelay: %v", err)
	}

	var logs bytes.Buffer
	svc := NewService(cfg, &logs)
	svc.engine = scheduler.NewEngine(scheduler.Options{
		Queue: queue.NewRingBuffer(32),
		Delay: delayGen,
		Sink:  &recordingSink{},
	})

	// Update config file to valid new bounds and trigger reload.
	if err := os.WriteFile(confPath, []byte("min_delay_ms = 35\nmax_delay_ms = 85\nforward_repeats = true\n"), 0o600); err != nil {
		t.Fatalf("write updated config: %v", err)
	}
	svc.reloadConfig()

	minD, maxD := svc.engine.Delay().Range()
	if minD != 35*time.Millisecond || maxD != 85*time.Millisecond {
		t.Fatalf("after valid reload: range = (%v, %v), want (35ms, 85ms)", minD, maxD)
	}

	// Write invalid config (min > max) and verify old valid settings remain intact.
	if err := os.WriteFile(confPath, []byte("min_delay_ms = 200\nmax_delay_ms = 50\n"), 0o600); err != nil {
		t.Fatalf("write invalid config: %v", err)
	}
	svc.reloadConfig()

	minD, maxD = svc.engine.Delay().Range()
	if minD != 35*time.Millisecond || maxD != 85*time.Millisecond {
		t.Fatalf("invalid reload corrupted active range: got (%v, %v), want (35ms, 85ms)", minD, maxD)
	}
}
