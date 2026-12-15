// collect.go runs the system commands that observe fseventsd without root and
// passes their output to the parsers in parse.go.
//
// Cost notes (measured on the target Mac, macOS 14, load ~6):
//   - pgrep + ps: a few milliseconds; safe every poll.
//   - `top -l 1 -pid N`: ~0.75 s of CPU, because top samples every process even
//     when asked for one pid. Run on its own, slower interval.
//   - `/usr/bin/log show` with a predicate: ~1-2 s of CPU for a 10-minute window,
//     ~4 s for the 7-day backfill. Run every few minutes.
//
// All binaries are called by absolute path so the LaunchAgent's minimal PATH does
// not matter.
package fseventsd

import (
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// stateLogPredicate selects the daemon's state-dump records and its "event table
// has grown too large" warnings in one pass. Measured on the target Mac: the
// combined predicate costs the same as the state-only one (~1.1 s wall for a
// 10-minute window), because the cost is reading the log store, not matching.
const stateLogPredicate = `process == "fseventsd" AND (eventType == stateEvent OR eventMessage CONTAINS[c] "` + TableTooLargePhrase + `")`

// CurrentInstance finds the running fseventsd pid and its start time.
func CurrentInstance() (Instance, error) {
	out, err := exec.Command("/usr/bin/pgrep", "-x", "fseventsd").Output()
	if err != nil {
		return Instance{}, fmt.Errorf("pgrep fseventsd: %w (is fseventsd running?)", err)
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return Instance{}, fmt.Errorf("pgrep fseventsd: no pid returned")
	}
	pid, err := strconv.Atoi(fields[0])
	if err != nil {
		return Instance{}, fmt.Errorf("pgrep fseventsd: bad pid %q", fields[0])
	}
	lout, err := exec.Command("/bin/ps", "-o", "lstart=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return Instance{}, fmt.Errorf("ps lstart for fseventsd pid %d: %w", pid, err)
	}
	started, err := ParseLstart(strings.TrimSpace(string(lout)))
	if err != nil {
		return Instance{}, err
	}
	return Instance{PID: pid, StartedAt: started}, nil
}

// SampleMemory reads the footprint and compressed size of pid via top.
func SampleMemory(pid int) (MemorySample, error) {
	out, err := exec.Command("/usr/bin/top", "-l", "1", "-pid", strconv.Itoa(pid), "-stats", "pid,mem,cmprs").Output()
	if err != nil {
		return MemorySample{}, fmt.Errorf("top for pid %d: %w", pid, err)
	}
	return ParseTop(string(out), pid)
}

// QueryStateLog runs `log show` for fseventsd state records (and table-too-large
// warnings) logged since start
// and returns the raw compact-style output for ParseStateLog, plus the CPU time
// (user + system) the log process used, which the daemon logs as its main cost.
func QueryStateLog(start time.Time) (string, time.Duration, error) {
	cmd := exec.Command("/usr/bin/log", "show",
		"--style", "compact",
		"--start", start.Format("2006-01-02 15:04:05"),
		"--predicate", stateLogPredicate)
	out, err := cmd.Output()
	var cpu time.Duration
	if cmd.ProcessState != nil {
		cpu = cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	}
	if err != nil {
		return "", cpu, fmt.Errorf("log show --start %s: %w", start.Format(time.RFC3339), err)
	}
	return string(out), cpu, nil
}
