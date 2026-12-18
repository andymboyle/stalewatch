// recovery.go holds the settings for the prevention and recovery features:
// churn attribution (which directories create new paths fastest; whether that
// relates to fseventsd's memory growth is unverified, see internal/leak),
// quiet-moment deferral of unattended restarts,
// and the declared services bounced after a restart.
//
// Flow: Default() in config.go calls the default* functions below; validate() in
// config.go calls validateRecovery. Everything here is plain data; the packages
// that act on it are internal/churn, internal/autorestart and internal/services.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Churn configures the daemon's own FSEvents stream used for churn attribution.
type Churn struct {
	// Enabled opens the stream. Measured cost on a busy development Mac: a few
	// seconds of CPU per 100 thousand file events and a bounded few MB of memory,
	// so it defaults to on.
	Enabled bool `json:"enabled"`
	// Roots are watched recursively. "~" expands to the home directory.
	Roots []string `json:"roots"`
	// Exclude are path prefixes ("~" allowed) whose events are ignored. ~/Library
	// is excluded by default: it is mostly application caches and stalewatch's own
	// database, whose writes would otherwise be counted as churn (a feedback loop).
	// The first 8 are also handed to FSEvents itself so it never sends them.
	Exclude []string `json:"exclude"`
	// HeavySubtrees are directory names whose contents are broken out per bucket
	// (node_modules, .git, build output, caches). Matched against path components.
	HeavySubtrees []string `json:"heavy_subtrees"`
	// IntervalSeconds is how often in-memory counts are flushed as one row set.
	IntervalSeconds int `json:"interval_seconds"`
	// MaxBuckets caps distinct (bucket, subtree) keys per interval; once reached,
	// new keys are counted under "(other)" and the interval is marked truncated.
	// Totals stay exact; only attribution is coarser.
	MaxBuckets int `json:"max_buckets"`
	// QueueSize is the number of events buffered between the FSEvents callback and
	// the aggregator. When full, events are dropped and counted, and the interval
	// is marked a lower bound (stored as overflowed).
	QueueSize int `json:"queue_size"`
	// LatencySeconds is the FSEvents coalescing latency: larger batches, fewer
	// wakeups. Events are still per file.
	LatencySeconds float64 `json:"latency_seconds"`
}

// BusyPattern says a process makes the machine "busy" (a build, test run or
// install in progress). Regex is matched against the full command line; a
// process whose command line also matches Exclude does not count (so `tsc
// --watch`, a long-lived watcher, is not busy).
type BusyPattern struct {
	Name    string `json:"name"`
	Regex   string `json:"regex"`
	Exclude string `json:"exclude,omitempty"`
}

// Service is a user-declared command run after fseventsd restarts so a
// long-lived watcher (managed by launchd, a process manager, tmux, a container
// or a script) gets a fresh FSEvents stream. See internal/services.
type Service struct {
	Name string `json:"name"`
	// Dir is the working directory ("~" allowed); default the home directory.
	Dir string `json:"dir,omitempty"`
	// Restart is run with /bin/sh -c as the user.
	Restart string `json:"restart"`
	// Match, when set, is a regex on command lines: the service is bounced only
	// when a matching process started before the restart (it is then deaf).
	Match string `json:"match,omitempty"`
	// Verify, when set, must exit 0 after Restart for the bounce to count as ok.
	Verify string `json:"verify,omitempty"`
	// TimeoutSeconds bounds Restart and Verify each; default 60.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

func defaultChurn() Churn {
	return Churn{
		Enabled: true,
		Roots:   []string{"~"},
		Exclude: []string{"~/Library", "~/.Trash"},
		HeavySubtrees: []string{
			"node_modules", ".git", "dist", "build", "out", ".next", ".turbo", ".nuxt",
			".svelte-kit", ".parcel-cache", ".vite", "target", ".venv", "venv",
			"__pycache__", ".mypy_cache", ".pytest_cache", ".ruff_cache", ".cache",
			".gradle", "coverage", "tmp",
		},
		IntervalSeconds: 300,
		MaxBuckets:      2000,
		QueueSize:       65536,
		LatencySeconds:  1.0,
	}
}

// defaultBusyPatterns are short-lived, write-heavy jobs that a restart would
// break mid-run. Long-lived dev servers and watch modes are deliberately absent:
// they run all day, so counting them would mean the machine is never quiet.
func defaultBusyPatterns() []BusyPattern {
	return []BusyPattern{
		{Name: "vitest", Regex: `(^|[/\s])vitest(\s|$)`, Exclude: `--watch|(^|\s)(dev|watch)(\s|$)`},
		{Name: "jest", Regex: `(^|[/\s])jest(\s|$)`, Exclude: `--watch`},
		{Name: "playwright test", Regex: `(^|[/\s])playwright\s+test(\s|$)`},
		{Name: "go test", Regex: `(^|[/\s])go\s+(test|build|vet)(\s|$)`},
		{Name: "go test binary", Regex: `\.test(\s|$)`},
		{Name: "cargo", Regex: `(^|[/\s])cargo\s+(build|test|check|clippy|install|run)(\s|$)`},
		{Name: "tsc", Regex: `(^|[/\s])tsc(\s|$)`, Exclude: `--watch|(^|\s)-w(\s|$)`},
		{Name: "package install", Regex: `(^|[/\s])(bun|npm|pnpm|yarn)\s+(install|i|add|ci)(\s|$)`},
		{Name: "docker build", Regex: `(^|[/\s])docker\s+(buildx\s+)?build(\s|$)`},
	}
}

// ExpandHome turns a leading "~" into home. Other paths are returned cleaned.
func ExpandHome(p, home string) string {
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return filepath.Clean(p)
}

// validateRecovery checks the churn, deferral and services keys. It only checks
// shape (ranges, regex syntax, required fields); `stalewatch services check`
// additionally checks that service directories exist.
func validateRecovery(cfg Config) error {
	c := cfg.Churn
	if c.Enabled && len(c.Roots) == 0 {
		return fmt.Errorf("churn.roots must not be empty when churn.enabled is true")
	}
	if c.IntervalSeconds < 60 {
		return fmt.Errorf("churn.interval_seconds must be >= 60, got %d", c.IntervalSeconds)
	}
	if c.MaxBuckets < 10 {
		return fmt.Errorf("churn.max_buckets must be >= 10, got %d", c.MaxBuckets)
	}
	if c.QueueSize < 1024 {
		return fmt.Errorf("churn.queue_size must be >= 1024, got %d", c.QueueSize)
	}
	if c.LatencySeconds < 0 || c.LatencySeconds > 30 {
		return fmt.Errorf("churn.latency_seconds must be 0..30, got %v", c.LatencySeconds)
	}

	a := cfg.AutoRestart
	if a.MaxDeferSeconds < 0 {
		return fmt.Errorf("auto_restart.max_defer_seconds must be >= 0, got %d", a.MaxDeferSeconds)
	}
	if a.ForceMemoryBytes != 0 && a.ForceMemoryBytes < a.MemoryBytes {
		return fmt.Errorf("auto_restart.force_memory_bytes (%d) must be 0 (off) or >= auto_restart.memory_bytes (%d)", a.ForceMemoryBytes, a.MemoryBytes)
	}
	if a.BusyLoadFraction < 0 {
		return fmt.Errorf("auto_restart.busy_load_fraction must be >= 0 (0 disables the load rule), got %v", a.BusyLoadFraction)
	}
	for _, p := range a.BusyPatterns {
		if p.Name == "" || p.Regex == "" {
			return fmt.Errorf("auto_restart.busy_patterns entries need name and regex, got %+v", p)
		}
		if _, err := regexp.Compile(p.Regex); err != nil {
			return fmt.Errorf("auto_restart.busy_patterns %q: bad regex: %w", p.Name, err)
		}
		if p.Exclude != "" {
			if _, err := regexp.Compile(p.Exclude); err != nil {
				return fmt.Errorf("auto_restart.busy_patterns %q: bad exclude regex: %w", p.Name, err)
			}
		}
	}

	seen := map[string]bool{}
	for i, s := range cfg.Services {
		if s.Name == "" {
			return fmt.Errorf("services[%d]: name is required", i)
		}
		if seen[s.Name] {
			return fmt.Errorf("services[%d]: duplicate name %q", i, s.Name)
		}
		seen[s.Name] = true
		if strings.TrimSpace(s.Restart) == "" {
			return fmt.Errorf("services %q: restart command is required", s.Name)
		}
		if s.Match != "" {
			if _, err := regexp.Compile(s.Match); err != nil {
				return fmt.Errorf("services %q: bad match regex: %w", s.Name, err)
			}
		}
		if s.TimeoutSeconds < 0 || s.TimeoutSeconds > 3600 {
			return fmt.Errorf("services %q: timeout_seconds must be 0 (default 60) .. 3600, got %d", s.Name, s.TimeoutSeconds)
		}
	}
	return nil
}

// ServiceDirExists reports whether a service's directory exists (used by
// `stalewatch services check`, not by Load, so a missing project directory never
// stops the daemon).
func ServiceDirExists(s Service, home string) error {
	if s.Dir == "" {
		return nil
	}
	info, err := os.Stat(ExpandHome(s.Dir, home))
	if err != nil {
		return fmt.Errorf("services %q: dir: %w", s.Name, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("services %q: dir %s is not a directory", s.Name, s.Dir)
	}
	return nil
}
