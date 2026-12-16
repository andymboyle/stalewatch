// Package config holds stalewatch's declarative settings and the filesystem paths it uses.
//
// Flow: every command calls DefaultPaths() to learn where the database, config and
// logs live, then Load() to read ~/.config/stalewatch/config.json. Load writes the defaults
// to disk the first time so the user (or an agent) can edit one JSON file to tune the
// daemon. Nothing else in stalewatch hard-codes thresholds or intervals.
//
// An invalid file never stops stalewatch. LoadWithFallback returns the problem
// alongside a usable config: the daemon falls back to the last config it ran with
// (stored in its database) or the defaults, and every reader reports
// "config invalid: <reason>". Unknown keys count as invalid, so a typo such as
// "auto_restart": {"enable": true} is reported instead of silently ignored.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// Config is the on-disk JSON shape. Field names are snake_case so the file reads
// naturally and stays stable for agents that edit it.
type Config struct {
	// PollIntervalSeconds is how often the daemon checks the fseventsd pid and
	// scans tracked processes. Both are cheap (pgrep + one ps call).
	PollIntervalSeconds int `json:"poll_interval_seconds"`
	// MemorySampleIntervalSeconds is how often the daemon runs `top` to read the
	// fseventsd footprint. `top -l 1` costs ~0.75 s of CPU per call on this class of
	// Mac, so it runs less often than the main poll.
	MemorySampleIntervalSeconds int `json:"memory_sample_interval_seconds"`
	// LogQueryIntervalSeconds is how often the daemon runs `/usr/bin/log show` for
	// fseventsd state records (~1-2 s of CPU per call).
	LogQueryIntervalSeconds int `json:"log_query_interval_seconds"`
	// LogQueryOverlapSeconds is how far each log query reaches back before the
	// previous query time. Records are deduplicated by timestamp, so overlap is free
	// insurance against late-flushed log entries.
	LogQueryOverlapSeconds int `json:"log_query_overlap_seconds"`
	// BackfillDays is how far back the very first log query reaches.
	BackfillDays int `json:"backfill_days"`
	// MemoryAlertBytes triggers a notification when the fseventsd footprint exceeds it.
	MemoryAlertBytes int64 `json:"memory_alert_bytes"`
	// StringTableAlertCount triggers a notification when a Global State record from
	// the current fseventsd instance reports a string_table_count above it.
	StringTableAlertCount int64 `json:"string_table_alert_count"`
	// DaemonStaleAfterSeconds: readers warn when the last daemon poll is older than this.
	DaemonStaleAfterSeconds int `json:"daemon_stale_after_seconds"`
	// NotificationsEnabled turns osascript notifications on or off.
	NotificationsEnabled bool `json:"notifications_enabled"`
	// RetentionDays bounds how long samples, state records and dead processes are kept.
	RetentionDays int `json:"retention_days"`
	// MaxCmdlineChars truncates stored command lines.
	MaxCmdlineChars int `json:"max_cmdline_chars"`
	// TrackProcessNames are matched case-insensitively against the executable
	// basename reported by ps. A pattern matches when the basename equals it or
	// starts with the pattern followed by a space (so "Code Helper" matches
	// "Code Helper (Plugin)").
	TrackProcessNames []string `json:"track_process_names"`
	// TrackClientStatePids also tracks any of the user's processes named in the
	// most recent "FSEvents Client State" log record, whatever their name.
	TrackClientStatePids bool `json:"track_client_state_pids"`
	// ProbeIntervalSeconds is how often the daemon runs the FSEvents delivery
	// probes (fresh stream + long-lived canary). 0 disables probing. A probe also
	// runs right after an fseventsd restart is detected.
	ProbeIntervalSeconds int `json:"probe_interval_seconds"`
	// ProbeTimeoutSeconds is how long a probe waits for its file event before the
	// probe counts as failed.
	ProbeTimeoutSeconds int `json:"probe_timeout_seconds"`
	// ProbeFailureAlertCount: this many consecutive fresh-probe failures raise an
	// alert and make `status` exit non-zero.
	ProbeFailureAlertCount int `json:"probe_failure_alert_count"`
	// AutoRestart is the opt-in unattended `killall fseventsd`; see AutoRestart.
	AutoRestart AutoRestart `json:"auto_restart"`
	// Churn configures churn attribution (`stalewatch churn`); see recovery.go.
	Churn Churn `json:"churn"`
	// Services are commands bounced after a restart; see recovery.go and
	// internal/services.
	Services []Service `json:"services"`
	// WatcherEvidence configures the per-process watcher checks; see
	// WatcherEvidence.
	WatcherEvidence WatcherEvidence `json:"watcher_evidence"`
}

// WatcherEvidence configures how the daemon looks for evidence about processes
// that started before the current fseventsd (internal/evidence): a libproc
// thread listing every poll (microseconds per process) and, where a thread name
// is not enough, one `sample` run per process (about 1 s CPU, 5 s wall; the
// process is briefly suspended). Samples run on a background goroutine, at most
// two at a time, at nice 20.
type WatcherEvidence struct {
	// Enabled turns the checks on (default true). Off, every pre-restart
	// process of a deaf-classed runtime is "expected deaf".
	Enabled bool `json:"enabled"`
	// MaxSamplesPerPoll caps how many processes one poll hands to `sample`.
	MaxSamplesPerPoll int `json:"max_samples_per_poll"`
	// MaxSamplesPerHour caps `sample` runs per rolling hour.
	MaxSamplesPerHour int `json:"max_samples_per_hour"`
}

// AutoRestart configures the daemon's optional unattended restart of fseventsd.
// It only ever acts when Enabled is true AND the sudoers helper installed by
// `stalewatch install-helper` is present. Each trigger is evaluated per poll; the
// first one that fires wins. MinIntervalSeconds is enforced against the last
// attempt (successful or not), so a failing sudo never turns into a retry loop.
type AutoRestart struct {
	Enabled bool `json:"enabled"`
	// MemoryBytes: restart when the fseventsd footprint reaches this (separate
	// from, and much higher than, memory_alert_bytes).
	MemoryBytes int64 `json:"memory_bytes"`
	// OnTableTooLarge: restart when the current instance has logged
	// "event table has grown too large".
	OnTableTooLarge bool `json:"on_table_too_large"`
	// OnProbeFailures: restart when probe_failure_alert_count consecutive fresh
	// probes failed. Off by default (alert only).
	OnProbeFailures bool `json:"on_probe_failures"`
	// MinIntervalSeconds is the minimum time between automatic restart attempts.
	MinIntervalSeconds int `json:"min_interval_seconds"`
	// DeferWhenBusy postpones a triggered restart while the machine is busy
	// (a BusyPatterns process is running, or the 1-minute load average exceeds
	// BusyLoadFraction x cores), because every restart deafens running node and
	// bun watchers and breaking a build or test run mid-way is costly.
	DeferWhenBusy bool `json:"defer_when_busy"`
	// MaxDeferSeconds caps how long a triggered restart may wait for quiet.
	MaxDeferSeconds int `json:"max_defer_seconds"`
	// ForceMemoryBytes: at or above this footprint restart regardless of busy
	// (0 = no hard ceiling).
	ForceMemoryBytes int64 `json:"force_memory_bytes"`
	// BusyLoadFraction: busy when load1 > fraction x CPU count (0 disables).
	BusyLoadFraction float64 `json:"busy_load_fraction"`
	// BusyPatterns: processes whose presence means busy; see config.BusyPattern.
	BusyPatterns []BusyPattern `json:"busy_patterns"`
	// BounceServices runs the declared services' restart commands after an
	// automatic restart (off by default; `stalewatch restart --bounce` is the
	// manual equivalent).
	BounceServices bool `json:"bounce_services"`
}

// Paths are the fixed locations stalewatch reads and writes.
type Paths struct {
	DataDir           string // ~/Library/Application Support/stalewatch
	ProbeDir          string // private directory the delivery probes write into
	DBPath            string // stalewatch.db inside DataDir
	LockPath          string // daemon single-instance lock inside DataDir
	RestartMarkerPath string // JSON lines written by `stalewatch restart`, read by the daemon
	ConfigPath        string // ~/.config/stalewatch/config.json
	LogDir            string // ~/Library/Logs/stalewatch
	LogPath           string // structured JSON log of the daemon
}

// Default returns the built-in configuration written on first run.
func Default() Config {
	return Config{
		PollIntervalSeconds:         30,
		MemorySampleIntervalSeconds: 120,
		LogQueryIntervalSeconds:     300,
		LogQueryOverlapSeconds:      300,
		BackfillDays:                7,
		MemoryAlertBytes:            1 << 30,
		StringTableAlertCount:       1_000_000,
		DaemonStaleAfterSeconds:     180,
		NotificationsEnabled:        true,
		RetentionDays:               30,
		MaxCmdlineChars:             300,
		TrackProcessNames: []string{
			"node", "bun", "deno", "vite", "turbo", "tsserver",
			"typescript-language-server", "vtsls", "esbuild", "webpack",
			"next", "next-server", "watchman", "claude",
			"Code Helper", "Cursor Helper", "OrbStack Helper",
			"air", "cargo-watch",
		},
		TrackClientStatePids:   true,
		ProbeIntervalSeconds:   300,
		ProbeTimeoutSeconds:    10,
		ProbeFailureAlertCount: 3,
		AutoRestart: AutoRestart{
			Enabled:            false,
			MemoryBytes:        4 << 30,
			OnTableTooLarge:    true,
			OnProbeFailures:    false,
			MinIntervalSeconds: 6 * 3600,
			DeferWhenBusy:      true,
			MaxDeferSeconds:    30 * 60,
			ForceMemoryBytes:   8 << 30,
			BusyLoadFraction:   1.5,
			BusyPatterns:       defaultBusyPatterns(),
			BounceServices:     false,
		},
		Churn:    defaultChurn(),
		Services: []Service{},
		WatcherEvidence: WatcherEvidence{
			Enabled:           true,
			MaxSamplesPerPoll: 4,
			MaxSamplesPerHour: 40,
		},
	}
}

// DefaultPaths derives every path from the user's home directory.
func DefaultPaths() (Paths, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Paths{}, fmt.Errorf("resolve home directory: %w", err)
	}
	dataDir := filepath.Join(home, "Library", "Application Support", "stalewatch")
	logDir := filepath.Join(home, "Library", "Logs", "stalewatch")
	return Paths{
		DataDir:           dataDir,
		ProbeDir:          filepath.Join(dataDir, "probe"),
		DBPath:            filepath.Join(dataDir, "stalewatch.db"),
		LockPath:          filepath.Join(dataDir, "daemon.lock"),
		RestartMarkerPath: filepath.Join(dataDir, "restart-requests.jsonl"),
		ConfigPath:        filepath.Join(home, ".config", "stalewatch", "config.json"),
		LogDir:            logDir,
		LogPath:           filepath.Join(logDir, "stalewatch.log"),
	}, nil
}

// Load reads the config file, creating it with defaults when it does not exist.
// Keys missing from an existing file keep their default values because the file is
// decoded on top of Default(). Unknown keys, bad JSON and out-of-range values are
// errors.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		cfg := Default()
		if err := writeDefault(path, cfg); err != nil {
			return cfg, err
		}
		return cfg, nil
	}
	if err != nil {
		return Default(), fmt.Errorf("read config %s: %w", path, err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return cfg, fmt.Errorf("%w (in %s)", err, path)
	}
	return cfg, nil
}

// Parse decodes config JSON on top of Default() and validates it. Unknown keys
// are rejected (json.Decoder.DisallowUnknownFields), as is anything after the
// first JSON value. Errors lead with the reason (callers add the path after it)
// so a truncated message, as in the status line, still says what is wrong.
func Parse(data []byte) (Config, error) {
	cfg := Default()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil {
		return Default(), err
	}
	if _, err := dec.Token(); err != io.EOF {
		return Default(), fmt.Errorf("unexpected data after the JSON object")
	}
	if err := validate(cfg); err != nil {
		return Default(), err
	}
	return cfg, nil
}

// LoadWithFallback is Load that never leaves the caller without a config. When
// the file is valid (or missing, and so created with defaults) it returns it and
// a nil problem. Otherwise it returns the problem and, as the config to use,
// fallbackJSON parsed (the daemon's last valid config, store.MetaDaemonConfig)
// when that is non-empty and valid, else Default().
func LoadWithFallback(path string, fallbackJSON string) (Config, error) {
	cfg, problem := Load(path)
	if problem == nil {
		return cfg, nil
	}
	if fallbackJSON != "" {
		if fb, err := Parse([]byte(fallbackJSON)); err == nil {
			return fb, problem
		}
	}
	return Default(), problem
}

// ErrNoConfigFile is returned by Check when the file does not exist.
var ErrNoConfigFile = errors.New("config file does not exist")

// Check validates the file at path without creating it. It returns the
// effective config (file merged over defaults) when valid.
func Check(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Default(), fmt.Errorf("%w: %s (stalewatch would create it with the defaults)", ErrNoConfigFile, path)
	}
	if err != nil {
		return Default(), fmt.Errorf("read config %s: %w", path, err)
	}
	cfg, err := Parse(data)
	if err != nil {
		return cfg, fmt.Errorf("%w (in %s)", err, path)
	}
	return cfg, nil
}

// Encode returns cfg as the indented JSON written to disk.
func Encode(cfg Config) ([]byte, error) {
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode config: %w", err)
	}
	return append(data, '\n'), nil
}

func writeDefault(path string, cfg Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := Encode(cfg)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		return fmt.Errorf("write default config %s: %w", path, err)
	}
	return nil
}

func validate(cfg Config) error {
	if cfg.PollIntervalSeconds < 5 {
		return fmt.Errorf("poll_interval_seconds must be >= 5, got %d", cfg.PollIntervalSeconds)
	}
	if cfg.MemorySampleIntervalSeconds < cfg.PollIntervalSeconds {
		return fmt.Errorf("memory_sample_interval_seconds (%d) must be >= poll_interval_seconds (%d)", cfg.MemorySampleIntervalSeconds, cfg.PollIntervalSeconds)
	}
	if cfg.LogQueryIntervalSeconds < 60 {
		return fmt.Errorf("log_query_interval_seconds must be >= 60, got %d", cfg.LogQueryIntervalSeconds)
	}
	if cfg.BackfillDays < 0 || cfg.RetentionDays < 1 {
		return fmt.Errorf("backfill_days must be >= 0 and retention_days >= 1")
	}
	if cfg.ProbeIntervalSeconds != 0 && cfg.ProbeIntervalSeconds < 60 {
		return fmt.Errorf("probe_interval_seconds must be 0 (off) or >= 60, got %d", cfg.ProbeIntervalSeconds)
	}
	if cfg.ProbeTimeoutSeconds < 1 || cfg.ProbeTimeoutSeconds > 60 {
		return fmt.Errorf("probe_timeout_seconds must be 1..60, got %d", cfg.ProbeTimeoutSeconds)
	}
	if cfg.ProbeFailureAlertCount < 1 {
		return fmt.Errorf("probe_failure_alert_count must be >= 1, got %d", cfg.ProbeFailureAlertCount)
	}
	if cfg.AutoRestart.MemoryBytes < 1<<30 {
		return fmt.Errorf("auto_restart.memory_bytes must be >= 1 GiB, got %d", cfg.AutoRestart.MemoryBytes)
	}
	if cfg.AutoRestart.MinIntervalSeconds < 3600 {
		return fmt.Errorf("auto_restart.min_interval_seconds must be >= 3600, got %d", cfg.AutoRestart.MinIntervalSeconds)
	}
	if w := cfg.WatcherEvidence; w.MaxSamplesPerPoll < 1 || w.MaxSamplesPerPoll > 20 || w.MaxSamplesPerHour < 1 || w.MaxSamplesPerHour > 600 {
		return fmt.Errorf("watcher_evidence.max_samples_per_poll must be 1..20 and max_samples_per_hour 1..600, got %d and %d", w.MaxSamplesPerPoll, w.MaxSamplesPerHour)
	}
	return validateRecovery(cfg)
}
