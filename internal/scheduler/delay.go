// Package scheduler implements the keystroke dynamics obfuscation engine:
// cryptographically random inter-event delay generation, monotonic FIFO event
// emission, stuck-key tracking, and emergency rescue chord detection.
package scheduler

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// Hard safety bounds and recommended defaults for per-event keystroke delays.
const (
	AbsoluteMinDelay = 0 * time.Millisecond
	AbsoluteMaxDelay = 500 * time.Millisecond

	// DefaultMinDelay and DefaultMaxDelay balance keystroke-dynamics entropy
	// against responsive everyday typing (mean 45ms, dwell/flight jitter +-60ms).
	DefaultMinDelay = 15 * time.Millisecond
	DefaultMaxDelay = 75 * time.Millisecond
)

// ValidateDelayRange ensures minDelay and maxDelay lie within safe bounds and
// satisfy minDelay <= maxDelay.
func ValidateDelayRange(minDelay, maxDelay time.Duration) error {
	if minDelay < AbsoluteMinDelay {
		return fmt.Errorf("min delay %v must be >= %v", minDelay, AbsoluteMinDelay)
	}
	if maxDelay > AbsoluteMaxDelay {
		return fmt.Errorf("max delay %v must be <= %v", maxDelay, AbsoluteMaxDelay)
	}
	if minDelay > maxDelay {
		return fmt.Errorf("min delay %v must be <= max delay %v", minDelay, maxDelay)
	}
	return nil
}

// RandomDelay produces cryptographically secure, unbiased uniform durations in
// [min, max] using a pre-allocated entropy buffer so the hot path performs
// zero heap allocations. The delay range can be updated atomically at runtime.
type RandomDelay struct {
	minNs atomic.Int64
	maxNs atomic.Int64

	mu     sync.Mutex
	reader io.Reader
	pool   [64]byte // Refilled 64 bytes at a time (8 uint64 samples per syscall).
	offset int
}

// NewRandomDelay constructs a RandomDelay backed by crypto/rand.Reader.
func NewRandomDelay(minDelay, maxDelay time.Duration) (*RandomDelay, error) {
	return NewRandomDelayWithReader(minDelay, maxDelay, rand.Reader)
}

// NewRandomDelayWithReader constructs a RandomDelay using a custom entropy source
// (useful for deterministic unit tests).
func NewRandomDelayWithReader(minDelay, maxDelay time.Duration, r io.Reader) (*RandomDelay, error) {
	if err := ValidateDelayRange(minDelay, maxDelay); err != nil {
		return nil, err
	}
	if r == nil {
		r = rand.Reader
	}
	d := &RandomDelay{
		reader: r,
		offset: 64, // Trigger initial fill on first Next() call.
	}
	d.minNs.Store(minDelay.Nanoseconds())
	d.maxNs.Store(maxDelay.Nanoseconds())
	return d, nil
}

// SetRange atomically updates the active [minDelay, maxDelay] bounds at runtime.
func (d *RandomDelay) SetRange(minDelay, maxDelay time.Duration) error {
	if err := ValidateDelayRange(minDelay, maxDelay); err != nil {
		return err
	}
	d.minNs.Store(minDelay.Nanoseconds())
	d.maxNs.Store(maxDelay.Nanoseconds())
	return nil
}

// Range returns the currently configured minimum and maximum delays.
func (d *RandomDelay) Range() (minDelay, maxDelay time.Duration) {
	return time.Duration(d.minNs.Load()), time.Duration(d.maxNs.Load())
}

// Next returns a cryptographically uniform random duration in [min, max]
// using rejection sampling to eliminate modulo bias.
func (d *RandomDelay) Next() time.Duration {
	minNs := d.minNs.Load()
	maxNs := d.maxNs.Load()
	if maxNs <= minNs {
		return time.Duration(minNs)
	}

	span := uint64(maxNs - minNs)
	if span == math.MaxUint64 {
		return time.Duration(minNs)
	}
	bound := span + 1 // inclusive range [0, span]
	// Largest multiple of bound that fits in uint64 to avoid modulo bias.
	limit := math.MaxUint64 - (math.MaxUint64 % bound)

	d.mu.Lock()
	defer d.mu.Unlock()

	for {
		v, ok := d.nextUint64Locked()
		if !ok {
			// Fallback if the entropy reader fails: return midpoint of range.
			return time.Duration(minNs + int64(span/2))
		}
		if v < limit {
			return time.Duration(minNs + int64(v%bound))
		}
	}
}

func (d *RandomDelay) nextUint64Locked() (uint64, bool) {
	if d.offset+8 > len(d.pool) {
		if _, err := io.ReadFull(d.reader, d.pool[:]); err != nil {
			return 0, false
		}
		d.offset = 0
	}
	v := binary.LittleEndian.Uint64(d.pool[d.offset : d.offset+8])
	d.offset += 8
	return v, true
}
