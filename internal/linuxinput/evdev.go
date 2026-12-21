//go:build linux

package linuxinput

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"
	"unsafe"
)

// EvdevDevice represents an opened Linux /dev/input/eventX device accessed via
// raw Linux syscalls and ioctls.
type EvdevDevice struct {
	fd      int
	path    string
	name    string
	id      InputID
	evBits  [EvBitBytes]byte
	keyBits [KeyBitBytes]byte
	grabbed bool
	closed  bool
}

// OpenEvdev opens an evdev node in non-blocking read-only mode and queries its
// identity and supported event/key capabilities via ioctl(2).
func OpenEvdev(path string) (*EvdevDevice, error) {
	fd, err := Open(path, syscall.O_RDONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}

	dev := &EvdevDevice{
		fd:   fd,
		path: path,
	}

	var nameBuf [256]byte
	if n, err := IoctlBytes(fd, EVIOCGNAME(uintptr(len(nameBuf))), nameBuf[:]); err == nil && n > 0 {
		if n > len(nameBuf) {
			n = len(nameBuf)
		}
		dev.name = string(bytes.TrimRight(nameBuf[:n], "\x00"))
	}

	if err := Ioctl(fd, EVIOCGID, uintptr(unsafe.Pointer(&dev.id))); err != nil {
		_ = Close(fd)
		return nil, fmt.Errorf("EVIOCGID %s: %w", path, err)
	}

	if _, err := IoctlBytes(fd, EVIOCGBIT(0, uintptr(len(dev.evBits))), dev.evBits[:]); err != nil {
		_ = Close(fd)
		return nil, fmt.Errorf("EVIOCGBIT(0) %s: %w", path, err)
	}

	if TestBit(dev.evBits[:], int(EvKey)) {
		_, _ = IoctlBytes(fd, EVIOCGBIT(EvKey, uintptr(len(dev.keyBits))), dev.keyBits[:])
	}

	return dev, nil
}

// FD returns the underlying Linux file descriptor for epoll registration.
func (d *EvdevDevice) FD() int { return d.fd }

// Path returns the device node path (e.g., /dev/input/event3).
func (d *EvdevDevice) Path() string { return d.path }

// Name returns the kernel-reported device name.
func (d *EvdevDevice) Name() string { return d.name }

// ID returns the device's InputID.
func (d *EvdevDevice) ID() InputID { return d.id }

// KeyBits returns the device's supported EV_KEY capability bitmap.
func (d *EvdevDevice) KeyBits() []byte { return d.keyBits[:] }

// IsKeyboard reports whether this evdev device has the capabilities of a
// standard typing keyboard (and is not a mouse, power button, or lid switch).
func (d *EvdevDevice) IsKeyboard() bool {
	return IsKeyboardCaps(d.evBits[:], d.keyBits[:])
}

// IsKeyboardCaps evaluates raw EVIOCGBIT event and key bitmasks to determine
// whether a device is a typing keyboard.
func IsKeyboardCaps(evBits, keyBits []byte) bool {
	if !TestBit(evBits, int(EvKey)) {
		return false
	}
	// Require core alphanumeric and control typing keys so power buttons,
	// mice, headsets, and ACPI switches are never mistaken for keyboards.
	required := [...]uint16{
		KeyEsc, KeyQ, KeyW, KeyE, KeyR, KeyT, KeyY,
		KeyA, KeyZ, KeyEnter, KeySpace,
	}
	for _, k := range required {
		if !TestBit(keyBits, int(k)) {
			return false
		}
	}
	return true
}

// WaitKeysReleased polls EVIOCGKEY until no physical keys are currently held
// down on the device or until timeout/context expires. Calling this before
// Grab prevents the classic "stuck Enter key" race when starting from a shell.
func (d *EvdevDevice) WaitKeysReleased(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		return nil
	}
	deadline := time.Now().Add(timeout)
	var state [KeyBitBytes]byte
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	for {
		for i := range state {
			state[i] = 0
		}
		if _, err := IoctlBytes(d.fd, EVIOCGKEY(uintptr(len(state))), state[:]); err != nil {
			return fmt.Errorf("EVIOCGKEY %s: %w", d.path, err)
		}
		if !AnyBitSet(state[:]) {
			return nil
		}
		if time.Now().After(deadline) {
			return context.DeadlineExceeded
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Grab issues EVIOCGRAB(1) to exclusively claim the device, blocking raw key
// events from reaching any other consumer (X11, Wayland, TTY) directly.
func (d *EvdevDevice) Grab() error {
	if d.grabbed {
		return nil
	}
	if err := IoctlInt(d.fd, EVIOCGRAB, 1); err != nil {
		return fmt.Errorf("EVIOCGRAB(1) %s: %w", d.path, err)
	}
	d.grabbed = true
	return nil
}

// Ungrab issues EVIOCGRAB(0) to release exclusive control of the device.
func (d *EvdevDevice) Ungrab() error {
	if !d.grabbed {
		return nil
	}
	err := IoctlInt(d.fd, EVIOCGRAB, 0)
	d.grabbed = false
	if err != nil && !errors.Is(err, syscall.ENODEV) {
		return fmt.Errorf("EVIOCGRAB(0) %s: %w", d.path, err)
	}
	return nil
}

// ReadEvents reads available InputEvent records into dst with zero allocations.
func (d *EvdevDevice) ReadEvents(dst []InputEvent) (int, error) {
	return ReadEvents(d.fd, dst)
}

// Close releases any active grab and closes the file descriptor.
func (d *EvdevDevice) Close() error {
	if d.closed {
		return nil
	}
	d.closed = true
	ungrabErr := d.Ungrab()
	closeErr := Close(d.fd)
	if ungrabErr != nil {
		return ungrabErr
	}
	return closeErr
}
