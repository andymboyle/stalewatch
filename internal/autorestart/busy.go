// busy.go decides whether the machine is "busy" right now, for the quiet-moment
// rule: an unattended restart deafens every running node and bun watcher, so
// doing it in the middle of a build, test run or install wastes that work.
//
// Busy means: a process whose command line matches a configured busy pattern is
// running (builds, test runners, package installs), or the 1-minute load average
// is above busy_load_fraction x CPU count. Long-lived dev servers and watch
// modes are deliberately NOT busy patterns: they run all day, so counting them
// would mean the machine is never quiet and every restart would wait for the
// max_defer_seconds cap.
//
// Flow: the daemon (and `stalewatch restart`) calls Gather, which lists command
// lines with one ps call and reads vm.loadavg, then Classify, the pure part.
package autorestart

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/procs"
)

// Busy is one reason the machine is busy. Kind is "process" or "load".
type Busy struct {
	Kind   string `json:"kind"`
	Name   string `json:"name"` // pattern name, or "load"
	PID    int    `json:"pid,omitempty"`
	Detail string `json:"detail"`
}

// BusyMatcher is a compiled config.BusyPattern.
type BusyMatcher struct {
	Name    string
	Regex   *regexp.Regexp
	Exclude *regexp.Regexp // nil when the pattern has none
}

// CompileBusy compiles the configured patterns (config validation has already
// checked the syntax, so an error here is a programming mistake surfaced loudly).
func CompileBusy(patterns []config.BusyPattern) ([]BusyMatcher, error) {
	var out []BusyMatcher
	for _, p := range patterns {
		re, err := regexp.Compile(p.Regex)
		if err != nil {
			return nil, fmt.Errorf("busy pattern %q: %w", p.Name, err)
		}
		m := BusyMatcher{Name: p.Name, Regex: re}
		if p.Exclude != "" {
			if m.Exclude, err = regexp.Compile(p.Exclude); err != nil {
				return nil, fmt.Errorf("busy pattern %q exclude: %w", p.Name, err)
			}
		}
		out = append(out, m)
	}
	return out, nil
}

// Snapshot is the raw input to Classify.
type Snapshot struct {
	Cmdlines map[int]string // pid -> full command line
	Load1    float64
	Cores    int
}

// Classify returns the busy reasons, processes first (ordered by pid), then load.
// selfPID is skipped so stalewatch never counts itself. loadFraction 0 disables
// the load rule.
func Classify(snap Snapshot, matchers []BusyMatcher, loadFraction float64, selfPID int) []Busy {
	pids := make([]int, 0, len(snap.Cmdlines))
	for pid := range snap.Cmdlines {
		pids = append(pids, pid)
	}
	sort.Ints(pids)
	var out []Busy
	for _, pid := range pids {
		if pid == selfPID {
			continue
		}
		cmd := snap.Cmdlines[pid]
		for _, m := range matchers {
			if !m.Regex.MatchString(cmd) {
				continue
			}
			if m.Exclude != nil && m.Exclude.MatchString(cmd) {
				continue
			}
			out = append(out, Busy{Kind: "process", Name: m.Name, PID: pid, Detail: truncateCmd(cmd, 120)})
			break
		}
	}
	if loadFraction > 0 && snap.Cores > 0 {
		limit := loadFraction * float64(snap.Cores)
		if snap.Load1 > limit {
			out = append(out, Busy{Kind: "load", Name: "load", Detail: fmt.Sprintf("1-min load %.1f > %.1f (%.2f x %d cores)", snap.Load1, limit, loadFraction, snap.Cores)})
		}
	}
	return out
}

// Summary is a stable one-line description used for "log once per change of
// reason": pattern names (deduplicated, sorted) plus "load", no pids.
func Summary(list []Busy) string {
	seen := map[string]bool{}
	var names []string
	for _, b := range list {
		if !seen[b.Name] {
			seen[b.Name] = true
			names = append(names, b.Name)
		}
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// Describe is the human list: "vitest (pid 123), load: 1-min load 30.0 > 21.0 ...".
func Describe(list []Busy) string {
	var parts []string
	for _, b := range list {
		if b.Kind == "load" {
			parts = append(parts, b.Detail)
		} else {
			parts = append(parts, fmt.Sprintf("%s (pid %d)", b.Name, b.PID))
		}
	}
	return strings.Join(parts, ", ")
}

// Gather lists the user's command lines (one ps call) and the load average.
func Gather() (Snapshot, error) {
	args, err := procs.ListUserArgs(os.Getuid())
	if err != nil {
		return Snapshot{}, err
	}
	cmdlines := map[int]string{}
	for pid, a := range args {
		cmdlines[pid] = a.Cmdline
	}
	out, err := exec.Command("/usr/sbin/sysctl", "-n", "vm.loadavg").Output()
	if err != nil {
		return Snapshot{}, fmt.Errorf("sysctl vm.loadavg: %w", err)
	}
	load1, err := ParseLoadavg(string(out))
	if err != nil {
		return Snapshot{}, err
	}
	return Snapshot{Cmdlines: cmdlines, Load1: load1, Cores: runtime.NumCPU()}, nil
}

// ParseLoadavg parses `sysctl -n vm.loadavg` output, "{ 1.23 4.56 7.89 }",
// returning the 1-minute value.
func ParseLoadavg(s string) (float64, error) {
	fields := strings.Fields(strings.Trim(strings.TrimSpace(s), "{}"))
	if len(fields) < 1 {
		return 0, fmt.Errorf("unexpected vm.loadavg output %q", s)
	}
	v, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, fmt.Errorf("unexpected vm.loadavg output %q: %w", s, err)
	}
	return v, nil
}

func truncateCmd(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
