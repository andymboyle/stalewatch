// Package config holds stalewatch's declarative settings and the filesystem paths it uses.
//
// Flow: every command calls DefaultPaths() to learn where the database, config and
// logs live, then Load() to read ~/.config/stalewatch/config.json. Load writes the defaults
// to disk the first time so Andy (or an agent) can edit one JSON file to tune the
// daemon. Nothing else in stalewatch hard-codes thresholds or intervals.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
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
}

// Paths are the fixed locations stalewatch reads and writes.
type Paths struct {
	DataDir           string // ~/Library/Application Support/stalewatch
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
		TrackClientStatePids: true,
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
// decoded on top of Default().
func Load(path string) (Config, error) {
	cfg := Default()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := writeDefault(path, cfg); err != nil {
			return cfg, err
		}
		return cfg, nil
	}
	if err != nil {
		return cfg, fmt.Errorf("read config %s: %w", path, err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse config %s: %w", path, err)
	}
	if err := validate(cfg); err != nil {
		return cfg, fmt.Errorf("invalid config %s: %w", path, err)
	}
	return cfg, nil
}

func writeDefault(path string, cfg Config) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode default config: %w", err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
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
	return nil
}
