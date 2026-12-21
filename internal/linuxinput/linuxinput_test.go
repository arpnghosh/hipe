//go:build linux

package linuxinput

import (
	"encoding/binary"
	"errors"
	"syscall"
	"testing"
	"unsafe"
)

func TestUAPIStructLayouts(t *testing.T) {
	// struct input_event is 24 bytes on 64-bit Linux and 16 bytes on 32-bit Linux.
	wantEventSize := 16
	if unsafe.Sizeof(uintptr(0)) == 8 {
		wantEventSize = 24
	}
	if InputEventSize != wantEventSize {
		t.Fatalf("InputEventSize = %d, want %d", InputEventSize, wantEventSize)
	}

	if got := unsafe.Sizeof(InputID{}); got != 8 {
		t.Fatalf("sizeof(InputID) = %d, want 8", got)
	}

	var setup UinputSetup
	if got := unsafe.Sizeof(setup); got != 92 {
		t.Fatalf("sizeof(UinputSetup) = %d, want 92", got)
	}
	if got := unsafe.Offsetof(setup.ID); got != 0 {
		t.Fatalf("offsetof(UinputSetup.ID) = %d, want 0", got)
	}
	if got := unsafe.Offsetof(setup.Name); got != 8 {
		t.Fatalf("offsetof(UinputSetup.Name) = %d, want 8", got)
	}
	if got := unsafe.Offsetof(setup.FFEffectsMax); got != 88 {
		t.Fatalf("offsetof(UinputSetup.FFEffectsMax) = %d, want 88", got)
	}
}

func TestIoctlEncodings(t *testing.T) {
	tests := []struct {
		name string
		got  uintptr
		want uintptr
	}{
		{"EVIOCGID", EVIOCGID, 0x80084502},
		{"EVIOCGRAB", EVIOCGRAB, 0x40044590},
		{"EVIOCGNAME(256)", EVIOCGNAME(256), 0x81004506},
		{"EVIOCGKEY(96)", EVIOCGKEY(96), 0x80604518},
		{"EVIOCGBIT(0, 4)", EVIOCGBIT(0, 4), 0x80044520},
		{"EVIOCGBIT(EV_KEY, 96)", EVIOCGBIT(EvKey, 96), 0x80604521},
		{"UI_DEV_CREATE", UIDevCreate, 0x00005501},
		{"UI_DEV_DESTROY", UIDevDestroy, 0x00005502},
		{"UI_DEV_SETUP", UIDevSetup, 0x405c5503},
		{"UI_SET_EVBIT", UISetEvBit, 0x40045564},
		{"UI_SET_KEYBIT", UISetKeyBit, 0x40045565},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Errorf("%s = 0x%08x, want 0x%08x", tc.name, tc.got, tc.want)
			}
		})
	}
}

func TestRawSyscallPipeReadWriteEvents(t *testing.T) {
	rfd, wfd, err := Pipe2(syscall.O_NONBLOCK | syscall.O_CLOEXEC)
	if err != nil {
		t.Fatalf("Pipe2 failed: %v", err)
	}
	defer Close(rfd)
	defer Close(wfd)

	want := []InputEvent{
		{Type: EvKey, Code: KeyA, Value: KeyPress},
		{Type: EvSyn, Code: SynReport, Value: 0},
		{Type: EvKey, Code: KeyA, Value: KeyRelease},
		{Type: EvSyn, Code: SynReport, Value: 0},
	}

	if err := WriteEvents(wfd, want); err != nil {
		t.Fatalf("WriteEvents failed: %v", err)
	}

	var got [8]InputEvent
	n, err := ReadEvents(rfd, got[:])
	if err != nil {
		t.Fatalf("ReadEvents failed: %v", err)
	}
	if n != len(want) {
		t.Fatalf("ReadEvents count = %d, want %d", n, len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("event[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}

	// Non-blocking read on empty pipe should return EAGAIN.
	if _, err := ReadEvents(rfd, got[:]); !errors.Is(err, syscall.EAGAIN) {
		t.Errorf("empty pipe ReadEvents err = %v, want EAGAIN", err)
	}

	// Partial input_event payload should trigger ErrShortRead.
	if err := WriteAll(wfd, []byte{1, 2, 3}); err != nil {
		t.Fatalf("WriteAll failed: %v", err)
	}
	if _, err := ReadEvents(rfd, got[:]); !errors.Is(err, ErrShortRead) {
		t.Errorf("partial ReadEvents err = %v, want ErrShortRead", err)
	}
}

func TestReadWriteEventsZeroAllocs(t *testing.T) {
	rfd, wfd, err := Pipe2(syscall.O_NONBLOCK | syscall.O_CLOEXEC)
	if err != nil {
		t.Fatalf("Pipe2 failed: %v", err)
	}
	defer Close(rfd)
	defer Close(wfd)

	var tx [2]InputEvent
	tx[0] = InputEvent{Type: EvKey, Code: KeySpace, Value: KeyPress}
	tx[1] = InputEvent{Type: EvSyn, Code: SynReport, Value: 0}
	var rx [2]InputEvent

	allocs := testing.AllocsPerRun(100, func() {
		if err := WriteEvents(wfd, tx[:]); err != nil {
			t.Fatalf("WriteEvents: %v", err)
		}
		n, err := ReadEvents(rfd, rx[:])
		if err != nil || n != 2 {
			t.Fatalf("ReadEvents: n=%d err=%v", n, err)
		}
	})
	if allocs != 0 {
		t.Fatalf("ReadEvents/WriteEvents allocs = %v, want 0", allocs)
	}
}

func TestBitsetHelpers(t *testing.T) {
	var bits [KeyBitBytes]byte
	if AnyBitSet(bits[:]) {
		t.Fatal("fresh bitset should be empty")
	}

	SetBit(bits[:], int(KeyA))
	SetBit(bits[:], int(KeyMax))
	SetBit(bits[:], -1)            // out-of-bounds must be safe no-op
	SetBit(bits[:], int(KeyCnt)+5) // out-of-bounds must be safe no-op

	if !TestBit(bits[:], int(KeyA)) || !TestBit(bits[:], int(KeyMax)) {
		t.Fatal("expected set bits to read true")
	}
	if TestBit(bits[:], int(KeyB)) || TestBit(bits[:], -1) || TestBit(bits[:], int(KeyCnt)+5) {
		t.Fatal("expected unset/oob bits to read false")
	}
	if !AnyBitSet(bits[:]) {
		t.Fatal("expected AnyBitSet to be true")
	}

	ClearBit(bits[:], int(KeyA))
	ClearBit(bits[:], int(KeyMax))
	if AnyBitSet(bits[:]) {
		t.Fatal("expected bitset to be empty after clearing all bits")
	}
}

func TestIsKeyboardCaps(t *testing.T) {
	var evBits [EvBitBytes]byte
	var keyBits [KeyBitBytes]byte

	// Empty device is not a keyboard.
	if IsKeyboardCaps(evBits[:], keyBits[:]) {
		t.Fatal("empty capabilities reported as keyboard")
	}

	// Mouse advertising EV_KEY + BTN_MOUSE is not a keyboard.
	SetBit(evBits[:], int(EvKey))
	SetBit(keyBits[:], int(BtnMouse))
	if IsKeyboardCaps(evBits[:], keyBits[:]) {
		t.Fatal("mouse reported as keyboard")
	}

	// Full keyboard keys should match.
	for _, k := range []uint16{KeyEsc, KeyQ, KeyW, KeyE, KeyR, KeyT, KeyY, KeyA, KeyZ, KeyEnter, KeySpace} {
		SetBit(keyBits[:], int(k))
	}
	if !IsKeyboardCaps(evBits[:], keyBits[:]) {
		t.Fatal("standard keyboard capabilities not recognized")
	}
}

func TestDiscoveryHelpers(t *testing.T) {
	if !IsOwnVirtualDevice(DefaultVirtualName, InputID{}) {
		t.Error("expected matching virtual name to be detected")
	}
	if !IsOwnVirtualDevice("other-name", DefaultVirtualID) {
		t.Error("expected matching virtual InputID to be detected")
	}
	if IsOwnVirtualDevice("AT Translated Set 2 keyboard", InputID{BusType: BusUSB, Vendor: 1, Product: 2}) {
		t.Error("real keyboard falsely flagged as own virtual device")
	}

	for _, name := range []string{"event0", "event1", "event42"} {
		if !IsEventNodeName(name) {
			t.Errorf("IsEventNodeName(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"", "event", "eventX", "mice", "mouse0", "js0", "by-id"} {
		if IsEventNodeName(name) {
			t.Errorf("IsEventNodeName(%q) = true, want false", name)
		}
	}
}

func TestForEachInotifyName(t *testing.T) {
	appendEvent := func(buf []byte, name string) []byte {
		paddedLen := (len(name) + 4) &^ 3 // null-terminated, 4-byte aligned
		hdr := make([]byte, syscall.SizeofInotifyEvent+paddedLen)
		binary.NativeEndian.PutUint32(hdr[12:16], uint32(paddedLen))
		copy(hdr[syscall.SizeofInotifyEvent:], name)
		return append(buf, hdr...)
	}

	var raw []byte
	raw = appendEvent(raw, "event5")
	raw = appendEvent(raw, "mouse0")
	raw = appendEvent(raw, "event12")

	var got []string
	ForEachInotifyName(raw, func(name string) {
		got = append(got, name)
	})

	want := []string{"event5", "mouse0", "event12"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func BenchmarkWriteReadEvents(b *testing.B) {
	rfd, wfd, err := Pipe2(syscall.O_NONBLOCK | syscall.O_CLOEXEC)
	if err != nil {
		b.Fatalf("Pipe2: %v", err)
	}
	defer Close(rfd)
	defer Close(wfd)

	var tx [2]InputEvent
	tx[0] = InputEvent{Type: EvKey, Code: KeyA, Value: KeyPress}
	tx[1] = InputEvent{Type: EvSyn, Code: SynReport, Value: 0}
	var rx [2]InputEvent

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := WriteEvents(wfd, tx[:]); err != nil {
			b.Fatal(err)
		}
		if _, err := ReadEvents(rfd, rx[:]); err != nil {
			b.Fatal(err)
		}
	}
}
