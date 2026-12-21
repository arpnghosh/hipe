//go:build linux

package linuxinput

import (
	"errors"
	"syscall"
	"unsafe"
)

// ErrShortRead indicates a read from an evdev fd did not return an integral
// multiple of InputEventSize bytes.
var ErrShortRead = errors.New("linuxinput: partial input_event read")

const atFDCWD = -100 // AT_FDCWD on Linux (<fcntl.h>)

// Open invokes the raw Linux openat(2) syscall relative to AT_FDCWD with
// automatic EINTR retry. Using openat ensures portability across arm64 and
// riscv64 where legacy open(2) does not exist.
func Open(path string, flags int, mode uint32) (int, error) {
	pathPtr, err := syscall.BytePtrFromString(path)
	if err != nil {
		return -1, err
	}
	dirfd := atFDCWD
	for {
		fd, _, errno := syscall.Syscall6(
			syscall.SYS_OPENAT,
			uintptr(dirfd),
			uintptr(unsafe.Pointer(pathPtr)),
			uintptr(flags),
			uintptr(mode),
			0,
			0,
		)
		if errno == 0 {
			return int(fd), nil
		}
		if errno == syscall.EINTR {
			continue
		}
		return -1, errno
	}
}

// Close invokes the raw Linux close(2) syscall.
func Close(fd int) error {
	_, _, errno := syscall.Syscall(syscall.SYS_CLOSE, uintptr(fd), 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// Read invokes the raw Linux read(2) syscall with automatic EINTR retry.
func Read(fd int, buf []byte) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	for {
		n, _, errno := syscall.Syscall(
			syscall.SYS_READ,
			uintptr(fd),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
		)
		if errno == 0 {
			return int(n), nil
		}
		if errno == syscall.EINTR {
			continue
		}
		return 0, errno
	}
}

// WriteAll writes the entire buffer via raw Linux write(2) syscalls, handling
// EINTR and short writes with zero heap allocations.
func WriteAll(fd int, buf []byte) error {
	for len(buf) > 0 {
		n, _, errno := syscall.Syscall(
			syscall.SYS_WRITE,
			uintptr(fd),
			uintptr(unsafe.Pointer(&buf[0])),
			uintptr(len(buf)),
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return errno
		}
		if n == 0 {
			return syscall.EIO
		}
		buf = buf[n:]
	}
	return nil
}

// Pipe2 creates a non-blocking close-on-exec pipe via raw Linux pipe2(2).
func Pipe2(flags int) (rfd, wfd int, err error) {
	var fds [2]int32
	_, _, errno := syscall.Syscall(
		syscall.SYS_PIPE2,
		uintptr(unsafe.Pointer(&fds[0])),
		uintptr(flags),
		0,
	)
	if errno != 0 {
		return -1, -1, errno
	}
	return int(fds[0]), int(fds[1]), nil
}

// ReadEvents reads up to len(dst) InputEvent structs directly from fd into dst
// using a single zero-allocation read(2) syscall.
func ReadEvents(fd int, dst []InputEvent) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	raw := unsafe.Slice((*byte)(unsafe.Pointer(&dst[0])), len(dst)*InputEventSize)
	n, err := Read(fd, raw)
	if err != nil {
		return 0, err
	}
	if n%InputEventSize != 0 {
		return 0, ErrShortRead
	}
	return n / InputEventSize, nil
}

// WriteEvents writes events directly to fd (e.g., /dev/uinput) using raw
// write(2) syscalls with zero heap allocations.
func WriteEvents(fd int, events []InputEvent) error {
	if len(events) == 0 {
		return nil
	}
	raw := unsafe.Slice((*byte)(unsafe.Pointer(&events[0])), len(events)*InputEventSize)
	return WriteAll(fd, raw)
}
