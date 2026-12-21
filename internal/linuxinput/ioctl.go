//go:build linux

package linuxinput

import (
	"syscall"
	"unsafe"
)

// Linux asm-generic ioctl encoding constants (<asm-generic/ioctl.h>).
const (
	iocNRBits   = 8
	iocTypeBits = 8
	iocSizeBits = 14
	iocDirBits  = 2

	iocNRShift   = 0
	iocTypeShift = iocNRShift + iocNRBits
	iocSizeShift = iocTypeShift + iocTypeBits
	iocDirShift  = iocSizeShift + iocSizeBits

	iocNone  = 0
	iocWrite = 1
	iocRead  = 2
)

// IOC constructs a Linux ioctl request code matching the kernel _IOC macro.
func IOC(dir, typ, nr, size uintptr) uintptr {
	return (dir << iocDirShift) |
		(typ << iocTypeShift) |
		(nr << iocNRShift) |
		(size << iocSizeShift)
}

// IO constructs a no-argument ioctl request code (_IO).
func IO(typ, nr uintptr) uintptr {
	return IOC(iocNone, typ, nr, 0)
}

// IOR constructs a kernel-to-user ioctl request code (_IOR).
func IOR(typ, nr, size uintptr) uintptr {
	return IOC(iocRead, typ, nr, size)
}

// IOW constructs a user-to-kernel ioctl request code (_IOW).
func IOW(typ, nr, size uintptr) uintptr {
	return IOC(iocWrite, typ, nr, size)
}

const (
	evdevIoctlBase  uintptr = 'E'
	uinputIoctlBase uintptr = 'U'
	sizeofInt               = 4 // Linux kernel `int` is 32-bit across LP64 and ILP32 ABIs.
)

// Evdev ioctl request numbers (<linux/input.h>).
var (
	// EVIOCGID retrieves struct input_id from an evdev device.
	EVIOCGID = IOR(evdevIoctlBase, 0x02, unsafe.Sizeof(InputID{}))

	// EVIOCGRAB exclusively grabs (arg=1) or releases (arg=0) an evdev device,
	// blocking all other consumers from receiving its raw events.
	EVIOCGRAB = IOW(evdevIoctlBase, 0x90, sizeofInt)
)

// EVIOCGNAME builds the ioctl request to fetch a device's name into a buffer of length n.
func EVIOCGNAME(n uintptr) uintptr {
	return IOC(iocRead, evdevIoctlBase, 0x06, n)
}

// EVIOCGKEY builds the ioctl request to fetch the current depressed-key bitmap of length n.
func EVIOCGKEY(n uintptr) uintptr {
	return IOC(iocRead, evdevIoctlBase, 0x18, n)
}

// EVIOCGBIT builds the ioctl request to fetch supported event types (ev=0) or
// supported codes for event type ev into a buffer of length n.
func EVIOCGBIT(ev uint16, n uintptr) uintptr {
	return IOC(iocRead, evdevIoctlBase, 0x20+uintptr(ev), n)
}

// Uinput ioctl request numbers (<linux/uinput.h>).
var (
	// UIDevCreate instantiates the configured virtual input device.
	UIDevCreate = IO(uinputIoctlBase, 1)

	// UIDevDestroy destroys the virtual input device.
	UIDevDestroy = IO(uinputIoctlBase, 2)

	// UIDevSetup configures virtual device identity and name (Linux 4.5+).
	UIDevSetup = IOW(uinputIoctlBase, 3, unsafe.Sizeof(UinputSetup{}))

	// UISetEvBit enables an event type (e.g., EV_KEY, EV_REP) on the virtual device.
	UISetEvBit = IOW(uinputIoctlBase, 100, sizeofInt)

	// UISetKeyBit enables an individual key code on the virtual device.
	UISetKeyBit = IOW(uinputIoctlBase, 101, sizeofInt)
)

// Ioctl invokes the raw Linux ioctl(2) syscall with automatic EINTR retry.
func Ioctl(fd int, req, arg uintptr) error {
	for {
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, arg)
		if errno == 0 {
			return nil
		}
		if errno == syscall.EINTR {
			continue
		}
		return errno
	}
}

// IoctlInt invokes an ioctl taking a scalar integer value directly as its arg
// (e.g., EVIOCGRAB, UI_SET_EVBIT, UI_SET_KEYBIT).
func IoctlInt(fd int, req uintptr, val int) error {
	return Ioctl(fd, req, uintptr(val))
}

// IoctlBytes invokes an ioctl reading or writing into a byte slice, returning
// the kernel's non-negative return value (such as bytes written for EVIOCGNAME).
func IoctlBytes(fd int, req uintptr, buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, syscall.EINVAL
	}
	for {
		r1, _, errno := syscall.Syscall(
			syscall.SYS_IOCTL,
			uintptr(fd),
			req,
			uintptr(unsafe.Pointer(&buf[0])),
		)
		if errno == 0 {
			return int(r1), nil
		}
		if errno == syscall.EINTR {
			continue
		}
		return 0, errno
	}
}
