// Package statusline implements `stalewatch statusline`, a Claude Code status
// line command: one short line with the fseventsd footprint and state.
//
// It runs the same pipeline as the hook (session.Locate -> Gather -> Evaluate)
// and renders Facts as text. Claude Code re-runs it after every assistant
// message (debounced 300 ms) and cancels an in-flight run when a new one starts,
// so it must be fast and must never print an error: any failure or a run past
// the deadline prints the neutral "fsev ?" and is logged to the status line log.
//
// Shapes (states combine, separated by spaces):
//
//	fsev 5.1MB ok
//	fsev 1.2GB high            memory, string table or "grown too large" alert
//	fsev 12MB nodeliv          delivery probes failing
//	fsev 5.1MB stale           this session started before the current fseventsd and is confirmed or expected deaf
//	fsev ? (daemon down)       daemon data out of date (stale may follow)
//	fsev 5.1MB ok config invalid: <reason>   config.json is invalid (any shape;
//	                           reason cut to maxReason characters)
//	fsev ?                     error
//
// Non-ok states are yellow (ANSI 33); the Claude Code docs say the status line
// renders ANSI colour codes. NO_COLOR in the environment turns colour off.
package statusline

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/session"
	"github.com/andymboyle/stalewatch/internal/store"
)

// ErrorLine is printed on any failure.
const ErrorLine = "fsev ?"

// maxStdin bounds how much status line JSON is drained; it is not otherwise used
// because the session is found from the process tree, not from session_id.
const maxStdin = 1 << 20

// Env mirrors hook.Env: explicit inputs so tests need no real system.
type Env struct {
	Paths      config.Paths
	LogPath    string
	Now        func() time.Time
	ParentPID  int
	SessionPID int // >0 overrides the walk (STALEWATCH_SESSION_PID)
	LoadTable  func() (session.ProcTable, error)
	Classify   func(pid int, name string) classify.Verdict // session runtime (classify.Classify)
	Deadline   time.Duration
	Color      bool
}

// Run prints exactly one line and returns 0.
func Run(stdin io.Reader, stdout io.Writer, env Env) int {
	start := time.Now()
	type outcome struct {
		line string
		err  error
	}
	done := make(chan outcome, 1)
	go func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(stdin, maxStdin))
		f, err := facts(env)
		if err != nil {
			done <- outcome{err: err}
			return
		}
		done <- outcome{line: Render(f, env.Color)}
	}()
	var o outcome
	select {
	case o = <-done:
	case <-time.After(env.Deadline):
		o = outcome{err: fmt.Errorf("deadline %s exceeded", env.Deadline)}
	}
	if o.err != nil {
		session.AppendLog(env.LogPath, map[string]any{"command": "statusline", "error": o.err.Error(), "duration_ms": time.Since(start).Milliseconds()})
		fmt.Fprintln(stdout, ErrorLine)
		return 0
	}
	fmt.Fprintln(stdout, o.line)
	return 0
}

func facts(env Env) (session.Facts, error) {
	table, err := env.LoadTable()
	if err != nil {
		return session.Facts{}, err
	}
	fsev, sess, found, err := session.Locate(table, env.ParentPID, env.SessionPID)
	if err != nil {
		return session.Facts{}, err
	}
	st, err := store.OpenReader(env.Paths.DBPath)
	if err != nil {
		return session.Facts{}, err
	}
	defer func() { _ = st.Close() }()
	cfg, cfgProblem, err := session.LoadConfig(st, env.Paths.ConfigPath)
	if err != nil {
		return session.Facts{}, err
	}
	in, err := session.Gather(st, cfg, env.Now(), fsev, sess, found)
	if err != nil {
		return session.Facts{}, err
	}
	in.ConfigError = cfgProblem
	if found {
		in.SessionRuntime = env.Classify(sess.PID, sess.Name)
	}
	return session.Evaluate(in), nil
}

// maxReason bounds the config error shown in the status line.
const maxReason = 60

// Render turns Facts into the status line text. Pure.
func Render(f session.Facts, color bool) string {
	suffix := ""
	if f.ConfigError != "" {
		reason := f.ConfigError
		if len(reason) > maxReason {
			reason = reason[:maxReason] + "..."
		}
		suffix = " " + paint("config invalid: "+reason, color)
	}
	var states []string
	if f.DaemonDown {
		line := "fsev ? (daemon down)"
		if f.Stale {
			line += " " + paint("stale", color)
		}
		return line + suffix
	}
	high, nodeliv := false, false
	for _, a := range f.Alerts {
		if a.Kind == session.AlertProbeFailures {
			nodeliv = true
		} else {
			high = true
		}
	}
	if high {
		states = append(states, paint("high", color))
	}
	if nodeliv {
		states = append(states, paint("nodeliv", color))
	}
	if f.Stale {
		states = append(states, paint("stale", color))
	}
	if len(states) == 0 {
		states = append(states, "ok")
	}
	return "fsev " + CompactBytes(f.FootprintBytes) + " " + strings.Join(states, " ") + suffix
}

// paint colours a non-ok state yellow. Claude Code runs the status line without
// a terminal, so the caller decides colour from NO_COLOR alone (not
// format.ColorEnabled, which would see no terminal and turn it off).
func paint(word string, color bool) string {
	return format.Yellow(color, word)
}

// CompactBytes formats binary units without a space: "812B", "5.1MB", "312MB",
// "1.2GB". One decimal below 10 units, none above. "?" when unknown (< 0).
func CompactBytes(n int64) string {
	if n < 0 {
		return "?"
	}
	if n < 1024 {
		return fmt.Sprintf("%dB", n)
	}
	v := float64(n)
	unit := ""
	for _, u := range []string{"KB", "MB", "GB", "TB"} {
		v /= 1024
		unit = u
		if v < 1024 {
			break
		}
	}
	if v < 10 {
		return fmt.Sprintf("%.1f%s", v, unit)
	}
	return fmt.Sprintf("%.0f%s", v, unit)
}
