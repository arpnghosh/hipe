//go:build linux

// Package app orchestrates the hipe Linux daemon: keyboard discovery,
// exclusive evdev grabbing, epoll event multiplexing, hotplug monitoring,
// uinput virtual keyboard emission, and SIGHUP live delay reloading.
package app

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"

	"github.com/arpnghosh/hipe/internal/config"
	"github.com/arpnghosh/hipe/internal/linuxinput"
	"github.com/arpnghosh/hipe/internal/queue"
	"github.com/arpnghosh/hipe/internal/scheduler"
)

// Version is overridden at build time via -ldflags "-X ...Version=...".
var Version = "0.1.0"

// Run executes the hipe CLI/daemon with the given arguments and output writer.
func Run(ctx context.Context, args []string, out io.Writer) error {
	return RunWithReload(ctx, args, out, nil)
}

// RunWithReload runs hipe with an optional channel triggering live config reloads
// (typically wired to SIGHUP).
func RunWithReload(ctx context.Context, args []string, out io.Writer, reloadCh <-chan os.Signal) error {
	cfg, err := config.Load(args, os.Getenv, out)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}

	if cfg.ShowVersion {
		_, err := fmt.Fprintf(out, "hipe %s\n", Version)
		return err
	}

	if cfg.ListDevices {
		return listKeyboards(cfg.InputDir, out)
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	svc := NewService(cfg, out)
	return svc.Run(ctx, reloadCh)
}

func listKeyboards(inputDir string, out io.Writer) error {
	paths, err := linuxinput.DiscoverKeyboards(inputDir)
	if err != nil {
		return err
	}
	if len(paths) == 0 {
		_, err = fmt.Fprintf(out, "no keyboard devices detected in %s\n", inputDir)
		return err
	}
	for _, p := range paths {
		dev, err := linuxinput.OpenEvdev(p)
		if err != nil {
			continue
		}
		id := dev.ID()
		_, _ = fmt.Fprintf(out, "%s\t%s\t(bus=0x%04x vendor=0x%04x product=0x%04x)\n",
			p, dev.Name(), id.BusType, id.Vendor, id.Product)
		_ = dev.Close()
	}
	return nil
}

// Service manages the full lifecycle of the hipe privacy daemon.
type Service struct {
	cfg    config.Config
	out    io.Writer
	logMu  sync.Mutex
	engine *scheduler.Engine
}

// NewService constructs a Service using cfg and writing logs to out.
func NewService(cfg config.Config, out io.Writer) *Service {
	if out == nil {
		out = io.Discard
	}
	return &Service{
		cfg: cfg,
		out: out,
	}
}

func (s *Service) logf(format string, args ...any) {
	s.logMu.Lock()
	defer s.logMu.Unlock()
	_, _ = fmt.Fprintf(s.out, "hipe: "+format+"\n", args...)
}

func (s *Service) debugf(format string, args ...any) {
	if !s.cfg.Verbose {
		return
	}
	s.logf(format, args...)
}

// Run starts keyboard interception, virtual keyboard emission, epoll reading,
// optional inotify hotplugging, and live SIGHUP reload handling.
func (s *Service) Run(ctx context.Context, reloadCh <-chan os.Signal) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	delayGen, err := scheduler.NewRandomDelay(s.cfg.MinDelay, s.cfg.MaxDelay)
	if err != nil {
		return err
	}

	// 1. Discover initial physical keyboards (unless explicit devices were given).
	initialPaths := s.cfg.Devices
	autoDiscover := len(initialPaths) == 0
	if autoDiscover {
		initialPaths, err = linuxinput.DiscoverKeyboards(s.cfg.InputDir)
		if err != nil && !s.cfg.Hotplug {
			return fmt.Errorf("discover keyboards: %w", err)
		}
	}

	devices := make(map[int]*linuxinput.EvdevDevice, len(initialPaths))
	byPath := make(map[string]int, len(initialPaths))
	var mergedKeyBits [linuxinput.KeyBitBytes]byte

	closeAllDevices := func() {
		for fd, dev := range devices {
			_ = dev.Close()
			delete(devices, fd)
		}
	}
	defer closeAllDevices()

	for _, p := range initialPaths {
		dev, err := linuxinput.OpenEvdev(p)
		if err != nil {
			if !autoDiscover {
				return err
			}
			s.debugf("skipping %s: %v", p, err)
			continue
		}
		if linuxinput.IsOwnVirtualDevice(dev.Name(), dev.ID()) {
			_ = dev.Close()
			continue
		}
		mergeBits(mergedKeyBits[:], dev.KeyBits())
		devices[dev.FD()] = dev
		byPath[p] = dev.FD()
	}

	if len(devices) == 0 && !s.cfg.Hotplug {
		return fmt.Errorf("no keyboard devices found in %s", s.cfg.InputDir)
	}

	// 2. Create virtual keyboard via /dev/uinput BEFORE grabbing physical keyboards.
	// When forward_repeats=false, we enable EV_REP on uinput so the kernel/TTY
	// and compositors handle key repeat smoothly without hardware repeat leakage.
	virt, err := linuxinput.CreateVirtualKeyboard(
		s.cfg.VirtualName,
		linuxinput.DefaultVirtualID,
		mergedKeyBits[:],
		!s.cfg.ForwardRepeats,
	)
	if err != nil {
		return fmt.Errorf("create virtual keyboard: %w", err)
	}
	defer func() {
		_ = virt.Close()
	}()

	// 3. Set up fixed-capacity FIFO ring buffer and scheduler engine.
	rb := queue.NewRingBuffer(s.cfg.QueueSize)
	s.engine = scheduler.NewEngine(scheduler.Options{
		Queue:          rb,
		Delay:          delayGen,
		Sink:           virt,
		ForwardRepeats: s.cfg.ForwardRepeats,
		RescueKeys:     s.cfg.RescueKeys,
		OnRescue: func() {
			s.logf("rescue chord pressed; stopping service and releasing keyboards")
			cancel()
		},
	})

	// 4. Create epoll instance and wakeup pipe for instant zero-poll shutdown.
	epfd, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		return fmt.Errorf("epoll_create1: %w", err)
	}
	defer linuxinput.Close(epfd)

	stopR, stopW, err := linuxinput.Pipe2(syscall.O_NONBLOCK | syscall.O_CLOEXEC)
	if err != nil {
		return fmt.Errorf("pipe2: %w", err)
	}
	defer linuxinput.Close(stopR)
	defer linuxinput.Close(stopW)

	if err := epollAdd(epfd, stopR); err != nil {
		return fmt.Errorf("epoll_ctl add wakeup pipe: %w", err)
	}

	// 5. Optional inotify watcher for hotplugged USB/Bluetooth keyboards.
	inotifyFD := -1
	if autoDiscover && s.cfg.Hotplug {
		if fd, err := linuxinput.OpenHotplugWatcher(s.cfg.InputDir); err == nil {
			if err := epollAdd(epfd, fd); err == nil {
				inotifyFD = fd
				defer linuxinput.Close(inotifyFD)
			} else {
				_ = linuxinput.Close(fd)
			}
		} else {
			s.debugf("hotplug watcher disabled: %v", err)
		}
	}

	// 6. Wait for held keys to release, exclusively grab (EVIOCGRAB) each
	// physical keyboard, and add it to epoll.
	for fd, dev := range devices {
		if err := dev.WaitKeysReleased(runCtx, s.cfg.GrabWait); err != nil {
			if errors.Is(err, context.Canceled) {
				return err
			}
			s.debugf("keys still held on %s (%s) after %v, proceeding with grab", dev.Path(), dev.Name(), s.cfg.GrabWait)
		}
		if err := dev.Grab(); err != nil {
			s.logf("failed to grab %s (%s): %v", dev.Path(), dev.Name(), err)
			_ = dev.Close()
			delete(devices, fd)
			delete(byPath, dev.Path())
			continue
		}
		if err := epollAdd(epfd, fd); err != nil {
			_ = dev.Close()
			delete(devices, fd)
			delete(byPath, dev.Path())
			continue
		}
		s.logf("grabbed %s (%s)", dev.Path(), dev.Name())
	}

	if len(devices) == 0 && inotifyFD < 0 {
		return errors.New("no keyboards could be grabbed")
	}

	s.logf("started (delay=%dms..%dms, queue=%d, hotplug=%v, rescue=%s)",
		s.cfg.MinDelay/time.Millisecond,
		s.cfg.MaxDelay/time.Millisecond,
		s.cfg.QueueSize,
		inotifyFD >= 0,
		config.FormatRescueKeys(s.cfg.RescueKeys),
	)

	// 7. Start the single emitter goroutine and the lightweight control goroutine
	// (context cancellation wakeup + SIGHUP config reload).
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = s.engine.Run(runCtx)
	}()

	ctrlDone := make(chan struct{})
	go func() {
		defer close(ctrlDone)
		var b [1]byte
		for {
			select {
			case <-runCtx.Done():
				_ = linuxinput.WriteAll(stopW, b[:])
				return
			case _, ok := <-reloadCh:
				if !ok {
					reloadCh = nil
					continue
				}
				s.reloadConfig()
			}
		}
	}()

	// 8. Run the zero-allocation epoll event loop in the current goroutine.
	loopErr := s.epollLoop(runCtx, epfd, stopR, inotifyFD, devices, byPath)

	// 9. Deterministic graceful teardown: stop emitter (releases all virtual keys),
	// wait for goroutines, then defer closes ungrab physical keyboards & destroy uinput.
	cancel()
	rb.Close()
	wg.Wait()
	<-ctrlDone

	stats := s.engine.Stats()
	s.logf("stopped (enqueued=%d emitted=%d filtered_repeats=%d dropped=%d)",
		stats.Enqueued, stats.Emitted, stats.FilteredRepeats, stats.Dropped)

	if loopErr != nil && !errors.Is(loopErr, context.Canceled) {
		return loopErr
	}
	return nil
}

// RunFDLoop runs the raw epoll -> InputEvent -> scheduler pipeline over an
// arbitrary set of readable Linux file descriptors (such as pipes or evdev fds).
// This enables full end-to-end syscall/epoll integration testing without root
// privileges or kernel /dev/uinput access.
func RunFDLoop(ctx context.Context, inputFDs []int, eng *scheduler.Engine) error {
	epfd, err := syscall.EpollCreate1(syscall.EPOLL_CLOEXEC)
	if err != nil {
		return fmt.Errorf("epoll_create1: %w", err)
	}
	defer linuxinput.Close(epfd)

	stopR, stopW, err := linuxinput.Pipe2(syscall.O_NONBLOCK | syscall.O_CLOEXEC)
	if err != nil {
		return fmt.Errorf("pipe2: %w", err)
	}
	defer linuxinput.Close(stopR)
	defer linuxinput.Close(stopW)

	if err := epollAdd(epfd, stopR); err != nil {
		return err
	}

	active := make(map[int]struct{}, len(inputFDs))
	for _, fd := range inputFDs {
		if err := epollAdd(epfd, fd); err != nil {
			return err
		}
		active[fd] = struct{}{}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		<-ctx.Done()
		var b [1]byte
		_ = linuxinput.WriteAll(stopW, b[:])
	}()
	defer func() { <-done }()

	var epEvents [16]syscall.EpollEvent
	var evBuf [32]linuxinput.InputEvent

	for len(active) > 0 {
		n, err := syscall.EpollWait(epfd, epEvents[:], -1)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return err
		}
		for i := 0; i < n; i++ {
			fd := int(epEvents[i].Fd)
			if fd == stopR {
				return nil
			}
			for {
				count, rerr := linuxinput.ReadEvents(fd, evBuf[:])
				if count > 0 {
					for j := 0; j < count; j++ {
						if evBuf[j].Type == linuxinput.EvKey {
							eng.Enqueue(evBuf[j].Code, evBuf[j].Value)
						}
					}
				}
				if rerr != nil {
					if errors.Is(rerr, syscall.EAGAIN) || errors.Is(rerr, syscall.EWOULDBLOCK) {
						break
					}
					_ = syscall.EpollCtl(epfd, syscall.EPOLL_CTL_DEL, fd, nil)
					delete(active, fd)
					break
				}
				if count == 0 {
					// EOF on pipe/stream.
					_ = syscall.EpollCtl(epfd, syscall.EPOLL_CTL_DEL, fd, nil)
					delete(active, fd)
					break
				}
			}
		}
	}
	return nil
}

func (s *Service) epollLoop(
	ctx context.Context,
	epfd, stopR, inotifyFD int,
	devices map[int]*linuxinput.EvdevDevice,
	byPath map[string]int,
) error {
	var epEvents [16]syscall.EpollEvent
	var evBuf [32]linuxinput.InputEvent
	var inotifyBuf [1024]byte

	for {
		n, err := syscall.EpollWait(epfd, epEvents[:], -1)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return fmt.Errorf("epoll_wait: %w", err)
		}

		for i := 0; i < n; i++ {
			fd := int(epEvents[i].Fd)
			mask := epEvents[i].Events

			if fd == stopR {
				return nil
			}

			if fd == inotifyFD {
				s.handleHotplug(ctx, epfd, inotifyFD, inotifyBuf[:], devices, byPath)
				continue
			}

			dev, ok := devices[fd]
			if !ok {
				continue
			}

			if mask&(syscall.EPOLLERR|syscall.EPOLLHUP) != 0 {
				s.removeDevice(epfd, dev, devices, byPath)
				continue
			}

			if !s.drainEvdev(dev, evBuf[:]) {
				s.removeDevice(epfd, dev, devices, byPath)
			}
		}
	}
}

func (s *Service) drainEvdev(dev *linuxinput.EvdevDevice, evBuf []linuxinput.InputEvent) bool {
	for {
		count, err := dev.ReadEvents(evBuf)
		if err != nil {
			if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EWOULDBLOCK) {
				return true
			}
			if errors.Is(err, syscall.ENODEV) {
				return false
			}
			s.debugf("read error on %s: %v", dev.Path(), err)
			return false
		}
		if count == 0 {
			return true
		}
		for i := 0; i < count; i++ {
			ev := evBuf[i]
			if ev.Type == linuxinput.EvKey {
				s.engine.Enqueue(ev.Code, ev.Value)
			}
		}
	}
}

func (s *Service) removeDevice(
	epfd int,
	dev *linuxinput.EvdevDevice,
	devices map[int]*linuxinput.EvdevDevice,
	byPath map[string]int,
) {
	_ = syscall.EpollCtl(epfd, syscall.EPOLL_CTL_DEL, dev.FD(), nil)
	delete(devices, dev.FD())
	delete(byPath, dev.Path())
	_ = dev.Close()
	// Ensure no key held when the keyboard disconnected stays stuck pressed.
	s.engine.EnqueueReleaseAllPhysical()
	s.logf("detached %s (%s)", dev.Path(), dev.Name())
}

func (s *Service) handleHotplug(
	ctx context.Context,
	epfd, inotifyFD int,
	buf []byte,
	devices map[int]*linuxinput.EvdevDevice,
	byPath map[string]int,
) {
	for {
		n, err := linuxinput.Read(inotifyFD, buf)
		if err != nil {
			return
		}
		if n <= 0 {
			return
		}
		linuxinput.ForEachInotifyName(buf[:n], func(name string) {
			if !linuxinput.IsEventNodeName(name) {
				return
			}
			fullPath := filepath.Join(s.cfg.InputDir, name)
			if _, exists := byPath[fullPath]; exists {
				return
			}
			dev, err := linuxinput.OpenEvdev(fullPath)
			if err != nil {
				return
			}
			if linuxinput.IsOwnVirtualDevice(dev.Name(), dev.ID()) || !dev.IsKeyboard() {
				_ = dev.Close()
				return
			}
			_ = dev.WaitKeysReleased(ctx, s.cfg.GrabWait)
			if err := dev.Grab(); err != nil {
				s.debugf("hotplug grab failed %s: %v", fullPath, err)
				_ = dev.Close()
				return
			}
			if err := epollAdd(epfd, dev.FD()); err != nil {
				_ = dev.Close()
				return
			}
			devices[dev.FD()] = dev
			byPath[fullPath] = dev.FD()
			s.logf("hotplugged and grabbed %s (%s)", fullPath, dev.Name())
		})
	}
}

// ReloadConfig reloads mutable delay/repeat settings from cfg.ConfigPath.
func (s *Service) reloadConfig() {
	if s.cfg.ConfigPath == "" || s.engine == nil {
		return
	}
	next := config.Default()
	next.ConfigPath = s.cfg.ConfigPath
	if err := next.ApplyFile(s.cfg.ConfigPath); err != nil {
		s.logf("reload failed: %v (keeping active settings)", err)
		return
	}
	if err := next.Validate(); err != nil {
		s.logf("reload rejected invalid config: %v (keeping active settings)", err)
		return
	}
	if err := s.engine.Delay().SetRange(next.MinDelay, next.MaxDelay); err != nil {
		s.logf("reload failed to update delay: %v", err)
		return
	}
	s.engine.SetForwardRepeats(next.ForwardRepeats)
	s.logf("reloaded config from %s (delay=%dms..%dms, forward_repeats=%v)",
		s.cfg.ConfigPath,
		next.MinDelay/time.Millisecond,
		next.MaxDelay/time.Millisecond,
		next.ForwardRepeats,
	)
}

func epollAdd(epfd, fd int) error {
	ev := syscall.EpollEvent{
		Events: syscall.EPOLLIN,
		Fd:     int32(fd),
	}
	return syscall.EpollCtl(epfd, syscall.EPOLL_CTL_ADD, fd, &ev)
}

func mergeBits(dst, src []byte) {
	n := len(dst)
	if len(src) < n {
		n = len(src)
	}
	for i := 0; i < n; i++ {
		dst[i] |= src[i]
	}
}
