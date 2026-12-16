// Package evidence turns "this runtime is expected to go deaf" (internal/classify)
// into a per-process verdict where there is something better than the runtime
// to go on. Three kinds of evidence, all gathered without root:
//
//  1. Watcher thread (threads_darwin.go, sample.go). The shape measured to go
//     deaf is an FSEvents stream on a secondary thread's CFRunLoop. libuv (node)
//     and Bun create that thread the first time the process watches a path and
//     keep it for the life of the process. A process without such a thread has
//     no stream that can go deaf. Bun names its thread "CFThreadLoop", so libproc
//     alone finds it; libuv's thread is unnamed, so node (and anything else
//     without the name) needs one `sample` run to see the uv__cf_loop_runner
//     frame. Checked by the daemon only, once per process, cached in the
//     database (store.ProcessEvidence).
//  2. Proof of life. The watcher thread only runs when a message arrives (an
//     event batch, or the watcher set being rebuilt). Its CPU time rising after
//     the restart means it heard from the current fseventsd: alive. No rise
//     proves nothing (the watched files may just be quiet).
//  3. Client dumps. fseventsd's "FSEvents Client State" log record lists every
//     registered stream's pid. A dump whose listed client count equals the
//     num_clients in the same record is complete; in a complete dump from the
//     current instance, a missing pid has no stream registered with it.
//     Dumps appear only when something with root triggers them.
//
// Decide combines them into a Verdict. It is pure; the daemon writes the
// evidence (internal/daemon/evidence.go) and readers (report, session) read it
// from the database and call Decide, so the hook and status line never run
// libproc or sample themselves.
//
// Measured on one Mac (macOS 14.6, Apple Silicon); see README "Classification".
package evidence

import (
	"fmt"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/store"
)

// BunWatcherThreadName is the pthread name of Bun's FSEvents run-loop thread.
const BunWatcherThreadName = "CFThreadLoop"

// Thread is one thread as libproc reports it.
type Thread struct {
	ID    uint64
	Name  string
	CPUNs uint64 // user + system CPU time, nanoseconds
}

// Detection methods stored with a Detection.
const (
	MethodLibproc = "libproc" // found by thread name
	MethodSample  = "sample"  // found (or not) in a sample call graph
)

// Detection is the result of looking for FSEvents run-loop threads.
type Detection struct {
	HasWatcher bool
	TIDs       []uint64 // watcher thread ids (empty when HasWatcher is false)
	Kind       string   // what the threads were recognised as
	Method     string   // MethodLibproc or MethodSample
	// MaxTID is the largest thread id the process had when checked; a later
	// thread with a larger id was created after the check.
	MaxTID uint64
}

// FromThreadNames finds Bun's named watcher thread with libproc data alone.
// HasWatcher false means "not identifiable by name", not "no watcher": the
// caller samples the process to find out.
func FromThreadNames(threads []Thread) Detection {
	d := Detection{Method: MethodLibproc}
	for _, t := range threads {
		d.MaxTID = max(d.MaxTID, t.ID)
		if t.Name == BunWatcherThreadName {
			d.HasWatcher = true
			d.TIDs = append(d.TIDs, t.ID)
		}
	}
	if d.HasWatcher {
		d.Kind = "Bun CFThreadLoop thread"
	}
	return d
}

// Rose reports whether any watcher thread's CPU time is above its baseline.
// Threads missing from either side are ignored: a thread absent from the
// baseline is not comparable, and one absent now has exited.
func Rose(watcherTIDs []uint64, baseline map[uint64]uint64, threads []Thread) bool {
	now := map[uint64]uint64{}
	for _, t := range threads {
		now[t.ID] = t.CPUNs
	}
	for _, tid := range watcherTIDs {
		b, okB := baseline[tid]
		n, okN := now[tid]
		if okB && okN && n > b {
			return true
		}
	}
	return false
}

// Verdict is the per-process answer shown by status, stale and the hook.
type Verdict string

const (
	// NoWatcher: no FSEvents run-loop thread when last checked. Cannot be deaf
	// at that time; a process can create one later (the daemon re-checks).
	NoWatcher Verdict = "no_watcher"
	// Alive: heard from the current fseventsd (watcher thread CPU rose after
	// the restart, or listed in a client dump of the current instance).
	Alive Verdict = "alive"
	// ConfirmedDeaf: has the watcher thread, started before the restart, and
	// is absent from a complete client dump of the current instance.
	ConfirmedDeaf Verdict = "confirmed_deaf"
	// ExpectedDeaf: deaf-classed runtime with no further evidence either way
	// (has the watcher thread, or was not checked yet).
	ExpectedDeaf Verdict = "expected_deaf"
	// Unknown: runtime not measured (classify.Unknown).
	Unknown Verdict = "unknown"
	// Survives: runtime observed to survive restarts (classify.Survives).
	Survives Verdict = "survives"
	// AfterRestart: started after the current fseventsd instance; not affected.
	AfterRestart Verdict = "started_after_restart"
)

// Order is the display order of verdicts in stale lists: the ones to act on first.
var Order = []Verdict{ConfirmedDeaf, ExpectedDeaf, Unknown, Alive, NoWatcher, Survives, AfterRestart}

// Stale is the one staleness rule shared by status exit codes, the hook and
// the status line: only confirmed and expected deaf count.
func (v Verdict) Stale() bool { return v == ConfirmedDeaf || v == ExpectedDeaf }

// Label is the human wording of a verdict.
func (v Verdict) Label() string {
	switch v {
	case NoWatcher:
		return "no watcher"
	case Alive:
		return "alive"
	case ConfirmedDeaf:
		return "confirmed deaf"
	case ExpectedDeaf:
		return "expected deaf"
	case Survives:
		return "expected fine"
	case AfterRestart:
		return "started after restart"
	}
	return "unknown"
}

// DumpPresence is what the newest usable client dump of the current
// fseventsd instance says about a pid.
type DumpPresence int

const (
	DumpNone    DumpPresence = iota // no usable dump: no evidence
	DumpPresent                     // listed in a dump of the current instance (complete or not)
	DumpAbsent                      // missing from a complete dump of the current instance
)

// WatcherCheck is a stored Detection as Decide needs it.
type WatcherCheck struct {
	HasWatcher bool
	Kind       string
	Method     string
	CheckedAt  int64 // unix seconds
}

// Facts is everything Decide looks at for one process.
type Facts struct {
	Expectation          classify.Expectation
	StartedBeforeRestart bool
	// Watcher is nil when the process was never checked.
	Watcher *WatcherCheck
	// CPURoseAt is when a watcher thread's CPU time was first seen above its
	// baseline taken under the current fseventsd instance (0: not seen). The
	// caller passes 0 when the baseline belongs to an earlier instance.
	CPURoseAt int64
	Dump      DumpPresence
	DumpAtMs  int64 // log time of the dump behind Dump (0 for DumpNone)
}

// Result is a verdict and the evidence behind it, in words.
type Result struct {
	Verdict  Verdict
	Evidence string
}

// Decide applies the evidence in order of strength. Presence in a dump and a
// CPU rise are direct observations of the current fseventsd talking to the
// process, so they win over everything; a missing watcher thread comes next;
// absence from a complete dump only confirms deafness for a process known to
// have the watcher thread (a process with no thread is absent too).
func Decide(f Facts) Result {
	if !f.StartedBeforeRestart {
		return Result{AfterRestart, "started after the current fseventsd instance"}
	}
	if f.Dump == DumpPresent {
		return Result{Alive, fmt.Sprintf("listed in the FSEvents client dump the current fseventsd logged at %s", clock(f.DumpAtMs/1000))}
	}
	switch f.Expectation {
	case classify.Survives:
		return Result{Survives, "runtime observed to survive fseventsd restarts"}
	case classify.Deaf:
	default:
		return Result{Unknown, "runtime not measured"}
	}
	if f.CPURoseAt > 0 {
		return Result{Alive, fmt.Sprintf("its FSEvents thread ran at %s, after the restart, so it is receiving from the current fseventsd", clock(f.CPURoseAt))}
	}
	w := f.Watcher
	if w == nil {
		return Result{ExpectedDeaf, "runtime expected deaf; its threads have not been checked yet"}
	}
	if !w.HasWatcher {
		return Result{NoWatcher, fmt.Sprintf("no FSEvents run-loop thread when checked at %s (%s), so nothing to go deaf then; it could start watching later", clock(w.CheckedAt), w.Method)}
	}
	if f.Dump == DumpAbsent {
		return Result{ConfirmedDeaf, fmt.Sprintf("has %s, and no stream registered in the complete client dump the current fseventsd logged at %s", article(w.Kind), clock(f.DumpAtMs/1000))}
	}
	return Result{ExpectedDeaf, fmt.Sprintf("has %s; no sign of life since the restart (no CPU on that thread, no client dump listing it)", article(w.Kind))}
}

// article prefixes a thread kind for a sentence ("a libuv FSEvents thread ...").
func article(kind string) string {
	if kind == "" {
		return "an FSEvents run-loop thread"
	}
	return "a " + kind
}

// clock renders a unix time as local "2006-01-02 15:04".
func clock(unix int64) string {
	return time.Unix(unix, 0).Format("2006-01-02 15:04")
}

// JoinTIDs and SplitTIDs store thread ids as a comma-separated column.
func JoinTIDs(tids []uint64) string {
	parts := make([]string, len(tids))
	for i, t := range tids {
		parts[i] = fmt.Sprint(t)
	}
	return strings.Join(parts, ",")
}

// SplitTIDs parses JoinTIDs output; malformed entries are skipped.
func SplitTIDs(s string) []uint64 {
	var out []uint64
	for _, p := range strings.Split(s, ",") {
		var v uint64
		if _, err := fmt.Sscan(p, &v); err == nil {
			out = append(out, v)
		}
	}
	return out
}

// WatcherFromRow turns a stored evidence row into Decide's Watcher and
// CPURoseAt for the fseventsd instance that started at instStartedAt. A nil
// row, or one whose detection never ran, gives (nil, 0); a CPU rise measured
// against an earlier instance's baseline does not count.
func WatcherFromRow(row *store.ProcessEvidence, instStartedAt int64) (*WatcherCheck, int64) {
	if row == nil {
		return nil, 0
	}
	var rose int64
	if row.CPUInstanceStartedAt == instStartedAt {
		rose = row.CPURoseAt
	}
	if row.CheckedAt == 0 {
		return nil, rose
	}
	return &WatcherCheck{HasWatcher: row.HasWatcher, Kind: row.WatcherKind, Method: row.Method, CheckedAt: row.CheckedAt}, rose
}

// DumpFacts says what the current instance's client dumps show about one
// process. present maps pid to the newest log time (ms) of a current-instance
// dump listing it (store.ClientPIDsLoggedBy); complete and completePIDs are
// the newest complete current-instance dump (store.LatestCompleteClientDump,
// nil when none). A dump only speaks for a process that already existed when
// it was logged, which also guards against pid reuse.
func DumpFacts(present map[int]int64, complete *store.ClientDump, completePIDs map[int]bool, pid int, startedAt int64) (DumpPresence, int64) {
	if ms, ok := present[pid]; ok && startedAt*1000 <= ms {
		return DumpPresent, ms
	}
	if complete != nil && !completePIDs[pid] && startedAt*1000 <= complete.LoggedAtMs {
		return DumpAbsent, complete.LoggedAtMs
	}
	return DumpNone, 0
}
