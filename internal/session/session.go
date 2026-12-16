// Package session answers "what is true right now for this Claude Code session?"
// for the two commands Claude Code runs on its own: `stalewatch hook` (SessionStart
// and UserPromptSubmit hooks) and `stalewatch statusline`.
//
// Flow, shared by both commands:
//
//  1. LoadProcTable (proctable_darwin.go) reads the whole process table with one
//     sysctl call: no `ps`, no exec, well under a millisecond.
//  2. FindSession walks up from the calling process's parent to the nearest
//     ancestor named like Claude Code ("claude" / "claude.exe"): that process is
//     the session. FindFseventsd finds the live fseventsd in the same table.
//  3. Gather reads the daemon's database (read-only) into an Inputs value, and
//     the caller sets Inputs.SessionRuntime from its Classify function
//     (classify.Classify in production: one sysctl plus the Mach-O header of
//     the session's executable).
//  4. Evaluate turns Inputs into Facts. It is a pure function, so tests fabricate
//     Inputs directly; rendering (hook text, status line) lives in the callers.
//
// The staleness rule, shared with `stalewatch status` exit codes: a session
// whose Claude Code process started before the current fseventsd instance is
// stale when its internal/evidence verdict is "confirmed deaf" or "expected
// deaf". The verdict starts from the runtime's classification
// (internal/classify) and uses what the daemon stored about the process: a
// session with no FSEvents watcher thread, or whose watcher thread ran after
// the restart, or that a client dump of the current instance lists, is not
// stale. Measured by the compatibility harness (docs/COMPATIBILITY.md): when
// fseventsd restarts, node and bun fs.watch watchers that already existed keep
// running but never receive another event and never see an error; only
// restarting the process fixes them. Claude Code's native build is a Bun
// executable, so its own watchers (settings, skills, CLAUDE.md) are expected
// deaf unless the evidence says otherwise. A session on an unknown runtime is
// not reported as stale.
package session

import (
	"fmt"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/evidence"
	"github.com/andymboyle/stalewatch/internal/procs"
	"github.com/andymboyle/stalewatch/internal/store"
)

// SessionNames are the process names that identify a Claude Code session,
// matched with procs.Matches (the same rule as the daemon's track_process_names).
// The daemon sees "claude" because `ps -o comm` reports argv[0]; the kernel's
// p_comm, which LoadProcTable reads, is the executable's file name "claude.exe"
// for the native installer. Both are listed so either view matches.
var SessionNames = []string{"claude", "claude.exe"}

// maxWalk bounds the parent walk so a malformed table can never loop forever.
const maxWalk = 64

// Proc is the slice of the kernel's process record stalewatch needs.
type Proc struct {
	PID       int
	PPID      int
	StartedAt time.Time
	Name      string
}

// ProcTable maps pid to process.
type ProcTable map[int]Proc

// Alert kinds, also used as keys in the hook's once-only state.
const (
	AlertMemory        = "memory"
	AlertStringTable   = "string_table"
	AlertTableTooLarge = "table_too_large"
	AlertProbeFailures = "probe_failures"
)

// Inputs is everything Evaluate needs. Gather fills it from the database; tests
// build it by hand.
type Inputs struct {
	Now time.Time
	Cfg config.Config
	// Fseventsd is the live fseventsd process (from the process table).
	Fseventsd Proc
	// Session is the Claude Code process; SessionFound is false when the parent
	// walk found none (then Stale is never reported).
	Session      Proc
	SessionFound bool
	// SessionRuntime classifies the session's runtime; the zero value (no
	// classification) is treated like classify.Unknown.
	SessionRuntime classify.Verdict
	// SessionEvidence is the daemon's evidence row for the session (nil when
	// none); SessionDump/SessionDumpAtMs what the current instance's client
	// dumps show about it (evidence.DumpFacts).
	SessionEvidence *store.ProcessEvidence
	SessionDump     evidence.DumpPresence
	SessionDumpAtMs int64
	// RestartSource/RestartReason describe what started the live fseventsd, when
	// the daemon recorded this instance ("" otherwise).
	InstanceRecorded bool
	RestartSource    string
	RestartReason    string
	// FootprintBytes is the newest memory sample of the live instance, -1 when
	// there is none.
	FootprintBytes int64
	// StringTableCount is from the newest global state record logged by the live
	// instance, -1 when there is none.
	StringTableCount int64
	// TableTooLargeCount counts "event table has grown too large" warnings the
	// live instance logged.
	TableTooLargeCount int
	// ConsecutiveProbeFailures is the run of failed fresh delivery probes, newest
	// first, capped at the configured threshold.
	ConsecutiveProbeFailures int
	// LastPollAt is the daemon's last poll (unix seconds), 0 when unknown.
	LastPollAt int64
	// ConfigError is "" when config.json is valid, else why it is not (from
	// LoadConfig). Cfg is then the daemon's last valid config or the defaults.
	ConfigError string
}

// Alert is one active alert condition with the numbers that triggered it.
type Alert struct {
	Kind      string
	Value     int64
	Threshold int64
}

// Facts is the evaluated answer both commands render.
type Facts struct {
	Fseventsd Proc
	// InstanceKey identifies the live fseventsd instance ("pid@startunix"); the
	// hook keys its once-only state on it so a second restart is reported again.
	InstanceKey    string
	RestartSource  string
	RestartReason  string
	Session        Proc
	SessionFound   bool
	SessionRuntime classify.Verdict
	// StartedBeforeRestart: the session started before the live fseventsd.
	// SessionVerdict: internal/evidence's verdict for the session.
	// Stale: StartedBeforeRestart and SessionVerdict is confirmed or expected deaf.
	StartedBeforeRestart bool
	SessionVerdict       evidence.Result
	Stale                bool
	DaemonDown           bool
	SecondsSincePoll     int64 // -1 when the daemon never polled
	FootprintBytes       int64 // -1 when unknown
	Alerts               []Alert
	ConfigError          string // "" when config.json is valid
}

// FindSession walks up from startPID (the caller's parent) and returns the
// nearest process, startPID included, whose name matches SessionNames.
func FindSession(table ProcTable, startPID int) (Proc, bool) {
	pid := startPID
	for i := 0; i < maxWalk && pid > 1; i++ {
		p, ok := table[pid]
		if !ok {
			return Proc{}, false
		}
		if procs.Matches(p.Name, SessionNames) {
			return p, true
		}
		pid = p.PPID
	}
	return Proc{}, false
}

// FindFseventsd returns the fseventsd process from the table.
func FindFseventsd(table ProcTable) (Proc, bool) {
	for _, p := range table {
		if p.Name == "fseventsd" {
			return p, true
		}
	}
	return Proc{}, false
}

// Evaluate applies the rules. Alerts follow `stalewatch status` exactly, but are
// only reported while the daemon's data is fresh: with the daemon down the
// numbers are out of date, so the only things said are "daemon down" and the
// staleness verdict (which rests on the live process table, not the database).
func Evaluate(in Inputs) Facts {
	f := Facts{
		Fseventsd:        in.Fseventsd,
		InstanceKey:      InstanceKey(in.Fseventsd),
		RestartSource:    in.RestartSource,
		RestartReason:    in.RestartReason,
		Session:          in.Session,
		SessionFound:     in.SessionFound,
		SessionRuntime:   in.SessionRuntime,
		SecondsSincePoll: -1,
		FootprintBytes:   in.FootprintBytes,
		ConfigError:      in.ConfigError,
	}
	if in.LastPollAt > 0 {
		f.SecondsSincePoll = in.Now.Unix() - in.LastPollAt
	}
	f.DaemonDown = f.SecondsSincePoll < 0 || f.SecondsSincePoll > int64(in.Cfg.DaemonStaleAfterSeconds)
	// Seconds resolution on both sides, matching how the daemon stores start times.
	f.StartedBeforeRestart = in.SessionFound && in.Session.StartedAt.Unix() < in.Fseventsd.StartedAt.Unix()
	watcher, roseAt := evidence.WatcherFromRow(in.SessionEvidence, in.Fseventsd.StartedAt.Unix())
	f.SessionVerdict = evidence.Decide(evidence.Facts{Expectation: in.SessionRuntime.Expectation, StartedBeforeRestart: f.StartedBeforeRestart,
		Watcher: watcher, CPURoseAt: roseAt, Dump: in.SessionDump, DumpAtMs: in.SessionDumpAtMs})
	f.Stale = f.StartedBeforeRestart && f.SessionVerdict.Verdict.Stale()
	if f.DaemonDown {
		f.FootprintBytes = -1
		return f
	}
	if in.FootprintBytes > in.Cfg.MemoryAlertBytes {
		f.Alerts = append(f.Alerts, Alert{Kind: AlertMemory, Value: in.FootprintBytes, Threshold: in.Cfg.MemoryAlertBytes})
	}
	if in.StringTableCount > in.Cfg.StringTableAlertCount {
		f.Alerts = append(f.Alerts, Alert{Kind: AlertStringTable, Value: in.StringTableCount, Threshold: in.Cfg.StringTableAlertCount})
	}
	if in.TableTooLargeCount > 0 {
		f.Alerts = append(f.Alerts, Alert{Kind: AlertTableTooLarge, Value: int64(in.TableTooLargeCount)})
	}
	if in.ConsecutiveProbeFailures >= in.Cfg.ProbeFailureAlertCount {
		f.Alerts = append(f.Alerts, Alert{Kind: AlertProbeFailures, Value: int64(in.ConsecutiveProbeFailures), Threshold: int64(in.Cfg.ProbeFailureAlertCount)})
	}
	return f
}

// InstanceKey renders the pid-reuse-safe identity of an fseventsd instance.
func InstanceKey(p Proc) string {
	return fmt.Sprintf("%d@%d", p.PID, p.StartedAt.Unix())
}
