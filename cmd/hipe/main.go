//go:build linux

// Command hipe is a low-memory Linux privacy daemon that defends against
// keystroke dynamics fingerprinting by blocking raw evdev keyboard events,
// queueing them in FIFO order, and re-emitting them through a virtual uinput
// keyboard with cryptographically randomized delays.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"runtime/debug"
	"syscall"

	"github.com/arpnghosh/hipe/internal/app"
)

func main() {
	tuneLowMemoryRuntime()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	reloadCh := make(chan os.Signal, 1)
	signal.Notify(reloadCh, syscall.SIGHUP)
	defer signal.Stop(reloadCh)

	if err := app.RunWithReload(ctx, os.Args[1:], os.Stdout, reloadCh); err != nil {
		fmt.Fprintf(os.Stderr, "hipe: %v\n", err)
		os.Exit(1)
	}
}

// tuneLowMemoryRuntime configures aggressive GC and a 4 MiB soft heap limit
// unless the operator explicitly overrides GOGC or GOMEMLIMIT.
func tuneLowMemoryRuntime() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(20)
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(4 << 20)
	}
}
