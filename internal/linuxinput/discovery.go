//go:build linux

package linuxinput

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
)

// DefaultInputDir is the standard Linux evdev device directory.
const DefaultInputDir = "/dev/input"

// IsOwnVirtualDevice reports whether the queried evdev metadata belongs to
// hipe's own virtual keyboard, preventing self-grab feedback loops.
func IsOwnVirtualDevice(name string, id InputID) bool {
	return name == DefaultVirtualName || id == DefaultVirtualID
}

// IsEventNodeName reports whether a filename inside /dev/input is an evdev
// event node (e.g., "event0", "event14").
func IsEventNodeName(name string) bool {
	if !strings.HasPrefix(name, "event") || len(name) <= len("event") {
		return false
	}
	for i := len("event"); i < len(name); i++ {
		if name[i] < '0' || name[i] > '9' {
			return false
		}
	}
	return true
}

// DiscoverKeyboards scans inputDir for physical keyboard evdev nodes, skipping
// hipe's own virtual keyboard and non-keyboard devices.
func DiscoverKeyboards(inputDir string) ([]string, error) {
	if inputDir == "" {
		inputDir = DefaultInputDir
	}
	entries, err := os.ReadDir(inputDir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", inputDir, err)
	}

	var paths []string
	for _, entry := range entries {
		name := entry.Name()
		if !IsEventNodeName(name) {
			continue
		}
		fullPath := filepath.Join(inputDir, name)
		dev, err := OpenEvdev(fullPath)
		if err != nil {
			continue
		}
		isKbd := !IsOwnVirtualDevice(dev.Name(), dev.ID()) && dev.IsKeyboard()
		_ = dev.Close()
		if isKbd {
			paths = append(paths, fullPath)
		}
	}
	sort.Strings(paths)
	return paths, nil
}

// OpenHotplugWatcher creates a non-blocking close-on-exec inotify descriptor
// watching inputDir for newly connected evdev nodes (IN_CREATE | IN_ATTRIB).
func OpenHotplugWatcher(inputDir string) (int, error) {
	if inputDir == "" {
		inputDir = DefaultInputDir
	}
	fd, err := syscall.InotifyInit1(syscall.IN_NONBLOCK | syscall.IN_CLOEXEC)
	if err != nil {
		return -1, fmt.Errorf("inotify_init1: %w", err)
	}
	if _, err := syscall.InotifyAddWatch(fd, inputDir, syscall.IN_CREATE|syscall.IN_ATTRIB); err != nil {
		_ = Close(fd)
		return -1, fmt.Errorf("inotify_add_watch %s: %w", inputDir, err)
	}
	return fd, nil
}

// ForEachInotifyName iterates over raw inotify_event records in buf and invokes
// fn for each non-empty filename entry.
func ForEachInotifyName(buf []byte, fn func(name string)) {
	offset := 0
	for offset+syscall.SizeofInotifyEvent <= len(buf) {
		nameLen := int(binary.NativeEndian.Uint32(buf[offset+12 : offset+16]))
		offset += syscall.SizeofInotifyEvent
		if nameLen == 0 {
			continue
		}
		if offset+nameLen > len(buf) {
			break
		}
		rawName := bytes.TrimRight(buf[offset:offset+nameLen], "\x00")
		offset += nameLen
		if len(rawName) > 0 {
			fn(string(rawName))
		}
	}
}
