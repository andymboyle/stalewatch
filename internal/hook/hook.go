// Package hook implements `stalewatch hook`, the Claude Code command hook for
// the SessionStart and UserPromptSubmit events.
//
// Flow of one invocation (Run):
//
//	stdin JSON -> session.Locate (process table) -> session.Gather (read-only DB)
//	-> session.Evaluate -> Notes -> Filter (once-only state) -> stdout JSON
//
// Two rules outrank every feature:
//
//   - Never break or slow a prompt. Every error (no database, malformed stdin,
//     locked file, anything) is written as one JSON line to the hook log and the
//     hook exits 0 with no stdout. The whole run has a hard deadline; past it the
//     hook gives up silently. Only the process table (one sysctl), the
//     session's executable path (one sysctl) and Mach-O header, and the
//     database are read: no `ps`, `top`, `log`, `lsof`, sudo or osascript.
//   - Silent by default. A hook that prints on every prompt trains the agent to
//     ignore it and costs context on every turn, so output happens only when a
//     note applies AND has not been said in this session for this occurrence.
//
// Output uses the documented JSON form
// {"hookSpecificOutput":{"hookEventName":...,"additionalContext":...}}, which
// Claude Code adds to Claude's context for both events.
package hook

import (
	"bytes"
	"encoding/json"
	"errors"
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

// Events the hook answers. Any other hook_event_name is ignored silently.
const (
	EventSessionStart     = "SessionStart"
	EventUserPromptSubmit = "UserPromptSubmit"
)

// maxStdin bounds how much hook input is read; real inputs are a few KB (the
// prompt is included for UserPromptSubmit, pasted text can be large).
const maxStdin = 8 << 20

// Env is everything Run needs from the outside world, passed explicitly so tests
// can point it at a temp database, temp state dir and fabricated process table.
type Env struct {
	Paths      config.Paths
	StateDir   string // per-session once-only state files
	LogPath    string // JSON-lines hook log
	Now        func() time.Time
	ParentPID  int // where the session walk starts (os.Getppid())
	SessionPID int // >0 overrides the walk (STALEWATCH_SESSION_PID)
	LoadTable  func() (session.ProcTable, error)
	// Classify classifies the session's runtime (classify.Classify).
	Classify    func(pid int, name string) classify.Verdict
	Deadline    time.Duration
	PruneStates bool // remove old state files during this run
}

// Input is the part of the hook JSON stalewatch reads.
type Input struct {
	SessionID     string `json:"session_id"`
	HookEventName string `json:"hook_event_name"`
	Cwd           string `json:"cwd"`
	Source        string `json:"source"` // SessionStart only
}

// result is what the worker hands back to Run before the deadline.
type result struct {
	input   Input
	output  string // JSON to print, "" for silence
	keys    []string
	state   State
	changed bool
	err     error
}

// Run executes one hook invocation and returns the exit code, which is always 0.
func Run(stdin io.Reader, stdout io.Writer, env Env) int {
	start := time.Now()
	done := make(chan result, 1)
	go func() { done <- decide(stdin, env) }()

	var r result
	select {
	case r = <-done:
	case <-time.After(env.Deadline):
		session.AppendLog(env.LogPath, map[string]any{"command": "hook", "error": fmt.Sprintf("deadline %s exceeded, said nothing", env.Deadline), "duration_ms": time.Since(start).Milliseconds()})
		return 0
	}
	fields := map[string]any{"command": "hook", "event": r.input.HookEventName, "session_id": r.input.SessionID, "duration_ms": time.Since(start).Milliseconds()}
	if r.err != nil {
		fields["error"] = r.err.Error()
		session.AppendLog(env.LogPath, fields)
		return 0
	}
	// Record before printing: a failed state write means the same note would be
	// repeated on every prompt, so in that case say nothing this time.
	if r.changed {
		if err := SaveState(env.StateDir, r.state); err != nil {
			fields["error"] = err.Error()
			session.AppendLog(env.LogPath, fields)
			return 0
		}
	}
	if r.output == "" {
		return 0
	}
	fields["said"] = r.keys
	session.AppendLog(env.LogPath, fields)
	fmt.Fprintln(stdout, r.output)
	return 0
}

// decide does all the work without side effects except reading; Run decides
// whether its result is used.
func decide(stdin io.Reader, env Env) result {
	var r result
	raw, err := io.ReadAll(io.LimitReader(stdin, maxStdin))
	if err != nil {
		r.err = fmt.Errorf("read stdin: %w", err)
		return r
	}
	if err := json.Unmarshal(raw, &r.input); err != nil {
		r.err = fmt.Errorf("parse hook input: %w", err)
		return r
	}
	if r.input.HookEventName != EventSessionStart && r.input.HookEventName != EventUserPromptSubmit {
		return r
	}
	now := env.Now()
	if env.PruneStates {
		PruneStates(env.StateDir, now)
	}
	facts, err := currentFacts(env, now)
	if err != nil {
		r.err = err
		return r
	}
	state, err := LoadState(env.StateDir, r.input.SessionID)
	if err != nil {
		r.err = err
		return r
	}
	fresh, next, changed := Filter(Notes(facts), state, now)
	r.state, r.changed = next, changed
	if len(fresh) == 0 {
		return r
	}
	texts := make([]string, len(fresh))
	for i, n := range fresh {
		texts[i] = n.Text
		r.keys = append(r.keys, n.Key)
	}
	// SetEscapeHTML(false) keeps ">" readable instead of "\u003e"; both are valid JSON.
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err = enc.Encode(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName":     r.input.HookEventName,
		"additionalContext": strings.Join(texts, "\n\n"),
	}})
	if err != nil {
		r.err = fmt.Errorf("encode hook output: %w", err)
		return r
	}
	r.output = strings.TrimSpace(buf.String())
	return r
}

// currentFacts runs the shared session pipeline: process table, config,
// read-only database, Evaluate.
func currentFacts(env Env, now time.Time) (session.Facts, error) {
	table, err := env.LoadTable()
	if err != nil {
		return session.Facts{}, err
	}
	fsev, sess, found, err := session.Locate(table, env.ParentPID, env.SessionPID)
	if err != nil {
		return session.Facts{}, err
	}
	// Open the database before loading the config: a missing database means
	// stalewatch was never installed, and config.Load would otherwise write a
	// default config file for it.
	st, err := store.OpenReader(env.Paths.DBPath)
	if err != nil {
		return session.Facts{}, err
	}
	defer func() { _ = st.Close() }()
	cfg, cfgProblem, err := session.LoadConfig(st, env.Paths.ConfigPath)
	if err != nil {
		return session.Facts{}, err
	}
	in, err := session.Gather(st, cfg, now, fsev, sess, found)
	if err != nil {
		return session.Facts{}, err
	}
	in.ConfigError = cfgProblem
	if found {
		in.SessionRuntime = env.Classify(sess.PID, sess.Name)
	}
	return session.Evaluate(in), nil
}

// Explain prints what the hook would say right now for the calling shell's
// session, ignoring the once-only state, plus the facts behind it. For humans
// and agents debugging the hook; returns 0, or 2 on error.
func Explain(stdout io.Writer, env Env) int {
	now := env.Now()
	facts, err := currentFacts(env, now)
	if err != nil {
		if errors.Is(err, store.ErrNoDatabase) {
			fmt.Fprintln(stdout, "stalewatch hook: no database; the real hook would stay silent.")
		}
		fmt.Fprintf(stdout, "stalewatch hook: error (the real hook logs this and stays silent): %v\n", err)
		return 2
	}
	fmt.Fprintf(stdout, "fseventsd:  pid %d, started %s (%s)\n", facts.Fseventsd.PID, format.LocalTime(facts.Fseventsd.StartedAt.Unix()), facts.InstanceKey)
	if facts.SessionFound {
		fmt.Fprintf(stdout, "session:    pid %d %s, started %s, stale=%v\n", facts.Session.PID, facts.Session.Name, format.LocalTime(facts.Session.StartedAt.Unix()), facts.Stale)
		fmt.Fprintf(stdout, "runtime:    %s, expected %s (%s)\n", facts.SessionRuntime.Family, facts.SessionRuntime.Expectation, facts.SessionRuntime.Signal)
		fmt.Fprintf(stdout, "verdict:    %s (%s)\n", facts.SessionVerdict.Verdict.Label(), facts.SessionVerdict.Evidence)
	} else {
		fmt.Fprintln(stdout, "session:    no Claude Code process among the ancestors; staleness not judged")
	}
	fmt.Fprintf(stdout, "daemon:     down=%v, seconds since last poll %d\n", facts.DaemonDown, facts.SecondsSincePoll)
	fmt.Fprintf(stdout, "alerts:     %d active\n", len(facts.Alerts))
	notes := Notes(facts)
	if len(notes) == 0 {
		fmt.Fprintln(stdout, "\nThe hook would say nothing.")
		return 0
	}
	fmt.Fprintf(stdout, "\nThe hook would say (first time per session):\n")
	for _, n := range notes {
		fmt.Fprintf(stdout, "\n[%s]\n%s\n", n.Key, n.Text)
	}
	return 0
}
