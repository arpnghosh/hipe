# hipe

**hipe** (*Human Input Privacy Engine*) is a zero-dependency, ultra-low-memory Linux daemon written in Go that defends against **keystroke dynamics** (typing biometrics) fingerprinting.

It intercepts raw physical keyboard events from Linux `evdev`, blocks them from reaching applications directly, queues them in a bounded FIFO ring buffer, and re-emits them through a virtual `/dev/uinput` keyboard with cryptographically randomized delays.

> [!CAUTION]
> This project is still in it's early stages of development and may contain bugs. 

---

## Why Keystroke Dynamics Privacy Matters

**Keystroke dynamics** is a behavioral biometric that identifies or tracks users not by *what* they type, but by *how* they type—down to millisecond precision:

- **Dwell time (hold time):** how long a key stays pressed (`KEY_DOWN` -> `KEY_UP`).
- **Flight time (digraph/trigraph latency):** the elapsed time between releasing one key and pressing the next (as well as down-to-down and up-to-up intervals).
- **Typing cadence:** consistent timing patterns across common character pairs.

Websites and malicious scripts can passively record `keydown`/`keyup` timestamps in JavaScript to fingerprint and deanonymize users across sessions—even when using a VPN or Tor.

**How `hipe` mitigates this:** every key press and release is blocked at the kernel input layer, queued in strict FIFO order, and emitted after an independent, unbiased random delay drawn from `[min_delay_ms, max_delay_ms]` using `crypto/rand`. Because both key-down and key-up receive independent random delays, both **dwell time** and **flight time** are continuously obfuscated while preserving exact typing order and modifier chords (`Shift+A`, `Ctrl+C`, etc.).

---

## Architecture

```mermaid
flowchart TD
    KBD["Physical Keyboard(s) (/dev/input/eventX)"]

    subgraph HIPE["hipe Daemon (Zero-Alloc Hot Path)"]
        direction TB
        EPOLL["Single epoll(7) Reader Loop (+ inotify(7) hotplug watcher)"]
        QUEUE["Bounded FIFO Ring Buffer (fixed pre-allocated memory, release headroom)"]
        SCHED["CSPRNG Delay Scheduler (single reusable time.Timer, crypto/rand)"]
    end

    UINPUT["Virtual Keyboard (/dev/uinput)"]
    APPS["Compositor / Display Server / TTY / Applications"]

    KBD -->|"openat(2) + EVIOCGRAB(1) — blocks raw events"| EPOLL
    EPOLL -->|"zero-alloc read(2) into [32]InputEvent"| QUEUE
    QUEUE -->|"strict FIFO ordering, zero heap allocations"| SCHED
    SCHED -->|"emitAt = max(arrivedAt, lastEmitAt) + Uniform(minDelay, maxDelay)"| UINPUT
    UINPUT -->|"atomic write(2) of [EV_KEY, EV_SYN/SYN_REPORT]"| APPS
```

## Linux Syscalls & Why `ioctl` Is Required

`hipe` uses **zero third-party dependencies**—not even `golang.org/x/sys` or CGo (`libevdev`). All Linux kernel interactions are implemented directly in [`internal/linuxinput`](internal/linuxinput) using raw `syscall.Syscall` / `syscall.Syscall6` invocations (`openat`, `read`, `write`, `close`, `ioctl`, `pipe2`, `epoll`, `inotify`).

**Yes — `ioctl(2)` is strictly required** for both sides of the Linux input subsystem because `read(2)` and `write(2)` only transfer `struct input_event` streams; device control, grabbing, capability discovery, and virtual device creation are only exposed by the kernel via `ioctl(2)`:

### `evdev` (`/dev/input/eventX`) `ioctl` calls

| `ioctl` | Purpose in `hipe` |
| :--- | :--- |
| `EVIOCGRAB` | **Critical:** exclusively grabs a physical keyboard (`arg=1`) so the kernel **blocks** raw keystrokes from reaching X11, Wayland, or TTY directly. Released (`arg=0`) cleanly on shutdown. |
| `EVIOCGNAME(len)` | Reads the device name so `hipe` logs readable names and skips its own virtual keyboard (`hipe-virtual-keyboard`) to prevent infinite feedback loops. |
| `EVIOCGID` | Reads `struct input_id` (`bustype`, `vendor`, `product`, `version`) for device identification and self-grab loop protection. |
| `EVIOCGBIT(ev, len)` | Queries supported event types (`EV_KEY`) and key bitmasks so auto-discovery grabs real typing keyboards and ignores mice, power buttons, and lid switches. |
| `EVIOCGKEY(len)` | Reads the currently held key bitmap before `EVIOCGRAB` so `hipe` waits until held keys (such as `Enter` when launching from a terminal) are released before grabbing. |

### `uinput` (`/dev/uinput`) `ioctl` calls

| `ioctl` | Purpose in `hipe` |
| :--- | :--- |
| `UI_SET_EVBIT` | Enables `EV_SYN`, `EV_KEY`, and (when `forward_repeats=false`) `EV_REP` on the virtual keyboard. |
| `UI_SET_KEYBIT` | Registers supported keyboard keycodes (`KEY_ESC..248` plus extended keyboard keys, excluding mouse `BTN_*` codes so `libinput` classifies the device strictly as a keyboard). |
| `UI_DEV_SETUP` | Configures virtual keyboard name and `struct input_id` (automatically falls back to legacy `struct uinput_user_dev` via `write(2)` on pre-4.5 kernels). |
| `UI_DEV_CREATE` | Instantiates the virtual keyboard device node in the kernel. |
| `UI_DEV_DESTROY` | Cleanly destroys the virtual keyboard on shutdown. |

---

## Delay Configuration & Tuning

Every intercepted `EV_KEY` event waits an independent random duration sampled uniformly from `[min_delay_ms, max_delay_ms]` using `crypto/rand` with unbiased rejection sampling:

- **Default:** `min_delay_ms = 15`, `max_delay_ms = 75` (mean `45 ms`, dwell/flight perturbation up to `±60 ms`) — strong protection against keystroke classifiers while staying responsive for everyday typing.
- **Hard safety bounds:** `0 ms` to `500 ms` per event (prevents accidental multi-second lockout from misconfiguration).
- **Fixed delay mode:** set `min_delay_ms == max_delay_ms` (e.g., both `30`) for a constant inter-event delay.
- **Live adjustment without restarting:** edit `/etc/hipe/hipe.conf` and send `SIGHUP` (e.g., `sudo systemctl reload hipe` or `sudo kill -HUP $(pidof hipe)`). Invalid configs are rejected safely without disrupting active typing.

### Configuration Precedence

Settings are merged in standard Unix daemon order:

```text
Built-in defaults  <  /etc/hipe/hipe.conf  <  HIPE_* environment variables  <  CLI flags
```

### Configuration Options

| Config Key (`hipe.conf`) | Env Variable | CLI Flag | Default | Description |
| :--- | :--- | :--- | :--- | :--- |
| `min_delay_ms` | `HIPE_MIN_DELAY_MS` | `-min-delay` | `15` | Minimum delay per key event in ms (`0..500`). |
| `max_delay_ms` | `HIPE_MAX_DELAY_MS` | `-max-delay` | `75` | Maximum delay per key event in ms (`0..500`). |
| `devices` | `HIPE_DEVICES` | `-devices` | *(auto)* | Comma-separated `/dev/input/eventX` list (empty = auto-discover). |
| `input_dir` | `HIPE_INPUT_DIR` | `-input-dir` | `/dev/input` | Directory containing evdev event nodes. |
| `hotplug` | `HIPE_HOTPLUG` | `-hotplug` | `true` | Watch `input_dir` via `inotify` for newly attached keyboards. |
| `queue_size` | `HIPE_QUEUE_SIZE` | `-queue-size` | `256` | Fixed ring-buffer capacity (`32..4096`). |
| `forward_repeats` | `HIPE_FORWARD_REPEATS` | `-forward-repeats` | `false` | Forward raw hardware repeats (`value=2`). Keeping `false` enables `EV_REP` on `uinput` so compositors/TTY handle smooth repeats without flooding the queue or leaking hardware repeat rate. |
| `grab_wait_ms` | `HIPE_GRAB_WAIT_MS` | `-grab-wait` | `2000` | Max ms to wait for held physical keys to release before `EVIOCGRAB`. |
| `virtual_name` | `HIPE_VIRTUAL_NAME` | `-virtual-name` | `hipe-virtual-keyboard` | Name of the virtual keyboard device. |
| `rescue_keys` | `HIPE_RESCUE_KEYS` | `-rescue-keys` | `LEFTSHIFT,RIGHTSHIFT,ESC` | Emergency stop chord (`none` to disable). |
| `verbose` | `HIPE_VERBOSE` | `-verbose` | `false` | Enable verbose operational logging. |
| — | `HIPE_CONFIG` | `-config` | `/etc/hipe/hipe.conf` | Path to key=value configuration file. |
| — | — | `-list-devices` | `false` | List detected physical keyboard devices and exit. |
| — | — | `-version` | `false` | Print version and exit. |

---

## Building from Source

Requires **Go 1.24+** on Linux (`amd64`, `arm64`, `386`, `arm`, `riscv64`).

```bash
# Build stripped static binary (CGO_ENABLED=0, ~2.1 MB)
make build

# Inspect detected keyboards (requires read access to /dev/input/event*)
sudo ./bin/hipe -list-devices

# Run directly in foreground for quick testing
sudo ./bin/hipe -min-delay 15 -max-delay 75 -verbose
```

---

## Installing as a Linux Service

### 1. Prepare Kernel Module & Unprivileged User (Recommended)

`hipe` does **not** need to run as `root`. Create a dedicated system user in the `input` group and install the udev rule so it can access `/dev/input/event*` and `/dev/uinput`:

```bash
# Ensure the uinput kernel module loads at boot
sudo modprobe uinput
echo uinput | sudo tee /etc/modules-load.d/uinput.conf

# Create unprivileged service account
sudo useradd --system --no-create-home --shell /usr/sbin/nologin --groups input hipe

# Install binary, /etc/hipe/hipe.conf, and udev rule
sudo make install
sudo udevadm control --reload-rules
sudo udevadm trigger /dev/uinput
```

### 2. Enable for Your Init System

#### systemd (Arch, Debian, Ubuntu, Fedora, RHEL, openSUSE)

```bash
sudo make install-systemd
sudo systemctl daemon-reload
sudo systemctl enable --now hipe.service

# Adjust delays live after editing /etc/hipe/hipe.conf
sudo systemctl reload hipe

# View status and logs
systemctl status hipe.service
journalctl -u hipe.service -f
```

> The systemd unit enforces `PrivateNetwork=yes`, `RestrictAddressFamilies=none`, `ProtectSystem=strict`, `DevicePolicy=closed` (only `/dev/uinput` and `char-input`), and `MemoryMax=16M`, guaranteeing at the kernel level that `hipe` cannot access the network or unrelated files.

#### OpenRC (Alpine, Gentoo, Artix)

```bash
sudo make install-openrc
sudo rc-update add hipe default
sudo rc-service hipe start

# Live reload after editing /etc/hipe/hipe.conf
sudo rc-service hipe reload
```

#### runit (Void Linux, Artix)

```bash
sudo make install-runit
sudo ln -s /etc/sv/hipe /var/service/hipe

# Live reload
sudo sv hup hipe
```

#### SysVinit (Devuan, Debian SysV)

```bash
sudo make install-sysvinit
sudo update-rc.d hipe defaults
sudo service hipe start

# Live reload
sudo service hipe reload
```

#### s6 / s6-rc (Artix, Alpine)

```bash
sudo make install-s6
# Add hipe to your s6-rc bundle or supervise /etc/s6/sv/hipe:
sudo s6-svc -u /run/service/hipe

# Live reload (SIGHUP)
sudo s6-svc -h /run/service/hipe
```

---

## Memory Footprint & Performance

`hipe` is engineered to stay invisible in RAM:

- **Zero allocations on the hot path:** raw `read(2)`/`write(2)`, FIFO ring buffer `Push`/`Pop`, `crypto/rand` pooled delay sampling, and `Engine.Enqueue` all run at **`0 B/op`, `0 allocs/op`**.
- **Bounded memory:** fixed pre-allocated ring buffer (default 256 events ≈ 8 KiB), embedded `[32]InputEvent` read batch, embedded `[2]InputEvent` write buffer, and `[96]byte` key-state bitsets.
- **Minimal concurrency:** 1 `epoll` loop multiplexing all physical keyboards + `inotify` hotplug + wakeup pipe, and 1 emitter goroutine using a single reusable `time.Timer`.
- **Runtime tuning:** defaults to `GOGC=20` and `GOMEMLIMIT=4MiB` (overrideable via environment variables).

Measured benchmarks (`make bench`):

```text
BenchmarkWriteReadEvents       632 ns/op    0 B/op    0 allocs/op
BenchmarkRingBufferPushPop      32 ns/op    0 B/op    0 allocs/op
BenchmarkRandomDelayNext        37 ns/op    0 B/op    0 allocs/op
BenchmarkEngineEnqueue          83 ns/op    0 B/op    0 allocs/op
```

---

## Safety Features

- **Emergency Rescue Chord:** pressing `LeftShift + RightShift + Esc` simultaneously (evaluated on raw physical input before queueing) immediately stops `hipe`, releases all held virtual keys, and ungrabs all keyboards—so you can never be locked out even with high delay settings. Set `rescue_keys = none` to disable.
- **No Stuck Keys on Startup:** polls `EVIOCGKEY` before `EVIOCGRAB` so keys held while launching (e.g., `Enter`) are released first.
- **No Stuck Keys on Shutdown or Unplug:** tracks every depressed virtual key in a 96-byte bitmap and emits synthetic `KEY_UP` events on `SIGTERM`/`SIGINT` or device disconnect (`ENODEV`), plus reserves queue headroom strictly for `KEY_UP` events during bursts.
- **Feedback-Loop Protection:** automatically skips any evdev node matching `hipe`'s virtual keyboard name or `InputID`.

---

## Testing

```bash
# Static analysis
make vet

# Unit + end-to-end epoll/pipe integration tests with Go race detector
make race

# Zero-allocation benchmarks
make bench
```

---

## License

This project is licensed under the MIT License — see the [LICENSE](LICENSE) file for details.
