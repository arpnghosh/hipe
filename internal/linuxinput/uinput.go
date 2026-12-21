//go:build linux

package linuxinput

import (
	"errors"
	"fmt"
	"syscall"
	"unsafe"
)

// DefaultVirtualName identifies hipe's uinput virtual keyboard so device
// discovery never grabs its own output device (preventing feedback loops).
const DefaultVirtualName = "hipe-virtual-keyboard"

// DefaultVirtualID uniquely tags hipe's virtual keyboard ("HI"/"PE" in ASCII).
var DefaultVirtualID = InputID{
	BusType: BusVirtual,
	Vendor:  0x4849, // "HI"
	Product: 0x5045, // "PE"
	Version: 1,
}

// UinputDevice manages a Linux /dev/uinput virtual keyboard created and driven
// via raw Linux syscalls and ioctls.
type UinputDevice struct {
	fd      int
	created bool
	closed  bool
	// Pre-allocated two-event write buffer: [EV_KEY, EV_SYN] written atomically
	// in a single write(2) syscall with zero heap allocations.
	writeBuf [2]InputEvent
}

// CreateVirtualKeyboard opens /dev/uinput, configures keyboard capabilities via
// UI_SET_EVBIT / UI_SET_KEYBIT / UI_DEV_SETUP (with legacy uinput_user_dev
// fallback on pre-4.5 kernels), and creates the virtual keyboard via UI_DEV_CREATE.
func CreateVirtualKeyboard(name string, id InputID, keyBits []byte, enableRepeat bool) (*UinputDevice, error) {
	if name == "" {
		name = DefaultVirtualName
	}
	if id == (InputID{}) {
		id = DefaultVirtualID
	}

	fd, err := openUinputNode()
	if err != nil {
		return nil, err
	}

	cleanup := func(cause error) (*UinputDevice, error) {
		_ = Close(fd)
		return nil, cause
	}

	if err := IoctlInt(fd, UISetEvBit, int(EvSyn)); err != nil {
		return cleanup(fmt.Errorf("UI_SET_EVBIT(EV_SYN): %w", err))
	}
	if err := IoctlInt(fd, UISetEvBit, int(EvKey)); err != nil {
		return cleanup(fmt.Errorf("UI_SET_EVBIT(EV_KEY): %w", err))
	}
	if enableRepeat {
		if err := IoctlInt(fd, UISetEvBit, int(EvRep)); err != nil {
			return cleanup(fmt.Errorf("UI_SET_EVBIT(EV_REP): %w", err))
		}
	}

	if err := registerKeyboardKeys(fd, keyBits); err != nil {
		return cleanup(err)
	}

	if err := setupUinputDevice(fd, name, id); err != nil {
		return cleanup(err)
	}

	if err := Ioctl(fd, UIDevCreate, 0); err != nil {
		return cleanup(fmt.Errorf("UI_DEV_CREATE: %w", err))
	}

	return &UinputDevice{
		fd:      fd,
		created: true,
	}, nil
}

func openUinputNode() (int, error) {
	paths := [...]string{"/dev/uinput", "/dev/input/uinput"}
	var lastErr error
	for _, p := range paths {
		fd, err := Open(p, syscall.O_WRONLY|syscall.O_CLOEXEC, 0)
		if err == nil {
			return fd, nil
		}
		lastErr = fmt.Errorf("open %s: %w", p, err)
		if !errors.Is(err, syscall.ENOENT) {
			return -1, lastErr
		}
	}
	return -1, lastErr
}

func registerKeyboardKeys(fd int, keyBits []byte) error {
	// Always register standard keyboard codes (KEY_ESC..248) so hotplugged
	// keyboards with slightly different layouts work seamlessly without
	// recreating the virtual device.
	for code := uint16(KeyEsc); code < 249; code++ {
		if err := IoctlInt(fd, UISetKeyBit, int(code)); err != nil {
			return fmt.Errorf("UI_SET_KEYBIT(%d): %w", code, err)
		}
	}
	// Additionally enable any extended keyboard keys advertised by discovered
	// devices, skipping the BTN_* mouse/gamepad range [0x100..0x15f] so
	// libinput always classifies the virtual device strictly as a keyboard.
	if len(keyBits) > 0 {
		for code := 0x160; code <= int(KeyMax); code++ {
			if TestBit(keyBits, code) {
				if err := IoctlInt(fd, UISetKeyBit, code); err != nil {
					return fmt.Errorf("UI_SET_KEYBIT(%d): %w", code, err)
				}
			}
		}
	}
	return nil
}

func setupUinputDevice(fd int, name string, id InputID) error {
	var setup UinputSetup
	setup.ID = id
	copy(setup.Name[:UinputMaxNameSize-1], name)

	err := Ioctl(fd, UIDevSetup, uintptr(unsafe.Pointer(&setup)))
	if err == nil {
		return nil
	}
	if !errors.Is(err, syscall.EINVAL) {
		return fmt.Errorf("UI_DEV_SETUP: %w", err)
	}

	// Fallback for Linux kernels older than 4.5 that do not support UI_DEV_SETUP.
	var legacy UinputUserDev
	copy(legacy.Name[:UinputMaxNameSize-1], name)
	legacy.ID = id
	raw := unsafe.Slice((*byte)(unsafe.Pointer(&legacy)), int(unsafe.Sizeof(legacy)))
	if err := WriteAll(fd, raw); err != nil {
		return fmt.Errorf("write uinput_user_dev fallback: %w", err)
	}
	return nil
}

// EmitKey writes a single EV_KEY event followed by EV_SYN/SYN_REPORT to the
// virtual keyboard in one zero-allocation write(2) syscall.
func (u *UinputDevice) EmitKey(code uint16, value int32) error {
	u.writeBuf[0] = InputEvent{
		Type:  EvKey,
		Code:  code,
		Value: value,
	}
	u.writeBuf[1] = InputEvent{
		Type:  EvSyn,
		Code:  SynReport,
		Value: 0,
	}
	return WriteEvents(u.fd, u.writeBuf[:])
}

// Close destroys the virtual keyboard via UI_DEV_DESTROY and closes its fd.
func (u *UinputDevice) Close() error {
	if u.closed {
		return nil
	}
	u.closed = true
	var destroyErr error
	if u.created {
		destroyErr = Ioctl(u.fd, UIDevDestroy, 0)
		u.created = false
	}
	closeErr := Close(u.fd)
	if destroyErr != nil {
		return fmt.Errorf("UI_DEV_DESTROY: %w", destroyErr)
	}
	return closeErr
}
