//go:build linux

// Package linuxinput provides zero-dependency, low-allocation Linux input
// subsystem bindings (evdev and uinput) built directly on Linux syscalls and
// UAPI ioctl definitions from <linux/input.h> and <linux/uinput.h>.
package linuxinput

import (
	"syscall"
	"unsafe"
)

// Linux input event types from <linux/input-event-codes.h>.
const (
	EvSyn uint16 = 0x00
	EvKey uint16 = 0x01
	EvRel uint16 = 0x02
	EvAbs uint16 = 0x03
	EvMsc uint16 = 0x04
	EvSw  uint16 = 0x05
	EvLed uint16 = 0x11
	EvSnd uint16 = 0x12
	EvRep uint16 = 0x14
	EvFF  uint16 = 0x15
	EvMax uint16 = 0x1f
	EvCnt        = int(EvMax) + 1
)

// Synchronization event codes.
const (
	SynReport  uint16 = 0
	SynConfig  uint16 = 1
	SynMT      uint16 = 2
	SynDropped uint16 = 3
)

// Key event values for EvKey events.
const (
	KeyRelease int32 = 0
	KeyPress   int32 = 1
	KeyRepeat  int32 = 2
)

// Key and button code constants from <linux/input-event-codes.h>.
const (
	KeyReserved   uint16 = 0
	KeyEsc        uint16 = 1
	Key1          uint16 = 2
	Key2          uint16 = 3
	Key3          uint16 = 4
	Key4          uint16 = 5
	Key5          uint16 = 6
	Key6          uint16 = 7
	Key7          uint16 = 8
	Key8          uint16 = 9
	Key9          uint16 = 10
	Key0          uint16 = 11
	KeyBackspace  uint16 = 14
	KeyTab        uint16 = 15
	KeyQ          uint16 = 16
	KeyW          uint16 = 17
	KeyE          uint16 = 18
	KeyR          uint16 = 19
	KeyT          uint16 = 20
	KeyY          uint16 = 21
	KeyU          uint16 = 22
	KeyI          uint16 = 23
	KeyO          uint16 = 24
	KeyP          uint16 = 25
	KeyEnter      uint16 = 28
	KeyLeftCtrl   uint16 = 29
	KeyA          uint16 = 30
	KeyS          uint16 = 31
	KeyD          uint16 = 32
	KeyF          uint16 = 33
	KeyG          uint16 = 34
	KeyH          uint16 = 35
	KeyJ          uint16 = 36
	KeyK          uint16 = 37
	KeyL          uint16 = 38
	KeyLeftShift  uint16 = 42
	KeyZ          uint16 = 44
	KeyX          uint16 = 45
	KeyC          uint16 = 46
	KeyV          uint16 = 47
	KeyB          uint16 = 48
	KeyN          uint16 = 49
	KeyM          uint16 = 50
	KeyRightShift uint16 = 54
	KeyLeftAlt    uint16 = 56
	KeySpace      uint16 = 57
	KeyRightCtrl  uint16 = 97
	KeyRightAlt   uint16 = 100
	KeyLeftMeta   uint16 = 125
	KeyRightMeta  uint16 = 126
	BtnMisc       uint16 = 0x100
	BtnMouse      uint16 = 0x110
	KeyMax        uint16 = 0x2ff
	KeyCnt               = int(KeyMax) + 1
)

// Bus types from <linux/input.h>.
const (
	BusUSB     uint16 = 0x03
	BusVirtual uint16 = 0x06
)

// UAPI buffer dimensions.
const (
	UinputMaxNameSize = 80
	AbsCnt            = 64
	EvBitBytes        = (EvCnt + 7) / 8
	KeyBitBytes       = (KeyCnt + 7) / 8
)

// InputEvent matches the Linux kernel UAPI `struct input_event` from
// <linux/input.h>. Size is 24 bytes on 64-bit Linux and 16 bytes on 32-bit.
type InputEvent struct {
	Time  syscall.Timeval
	Type  uint16
	Code  uint16
	Value int32
}

// InputEventSize is the exact byte size of InputEvent on the target Linux ABI.
const InputEventSize = int(unsafe.Sizeof(InputEvent{}))

// InputID matches `struct input_id` from <linux/input.h>.
type InputID struct {
	BusType uint16
	Vendor  uint16
	Product uint16
	Version uint16
}

// UinputSetup matches `struct uinput_setup` from <linux/uinput.h> (Linux 4.5+).
// Total size is 92 bytes with identical layout to C on all Linux targets.
type UinputSetup struct {
	ID           InputID
	Name         [UinputMaxNameSize]byte
	FFEffectsMax uint32
}

// UinputUserDev matches the legacy `struct uinput_user_dev` from
// <linux/uinput.h>, used as an automatic fallback if UI_DEV_SETUP returns
// EINVAL on very old kernels (< 4.5).
type UinputUserDev struct {
	Name         [UinputMaxNameSize]byte
	ID           InputID
	FFEffectsMax uint32
	AbsMax       [AbsCnt]int32
	AbsMin       [AbsCnt]int32
	AbsFuzz      [AbsCnt]int32
	AbsFlat      [AbsCnt]int32
}

// TestBit reports whether bit index i is set in the kernel bitmask slice.
func TestBit(bits []byte, i int) bool {
	if i < 0 {
		return false
	}
	byteIdx := i >> 3
	if byteIdx >= len(bits) {
		return false
	}
	return (bits[byteIdx] & (1 << uint(i&7))) != 0
}

// SetBit sets bit index i in the bitmask slice.
func SetBit(bits []byte, i int) {
	if i < 0 {
		return
	}
	byteIdx := i >> 3
	if byteIdx >= len(bits) {
		return
	}
	bits[byteIdx] |= 1 << uint(i&7)
}

// ClearBit clears bit index i in the bitmask slice.
func ClearBit(bits []byte, i int) {
	if i < 0 {
		return
	}
	byteIdx := i >> 3
	if byteIdx >= len(bits) {
		return
	}
	bits[byteIdx] &^= 1 << uint(i&7)
}

// AnyBitSet reports whether any bit is set in bits.
func AnyBitSet(bits []byte) bool {
	for _, b := range bits {
		if b != 0 {
			return true
		}
	}
	return false
}
