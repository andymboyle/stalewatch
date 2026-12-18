// Package services bounces user-declared services after fseventsd restarts, so
// their file watchers get fresh FSEvents streams instead of staying deaf.
//
// stalewatch cannot restart a dev server that lives in someone's terminal tab,
// but it can run commands the user declares in config (`services`). Honest limit:
// a process started from an interactive terminal loses that terminal if it is
// restarted this way (the new process has no tty, and its output goes nowhere
// the user is looking), so this is for things managed by launchd, process
// managers (pm2, overmind, foreman), tmux (`tmux respawn-pane -k`), containers
// (`docker compose restart`) or scripts.
//
// Flow:
//  1. Select decides, per service, whether to run: a service with a `match`
//     pattern is bounced only when a matching process started before the
//     restart (that process holds a stream from the old fseventsd); a service
//     without `match` always runs.
//  2. Bounce runs the selected restart commands sequentially through an injected
//     Runner (real runs: ExecRunner; tests: a fake, so no test runs a command),
//     then each `verify` command, and returns one store.ServiceOutcome per
//     service.
//  3. The daemon (the single database writer) stores the outcomes directly after
//     an automatic restart; the interactive paths (`stalewatch restart --bounce`,
//     `stalewatch services bounce`) append them to a JSON-lines marker file the
//     daemon ingests on its next poll, like the restart marker.
//
// Commands run as the invoking user (never root: Bounce refuses when euid is 0)
// via /bin/sh -c, in the service directory (default: home), with a clean,
// documented environment (CleanEnv) rather than the daemon's or the terminal's.
package services

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/store"
)

// Outcome statuses stored in service_outcomes.status.
const (
	StatusOK           = "ok"
	StatusFailed       = "failed"
	StatusVerifyFailed = "verify_failed"
	StatusSkipped      = "skipped"
)

// Verify statuses ("" means the service declares no verify command).
const (
	VerifyOK     = "ok"
	VerifyFailed = "failed"
	VerifyNotRun = "not_run"
)

// DefaultTimeout applies when a service sets no timeout_seconds.
const DefaultTimeout = 60 * time.Second

// outputTailBytes bounds the stored output of each command.
const outputTailBytes = 2000

// DefaultPath is the PATH given to service commands: Homebrew first, then the
// system directories. Users needing more put it in the command itself.
const DefaultPath = "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin"

// Proc is one running process as Select needs it.
type Proc struct {
	PID       int
	StartedAt int64
	Cmdline   string
}

// Plan is Select's answer for one service.
type Plan struct {
	Service    config.Service
	Run        bool
	SkipReason string
	// MatchedPIDs are the pre-restart processes that made a match service run.
	MatchedPIDs []int
}

// Select decides which services to bounce for a restart that happened at
// restartAt (unix seconds). Order follows the config.
func Select(list []config.Service, running []Proc, restartAt int64) []Plan {
	var plans []Plan
	for _, s := range list {
		p := Plan{Service: s}
		if s.Match == "" {
			p.Run = true
			plans = append(plans, p)
			continue
		}
		re, err := regexp.Compile(s.Match)
		if err != nil {
			p.SkipReason = fmt.Sprintf("bad match regex: %v", err)
			plans = append(plans, p)
			continue
		}
		matchedAfter := 0
		for _, proc := range running {
			if !re.MatchString(proc.Cmdline) {
				continue
			}
			if proc.StartedAt < restartAt {
				p.MatchedPIDs = append(p.MatchedPIDs, proc.PID)
			} else {
				matchedAfter++
			}
		}
		sort.Ints(p.MatchedPIDs)
		switch {
		case len(p.MatchedPIDs) > 0:
			p.Run = true
		case matchedAfter > 0:
			p.SkipReason = fmt.Sprintf("%d matching processes all started after the restart (already have fresh streams)", matchedAfter)
		default:
			p.SkipReason = "no running process matches"
		}
		plans = append(plans, p)
	}
	return plans
}

// Command is one shell command for the Runner.
type Command struct {
	Script  string
	Dir     string
	Env     []string
	Timeout time.Duration
}

// Result is what a Runner reports. ExitCode is -1 when the command could not
// start or was killed by the timeout (Err says which).
type Result struct {
	ExitCode int
	Output   []byte
	Duration time.Duration
	Err      error
}

// Runner runs one command. Real runs use ExecRunner.
type Runner func(c Command) Result

// ExecRunner runs /bin/sh -c script with stdin from /dev/null, stdout and stderr
// captured together, killed at the timeout.
func ExecRunner(c Command) Result {
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", c.Script)
	cmd.Dir, cmd.Env = c.Dir, c.Env
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	// Without WaitDelay a child that inherited the pipe (a daemonizing restart
	// script) would keep Wait blocked past the timeout.
	cmd.WaitDelay = 2 * time.Second
	begin := time.Now()
	err := cmd.Run()
	r := Result{ExitCode: 0, Output: buf.Bytes(), Duration: time.Since(begin)}
	var exitErr *exec.ExitError
	switch {
	case ctx.Err() == context.DeadlineExceeded:
		r.ExitCode, r.Err = -1, fmt.Errorf("timed out after %s", c.Timeout)
	case errors.As(err, &exitErr):
		r.ExitCode = exitErr.ExitCode()
	case err != nil:
		r.ExitCode, r.Err = -1, err
	}
	return r
}

// CleanEnv is the whole environment a service command gets: HOME, USER,
// LOGNAME, SHELL=/bin/sh, PATH=DefaultPath, TMPDIR, LANG=en_US.UTF-8, plus
// STALEWATCH_SERVICE=<name> and STALEWATCH_BOUNCE=1 so scripts can tell they are
// being bounced. Nothing from the daemon's or the terminal's environment leaks in.
func CleanEnv(home, user, tmpdir, name string) []string {
	return []string{
		"HOME=" + home,
		"USER=" + user,
		"LOGNAME=" + user,
		"SHELL=/bin/sh",
		"PATH=" + DefaultPath,
		"TMPDIR=" + tmpdir,
		"LANG=en_US.UTF-8",
		"STALEWATCH_SERVICE=" + name,
		"STALEWATCH_BOUNCE=1",
	}
}

// Env is the identity Bounce runs commands with.
type Env struct {
	Home   string
	User   string
	TmpDir string
	EUID   int
}

// Bounce runs the plans sequentially and returns one outcome per plan. trigger
// is recorded with each outcome (manual, auto, bounce_command).
func Bounce(plans []Plan, run Runner, env Env, trigger string, now time.Time) ([]store.ServiceOutcome, error) {
	if env.EUID == 0 {
		return nil, fmt.Errorf("refusing to bounce services as root: service commands run as the user")
	}
	var out []store.ServiceOutcome
	for _, p := range plans {
		o := store.ServiceOutcome{RunAtMs: now.UnixMilli(), Name: p.Service.Name, Trigger: trigger}
		if !p.Run {
			o.Status, o.SkipReason = StatusSkipped, p.SkipReason
			out = append(out, o)
			continue
		}
		dir := env.Home
		if p.Service.Dir != "" {
			dir = config.ExpandHome(p.Service.Dir, env.Home)
		}
		timeout := DefaultTimeout
		if p.Service.TimeoutSeconds > 0 {
			timeout = time.Duration(p.Service.TimeoutSeconds) * time.Second
		}
		cmdEnv := CleanEnv(env.Home, env.User, env.TmpDir, p.Service.Name)
		r := run(Command{Script: p.Service.Restart, Dir: dir, Env: cmdEnv, Timeout: timeout})
		o.ExitCode, o.DurationMs, o.OutputTail = r.ExitCode, r.Duration.Milliseconds(), tail(r.Output, r.Err)
		if r.ExitCode != 0 {
			o.Status = StatusFailed
			if p.Service.Verify != "" {
				o.VerifyStatus = VerifyNotRun
			}
			out = append(out, o)
			continue
		}
		o.Status = StatusOK
		if p.Service.Verify != "" {
			v := run(Command{Script: p.Service.Verify, Dir: dir, Env: cmdEnv, Timeout: timeout})
			o.VerifyExit = v.ExitCode
			o.DurationMs += v.Duration.Milliseconds()
			if v.ExitCode == 0 {
				o.VerifyStatus = VerifyOK
			} else {
				o.VerifyStatus, o.Status = VerifyFailed, StatusVerifyFailed
				o.OutputTail = tail(append(append([]byte{}, r.Output...), append([]byte("\n[verify]\n"), v.Output...)...), v.Err)
			}
		}
		out = append(out, o)
	}
	return out, nil
}

// SummaryLine is the one-line summary for notifications and terminals, e.g.
// "bounced 2 services: api ok, worker FAILED (exit 1); skipped 1".
func SummaryLine(outcomes []store.ServiceOutcome) string {
	var ran []string
	skipped := 0
	for _, o := range outcomes {
		switch o.Status {
		case StatusSkipped:
			skipped++
		case StatusOK:
			ran = append(ran, o.Name+" ok")
		case StatusVerifyFailed:
			ran = append(ran, fmt.Sprintf("%s VERIFY FAILED (exit %d)", o.Name, o.VerifyExit))
		default:
			ran = append(ran, fmt.Sprintf("%s FAILED (exit %d)", o.Name, o.ExitCode))
		}
	}
	return fmt.Sprintf("bounced %d services: %s; skipped %d", len(ran), strings.Join(ran, ", "), skipped)
}

// Check validates declarations without running anything: config shape (already
// enforced by config.Load) plus that each directory exists. Returns one problem
// per line; empty means all good.
func Check(list []config.Service, home string) []string {
	var problems []string
	for _, s := range list {
		if err := config.ServiceDirExists(s, home); err != nil {
			problems = append(problems, err.Error())
		}
		if s.Match == "" {
			problems = append(problems, fmt.Sprintf("services %q: note: no match pattern, so it is bounced after every restart", s.Name))
		}
	}
	return problems
}

// tail keeps the last outputTailBytes of output, prefixed by the run error when
// there is one.
func tail(output []byte, err error) string {
	s := strings.TrimSpace(string(output))
	if len(s) > outputTailBytes {
		s = "..." + s[len(s)-outputTailBytes:]
	}
	if err != nil {
		if s != "" {
			return err.Error() + "\n" + s
		}
		return err.Error()
	}
	return s
}

// AppendOutcomes writes outcomes as JSON lines to the marker file the daemon
// ingests (the interactive path; the CLI never writes the database).
func AppendOutcomes(path string, outcomes []store.ServiceOutcome) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("open service outcome marker %s: %w", path, err)
	}
	var buf bytes.Buffer
	for _, o := range outcomes {
		line, err := json.Marshal(o)
		if err != nil {
			_ = f.Close()
			return fmt.Errorf("encode service outcome %s: %w", o.Name, err)
		}
		buf.Write(append(line, '\n'))
	}
	if _, err := f.Write(buf.Bytes()); err != nil {
		_ = f.Close()
		return fmt.Errorf("write service outcome marker %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close service outcome marker %s: %w", path, err)
	}
	return nil
}

// ReadOutcomes reads the marker file. A missing file is no outcomes; bad lines
// are returned as problems and skipped. The daemon re-reads the whole file every
// poll; InsertServiceOutcome deduplicates by (run_at_ms, name).
func ReadOutcomes(path string) ([]store.ServiceOutcome, []string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("open service outcome marker %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	var out []store.ServiceOutcome
	var problems []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		var o store.ServiceOutcome
		if err := json.Unmarshal(sc.Bytes(), &o); err != nil {
			problems = append(problems, err.Error())
			continue
		}
		out = append(out, o)
	}
	if err := sc.Err(); err != nil {
		return out, problems, fmt.Errorf("read service outcome marker %s: %w", path, err)
	}
	return out, problems, nil
}

// MarkerPath is the JSON-lines file the CLI appends outcomes to and the daemon
// ingests: service-outcomes.jsonl in the data directory.
func MarkerPath(dataDir string) string {
	return filepath.Join(dataDir, "service-outcomes.jsonl")
}
