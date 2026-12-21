//go:build linux

// Package config handles hipe's zero-dependency configuration loading from
// defaults, key=value config files, environment variables, and CLI flags,
// including safe live reloads via SIGHUP.
package config

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/arpnghosh/hipe/internal/linuxinput"
	"github.com/arpnghosh/hipe/internal/queue"
	"github.com/arpnghosh/hipe/internal/scheduler"
)

// DefaultConfigPath is the standard system configuration file location.
const DefaultConfigPath = "/etc/hipe/hipe.conf"

// MaxQueueSize bounds queue memory strictly even if misconfigured.
const MaxQueueSize = 4096

// Config holds all runtime settings for the hipe service.
type Config struct {
	ConfigPath     string
	MinDelay       time.Duration
	MaxDelay       time.Duration
	Devices        []string
	InputDir       string
	Hotplug        bool
	QueueSize      int
	ForwardRepeats bool
	GrabWait       time.Duration
	VirtualName    string
	RescueKeys     []uint16
	Verbose        bool
	ListDevices    bool
	ShowVersion    bool
}

// Default returns a Config populated with safe, privacy-oriented defaults.
func Default() Config {
	return Config{
		ConfigPath:     DefaultConfigPath,
		MinDelay:       scheduler.DefaultMinDelay,
		MaxDelay:       scheduler.DefaultMaxDelay,
		InputDir:       linuxinput.DefaultInputDir,
		Hotplug:        true,
		QueueSize:      queue.DefaultCapacity,
		ForwardRepeats: false,
		GrabWait:       2 * time.Second,
		VirtualName:    linuxinput.DefaultVirtualName,
		RescueKeys: []uint16{
			linuxinput.KeyLeftShift,
			linuxinput.KeyRightShift,
			linuxinput.KeyEsc,
		},
	}
}

// Validate checks all configuration fields against hard safety bounds.
func (c Config) Validate() error {
	if err := scheduler.ValidateDelayRange(c.MinDelay, c.MaxDelay); err != nil {
		return err
	}
	if c.QueueSize < queue.MinCapacity || c.QueueSize > MaxQueueSize {
		return fmt.Errorf("queue_size %d out of range [%d, %d]", c.QueueSize, queue.MinCapacity, MaxQueueSize)
	}
	if c.GrabWait < 0 || c.GrabWait > 30*time.Second {
		return fmt.Errorf("grab_wait %v out of range [0s, 30s]", c.GrabWait)
	}
	if c.VirtualName == "" || len(c.VirtualName) >= linuxinput.UinputMaxNameSize {
		return fmt.Errorf("virtual_name length must be between 1 and %d bytes", linuxinput.UinputMaxNameSize-1)
	}
	return nil
}

// Load merges configuration in precedence order:
// Defaults < Config file < Environment variables < CLI flags.
func Load(args []string, getenv func(string) string, stderr io.Writer) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := Default()

	// Pre-scan args/env for config file path so CLI/env values override file values.
	configPath := DefaultConfigPath
	explicitConfig := false
	if envPath := strings.TrimSpace(getenv("HIPE_CONFIG")); envPath != "" {
		configPath = envPath
		explicitConfig = true
	}
	if flagPath, found := extractConfigFlag(args); found {
		configPath = flagPath
		explicitConfig = true
	}
	cfg.ConfigPath = configPath

	if configPath != "" {
		if err := cfg.ApplyFile(configPath); err != nil {
			if explicitConfig || !errors.Is(err, os.ErrNotExist) {
				return Config{}, err
			}
		}
	}

	if err := cfg.ApplyEnv(getenv); err != nil {
		return Config{}, err
	}

	if err := cfg.ApplyFlags(args, stderr); err != nil {
		return Config{}, err
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// ApplyFile reads a simple key=value config file (supporting # and ; comments).
func (c *Config) ApplyFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open config %s: %w", path, err)
	}
	defer f.Close()
	return c.ApplyReader(f)
}

// ApplyReader parses key=value lines from r and updates c.
func (c *Config) ApplyReader(r io.Reader) error {
	scanner := bufio.NewScanner(r)
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return fmt.Errorf("config line %d: expected key=value", lineNum)
		}
		key = strings.ToLower(strings.TrimSpace(key))
		val = strings.TrimSpace(val)
		// Strip matching quotes if present.
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if err := c.applyKeyValue(key, val); err != nil {
			return fmt.Errorf("config line %d (%s): %w", lineNum, key, err)
		}
	}
	return scanner.Err()
}

// ApplyEnv overlays HIPE_* environment variables onto c.
func (c *Config) ApplyEnv(getenv func(string) string) error {
	pairs := []struct {
		env string
		key string
	}{
		{"HIPE_MIN_DELAY_MS", "min_delay_ms"},
		{"HIPE_MAX_DELAY_MS", "max_delay_ms"},
		{"HIPE_DEVICES", "devices"},
		{"HIPE_INPUT_DIR", "input_dir"},
		{"HIPE_HOTPLUG", "hotplug"},
		{"HIPE_QUEUE_SIZE", "queue_size"},
		{"HIPE_FORWARD_REPEATS", "forward_repeats"},
		{"HIPE_GRAB_WAIT_MS", "grab_wait_ms"},
		{"HIPE_VIRTUAL_NAME", "virtual_name"},
		{"HIPE_RESCUE_KEYS", "rescue_keys"},
		{"HIPE_VERBOSE", "verbose"},
	}
	for _, p := range pairs {
		if v := strings.TrimSpace(getenv(p.env)); v != "" {
			if err := c.applyKeyValue(p.key, v); err != nil {
				return fmt.Errorf("env %s: %w", p.env, err)
			}
		}
	}
	return nil
}

// ApplyFlags parses CLI flags, overriding only flags explicitly supplied in args.
func (c *Config) ApplyFlags(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("hipe", flag.ContinueOnError)
	if stderr != nil {
		fs.SetOutput(stderr)
	}

	var (
		configPath     = c.ConfigPath
		minDelayMS     = int(c.MinDelay / time.Millisecond)
		maxDelayMS     = int(c.MaxDelay / time.Millisecond)
		devicesCSV     = strings.Join(c.Devices, ",")
		inputDir       = c.InputDir
		hotplug        = c.Hotplug
		queueSize      = c.QueueSize
		forwardRepeats = c.ForwardRepeats
		grabWaitMS     = int(c.GrabWait / time.Millisecond)
		virtualName    = c.VirtualName
		rescueCSV      = FormatRescueKeys(c.RescueKeys)
		verbose        = c.Verbose
		listDevices    = false
		showVersion    = false
	)

	fs.StringVar(&configPath, "config", configPath, "path to key=value config file")
	fs.IntVar(&minDelayMS, "min-delay", minDelayMS, "minimum per-key-event delay in milliseconds (0..500)")
	fs.IntVar(&maxDelayMS, "max-delay", maxDelayMS, "maximum per-key-event delay in milliseconds (0..500)")
	fs.StringVar(&devicesCSV, "devices", devicesCSV, "comma-separated /dev/input/eventX paths (empty = auto-discover)")
	fs.StringVar(&inputDir, "input-dir", inputDir, "directory containing Linux evdev event nodes")
	fs.BoolVar(&hotplug, "hotplug", hotplug, "watch input-dir for newly plugged keyboards")
	fs.IntVar(&queueSize, "queue-size", queueSize, "fixed ring-buffer capacity (32..4096)")
	fs.BoolVar(&forwardRepeats, "forward-repeats", forwardRepeats, "forward hardware autorepeat (value=2) events instead of letting uinput/compositor repeat")
	fs.IntVar(&grabWaitMS, "grab-wait", grabWaitMS, "milliseconds to wait for held keys to release before EVIOCGRAB")
	fs.StringVar(&virtualName, "virtual-name", virtualName, "name of the created uinput virtual keyboard")
	fs.StringVar(&rescueCSV, "rescue-keys", rescueCSV, "comma-separated emergency stop chord (or 'none' to disable)")
	fs.BoolVar(&verbose, "verbose", verbose, "enable verbose operational logging")
	fs.BoolVar(&listDevices, "list-devices", false, "list detected keyboard devices and exit")
	fs.BoolVar(&showVersion, "version", false, "print version and exit")

	if err := fs.Parse(args); err != nil {
		return err
	}

	c.ConfigPath = configPath
	c.MinDelay = time.Duration(minDelayMS) * time.Millisecond
	c.MaxDelay = time.Duration(maxDelayMS) * time.Millisecond
	c.Devices = splitCSV(devicesCSV)
	c.InputDir = inputDir
	c.Hotplug = hotplug
	c.QueueSize = queueSize
	c.ForwardRepeats = forwardRepeats
	c.GrabWait = time.Duration(grabWaitMS) * time.Millisecond
	c.VirtualName = virtualName
	c.Verbose = verbose
	c.ListDevices = listDevices
	c.ShowVersion = showVersion

	keys, err := ParseRescueKeys(rescueCSV)
	if err != nil {
		return fmt.Errorf("-rescue-keys: %w", err)
	}
	c.RescueKeys = keys
	return nil
}

func (c *Config) applyKeyValue(key, val string) error {
	switch key {
	case "min_delay_ms":
		ms, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		c.MinDelay = time.Duration(ms) * time.Millisecond
	case "max_delay_ms":
		ms, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		c.MaxDelay = time.Duration(ms) * time.Millisecond
	case "devices":
		c.Devices = splitCSV(val)
	case "input_dir":
		if val != "" {
			c.InputDir = val
		}
	case "hotplug":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return err
		}
		c.Hotplug = b
	case "queue_size":
		n, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		c.QueueSize = n
	case "forward_repeats":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return err
		}
		c.ForwardRepeats = b
	case "grab_wait_ms":
		ms, err := strconv.Atoi(val)
		if err != nil {
			return err
		}
		c.GrabWait = time.Duration(ms) * time.Millisecond
	case "virtual_name":
		c.VirtualName = val
	case "rescue_keys":
		keys, err := ParseRescueKeys(val)
		if err != nil {
			return err
		}
		c.RescueKeys = keys
	case "verbose":
		b, err := strconv.ParseBool(val)
		if err != nil {
			return err
		}
		c.Verbose = b
	default:
		return fmt.Errorf("unknown option %q", key)
	}
	return nil
}

func extractConfigFlag(args []string) (string, bool) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if a == "-config" || a == "--config" {
			if i+1 < len(args) {
				return args[i+1], true
			}
			return "", true
		}
		if strings.HasPrefix(a, "-config=") {
			return strings.TrimPrefix(a, "-config="), true
		}
		if strings.HasPrefix(a, "--config=") {
			return strings.TrimPrefix(a, "--config="), true
		}
	}
	return "", false
}

func splitCSV(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

var keyNameToCode = map[string]uint16{
	"ESC":        linuxinput.KeyEsc,
	"BACKSPACE":  linuxinput.KeyBackspace,
	"TAB":        linuxinput.KeyTab,
	"ENTER":      linuxinput.KeyEnter,
	"SPACE":      linuxinput.KeySpace,
	"LEFTCTRL":   linuxinput.KeyLeftCtrl,
	"RIGHTCTRL":  linuxinput.KeyRightCtrl,
	"LEFTSHIFT":  linuxinput.KeyLeftShift,
	"RIGHTSHIFT": linuxinput.KeyRightShift,
	"LEFTALT":    linuxinput.KeyLeftAlt,
	"RIGHTALT":   linuxinput.KeyRightAlt,
	"LEFTMETA":   linuxinput.KeyLeftMeta,
	"RIGHTMETA":  linuxinput.KeyRightMeta,
}

var codeToKeyName = map[uint16]string{
	linuxinput.KeyEsc:        "ESC",
	linuxinput.KeyBackspace:  "BACKSPACE",
	linuxinput.KeyTab:        "TAB",
	linuxinput.KeyEnter:      "ENTER",
	linuxinput.KeySpace:      "SPACE",
	linuxinput.KeyLeftCtrl:   "LEFTCTRL",
	linuxinput.KeyRightCtrl:  "RIGHTCTRL",
	linuxinput.KeyLeftShift:  "LEFTSHIFT",
	linuxinput.KeyRightShift: "RIGHTSHIFT",
	linuxinput.KeyLeftAlt:    "LEFTALT",
	linuxinput.KeyRightAlt:   "RIGHTALT",
	linuxinput.KeyLeftMeta:   "LEFTMETA",
	linuxinput.KeyRightMeta:  "RIGHTMETA",
}

// ParseRescueKeys parses a comma-separated list of rescue key names or numeric
// Linux keycodes (or "none" / empty string to disable the rescue chord).
func ParseRescueKeys(s string) ([]uint16, error) {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" || strings.EqualFold(trimmed, "none") {
		return nil, nil
	}
	parts := splitCSV(trimmed)
	keys := make([]uint16, 0, len(parts))
	for _, p := range parts {
		upper := strings.ToUpper(strings.TrimPrefix(strings.ToUpper(p), "KEY_"))
		if code, ok := keyNameToCode[upper]; ok {
			keys = append(keys, code)
			continue
		}
		n, err := strconv.Atoi(p)
		if err != nil || n <= 0 || n > int(linuxinput.KeyMax) {
			return nil, fmt.Errorf("unknown rescue key %q", p)
		}
		keys = append(keys, uint16(n))
	}
	return keys, nil
}

// FormatRescueKeys renders rescue key codes back into a human-readable CSV string.
func FormatRescueKeys(keys []uint16) string {
	if len(keys) == 0 {
		return "none"
	}
	parts := make([]string, len(keys))
	for i, k := range keys {
		if name, ok := codeToKeyName[k]; ok {
			parts[i] = name
		} else {
			parts[i] = strconv.Itoa(int(k))
		}
	}
	return strings.Join(parts, ",")
}
