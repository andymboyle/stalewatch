package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestParse covers the strict decoding rules: defaults fill missing keys,
// unknown keys and out-of-range values are errors.
func TestParse(t *testing.T) {
	cases := []struct {
		name    string
		json    string
		wantErr string // "" = valid
		check   func(Config) bool
	}{
		{"empty object keeps defaults", `{}`, "", func(c Config) bool { return c.PollIntervalSeconds == 30 }},
		{"override one key", `{"poll_interval_seconds": 60, "memory_sample_interval_seconds": 120}`, "", func(c Config) bool { return c.PollIntervalSeconds == 60 }},
		{"nested override", `{"auto_restart": {"enabled": true}}`, "", func(c Config) bool { return c.AutoRestart.Enabled && c.AutoRestart.MinIntervalSeconds == 6*3600 }},
		{"unknown top-level key", `{"poll_interval": 30}`, `unknown field "poll_interval"`, nil},
		{"unknown nested key", `{"auto_restart": {"enable": true}}`, `unknown field "enable"`, nil},
		{"out of range", `{"poll_interval_seconds": 1}`, "poll_interval_seconds must be >= 5", nil},
		{"malformed", `{"poll_interval_seconds": }`, "invalid character", nil},
		{"trailing data", `{} {}`, "unexpected data after", nil},
		{"wrong type", `{"poll_interval_seconds": "30"}`, "cannot unmarshal string", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Parse([]byte(tc.json))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if !tc.check(cfg) {
					t.Fatalf("unexpected config: %+v", cfg)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestLoadWithFallback: an invalid file yields the fallback config (or the
// defaults) plus the problem; a missing file is created with defaults.
func TestLoadWithFallback(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "config.json")

	cfg, problem := LoadWithFallback(path, "")
	if problem != nil || cfg.PollIntervalSeconds != 30 {
		t.Fatalf("missing file: cfg=%+v problem=%v", cfg, problem)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("default config not written: %v", err)
	}

	if err := os.WriteFile(path, []byte(`{"poll_interval_seconds": 2}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, problem = LoadWithFallback(path, `{"poll_interval_seconds": 45, "memory_sample_interval_seconds": 90}`)
	if problem == nil || cfg.PollIntervalSeconds != 45 {
		t.Fatalf("invalid file with fallback: cfg=%d problem=%v", cfg.PollIntervalSeconds, problem)
	}
	cfg, problem = LoadWithFallback(path, `{"bogus": 1}`)
	if problem == nil || cfg.PollIntervalSeconds != 30 {
		t.Fatalf("invalid file with invalid fallback: cfg=%d problem=%v", cfg.PollIntervalSeconds, problem)
	}
}

func TestCheckMissingFileIsNotCreated(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if _, err := Check(path); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("Check created the file")
	}
}
