//go:build linux

package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/arpnghosh/hipe/internal/linuxinput"
)

func TestDefaultConfigValid(t *testing.T) {
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Default().Validate() failed: %v", err)
	}
}

func TestConfigPrecedenceFileEnvFlags(t *testing.T) {
	dir := t.TempDir()
	confPath := filepath.Join(dir, "hipe.conf")
	content := `
# Sample config
min_delay_ms = 20
max_delay_ms = 90
queue_size = 512
forward_repeats = true
hotplug = false
rescue_keys = LEFTCTRL,LEFTALT,BACKSPACE
`
	if err := os.WriteFile(confPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	env := map[string]string{
		"HIPE_MIN_DELAY_MS": "25",
		"HIPE_QUEUE_SIZE":   "128",
	}
	getenv := func(k string) string { return env[k] }

	var stderr bytes.Buffer
	cfg, err := Load(
		[]string{"-config", confPath, "-max-delay", "60"},
		getenv,
		&stderr,
	)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}

	// File set min=20, env overrode min=25.
	if cfg.MinDelay != 25*time.Millisecond {
		t.Errorf("MinDelay = %v, want 25ms", cfg.MinDelay)
	}
	// File set max=90, CLI flag overrode max=60.
	if cfg.MaxDelay != 60*time.Millisecond {
		t.Errorf("MaxDelay = %v, want 60ms", cfg.MaxDelay)
	}
	// File set queue_size=512, env overrode 128.
	if cfg.QueueSize != 128 {
		t.Errorf("QueueSize = %d, want 128", cfg.QueueSize)
	}
	// From file.
	if !cfg.ForwardRepeats {
		t.Error("ForwardRepeats = false, want true")
	}
	if cfg.Hotplug {
		t.Error("Hotplug = true, want false")
	}
	wantRescue := []uint16{linuxinput.KeyLeftCtrl, linuxinput.KeyLeftAlt, linuxinput.KeyBackspace}
	if len(cfg.RescueKeys) != len(wantRescue) {
		t.Fatalf("RescueKeys = %v, want %v", cfg.RescueKeys, wantRescue)
	}
	for i := range wantRescue {
		if cfg.RescueKeys[i] != wantRescue[i] {
			t.Errorf("RescueKeys[%d] = %d, want %d", i, cfg.RescueKeys[i], wantRescue[i])
		}
	}
}

func TestConfigValidationErrors(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"min > max", []string{"-min-delay", "100", "-max-delay", "50"}},
		{"max above 500ms", []string{"-max-delay", "600"}},
		{"negative min", []string{"-min-delay", "-5"}},
		{"queue too small", []string{"-queue-size", "4"}},
		{"queue too large", []string{"-queue-size", "99999"}},
		{"missing explicit config", []string{"-config", "/nonexistent/hipe.conf"}},
		{"invalid rescue key", []string{"-rescue-keys", "NOT_A_KEY"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			_, err := Load(tc.args, func(string) string { return "" }, &buf)
			if err == nil {
				t.Errorf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func TestRescueKeysParseAndFormat(t *testing.T) {
	keys, err := ParseRescueKeys("none")
	if err != nil || len(keys) != 0 {
		t.Fatalf("ParseRescueKeys(none) = (%v, %v), want empty", keys, err)
	}
	if got := FormatRescueKeys(nil); got != "none" {
		t.Fatalf("FormatRescueKeys(nil) = %q, want none", got)
	}

	keys, err = ParseRescueKeys("KEY_LEFTSHIFT, RIGHTSHIFT, 1")
	if err != nil {
		t.Fatalf("ParseRescueKeys failed: %v", err)
	}
	if got := FormatRescueKeys(keys); got != "LEFTSHIFT,RIGHTSHIFT,ESC" {
		t.Fatalf("FormatRescueKeys = %q, want LEFTSHIFT,RIGHTSHIFT,ESC", got)
	}
}
