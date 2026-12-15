// Package procs finds the current user's processes that plausibly hold FSEvents
// streams (dev servers, language servers, Claude Code sessions, editor helpers).
//
// Flow: the daemon calls ListUser() every poll (one `ps` call for all of the user's
// processes), filters the result with Matches(), and only for processes it has not
// seen before calls Details() to fetch the full command line (`ps -o args`) and
// working directory (`lsof -d cwd`, batched). Readers call ListUser() too, to check
// which recorded processes are still alive and to walk parent/child links.
//
// A process is identified by (PID, StartedAt), never PID alone, because macOS
// reuses pids.
package procs

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/fseventsd"
)

// Process is one row of the user's process table.
type Process struct {
	PID       int
	PPID      int
	StartedAt time.Time
	TTY       string // "??" when there is no controlling terminal
	Exe       string // executable path or argv[0] as ps reports it (comm)
	Name      string // basename of Exe
}

// Key is the pid-reuse-safe identity of a process.
type Key struct {
	PID       int
	StartedAt int64 // unix seconds
}

// Detail is the expensive-to-fetch information for a newly seen process.
type Detail struct {
	Cmdline string
	Cwd     string
}

// psLine matches `ps -o pid=,ppid=,lstart=,tty=,comm=` output. comm is last because
// it may contain spaces ("Code Helper (Plugin)").
var psLine = regexp.MustCompile(`^\s*(\d+)\s+(\d+)\s+(\w{3}\s+\w{3}\s+\d+\s+\d{2}:\d{2}:\d{2}\s+\d{4})\s+(\S+)\s+(.+?)\s*$`)

// ListUser returns all processes whose real uid is uid.
func ListUser(uid int) ([]Process, error) {
	out, err := exec.Command("/bin/ps", "-x", "-U", strconv.Itoa(uid), "-o", "pid=,ppid=,lstart=,tty=,comm=").Output()
	if err != nil {
		return nil, fmt.Errorf("ps for uid %d: %w", uid, err)
	}
	return ParsePsList(string(out)), nil
}

// ParsePsList parses ListUser's ps output. Zombies and unparsable lines are skipped.
func ParsePsList(output string) []Process {
	var out []Process
	for _, line := range strings.Split(output, "\n") {
		m := psLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		exe := m[5]
		if exe == "<defunct>" {
			continue
		}
		started, err := fseventsd.ParseLstart(m[3])
		if err != nil {
			continue
		}
		pid, _ := strconv.Atoi(m[1])
		ppid, _ := strconv.Atoi(m[2])
		out = append(out, Process{PID: pid, PPID: ppid, StartedAt: started, TTY: m[4], Exe: exe, Name: filepath.Base(exe)})
	}
	return out
}

// Matches reports whether name matches one of the configured patterns: equal to the
// pattern, or the pattern followed by a space, case-insensitively.
func Matches(name string, patterns []string) bool {
	lname := strings.ToLower(name)
	for _, p := range patterns {
		lp := strings.ToLower(p)
		if lname == lp || strings.HasPrefix(lname, lp+" ") {
			return true
		}
	}
	return false
}

// Details fetches command lines and cwds for the given processes in two batched
// calls. Processes that exited in the meantime are simply absent from the result.
// A (pid) whose start time no longer matches is dropped so a reused pid never
// inherits another process's command line.
func Details(list []Process, maxCmdline int) (map[Key]Detail, error) {
	out := map[Key]Detail{}
	if len(list) == 0 {
		return out, nil
	}
	var pids []string
	want := map[int]Process{}
	for _, p := range list {
		pids = append(pids, strconv.Itoa(p.PID))
		want[p.PID] = p
	}
	joined := strings.Join(pids, ",")

	// ps exits 1 when some pids are gone; its output is still valid.
	psOut, _ := exec.Command("/bin/ps", "-o", "pid=,lstart=,args=", "-p", joined).Output()
	cmdlines := ParseArgs(string(psOut))

	// lsof exits 1 when some pids are gone; its output is still valid.
	lsofOut, _ := exec.Command("/usr/sbin/lsof", "-a", "-d", "cwd", "-Fn", "-p", joined).Output()
	cwds := ParseLsofCwd(string(lsofOut))

	for pid, p := range want {
		args, ok := cmdlines[pid]
		if !ok || args.StartedAt.Unix() != p.StartedAt.Unix() {
			continue
		}
		out[Key{PID: pid, StartedAt: p.StartedAt.Unix()}] = Detail{Cmdline: truncate(args.Cmdline, maxCmdline), Cwd: cwds[pid]}
	}
	return out, nil
}

// ArgsLine is one parsed row of `ps -o pid=,lstart=,args=`.
type ArgsLine struct {
	StartedAt time.Time
	Cmdline   string
}

var argsLine = regexp.MustCompile(`^\s*(\d+)\s+(\w{3}\s+\w{3}\s+\d+\s+\d{2}:\d{2}:\d{2}\s+\d{4})\s+(.*)$`)

// ParseArgs parses `ps -o pid=,lstart=,args=` output keyed by pid.
func ParseArgs(output string) map[int]ArgsLine {
	out := map[int]ArgsLine{}
	for _, line := range strings.Split(output, "\n") {
		m := argsLine.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		started, err := fseventsd.ParseLstart(m[2])
		if err != nil {
			continue
		}
		pid, _ := strconv.Atoi(m[1])
		out[pid] = ArgsLine{StartedAt: started, Cmdline: strings.TrimSpace(m[3])}
	}
	return out
}

// ParseLsofCwd parses `lsof -a -d cwd -Fn` field output ("p<pid>", "fcwd", "n<path>").
func ParseLsofCwd(output string) map[int]string {
	out := map[int]string{}
	pid := 0
	for _, line := range strings.Split(output, "\n") {
		if len(line) < 2 {
			continue
		}
		switch line[0] {
		case 'p':
			pid, _ = strconv.Atoi(line[1:])
		case 'n':
			if pid != 0 {
				out[pid] = line[1:]
			}
		}
	}
	return out
}

// WorktreeRoot walks up from dir to the nearest directory containing a .git file
// (linked worktree) or .git directory (main checkout). Returns "" when there is
// none or dir is empty.
func WorktreeRoot(dir string) string {
	if dir == "" || !filepath.IsAbs(dir) {
		return ""
	}
	cur := filepath.Clean(dir)
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
