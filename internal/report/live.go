// Package report builds and renders the read-only commands: status, stale,
// clients and history. Each command has a Build function that turns database rows
// plus a Live snapshot into a plain struct (also the --json shape), and a Render
// function that prints that struct for humans. Build functions do no I/O beyond the
// store, so tests feed them a temp database and a fabricated Live snapshot.
//
// The staleness rule lives here: a tracked process that started before the current
// fseventsd instance is "possibly stale". It is only "possibly" because stalewatch cannot
// see inside another process; many apps (Finder, editors) re-register their
// FSEvents streams after the daemon restarts, while others (dev servers,
// tsserver, some CLIs) silently stop receiving events. The list over-reports by
// design. One exception narrows it: a process named in an "FSEvents Client State"
// record logged by the current instance (after the process started) demonstrably
// holds a stream with the new daemon, so it is not reported as possibly stale.
//
// Each possibly-stale process also carries an expectation from internal/classify
// (deaf, survives or unknown, by runtime family, with the harness evidence) and
// a verdict from internal/evidence that refines "deaf" with what the daemon
// observed: no watcher, alive, confirmed deaf or expected deaf.
// ExpectedAffected = possibly stale and the verdict is confirmed or expected
// deaf (evidence.Verdict.Stale); that, not PossiblyStale alone, drives status
// verdicts and exit codes, the same rule the hook and status line use.
package report

import (
	"os"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/evidence"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
	"github.com/andymboyle/stalewatch/internal/helper"
	"github.com/andymboyle/stalewatch/internal/procs"
	"github.com/andymboyle/stalewatch/internal/store"
)

// Live is what a reader observes directly at call time, independent of how fresh
// the daemon's data is: the running fseventsd instance, the user's processes and
// whether the sudoers helper is installed. Classify inspects a live process's
// runtime (classify.Classify in production; tests pass a fake, and nil means
// classify by process name only, without touching the process).
type Live struct {
	Now             time.Time
	Instance        fseventsd.Instance
	Procs           []procs.Process
	HelperInstalled bool
	Classify        func(pid int, name string) classify.Verdict
}

// GatherLive collects the live snapshot (pgrep + two ps calls, plus a
// non-prompting `sudo -n -l` only when /etc/sudoers.d/stalewatch exists; no root,
// no top).
func GatherLive() (Live, error) {
	inst, err := fseventsd.CurrentInstance()
	if err != nil {
		return Live{}, err
	}
	list, err := procs.ListUser(os.Getuid())
	if err != nil {
		return Live{}, err
	}
	return Live{Now: time.Now(), Instance: inst, Procs: list, HelperInstalled: helper.Installed(helper.ExecRunner), Classify: classify.Classify}, nil
}

// TrackedProcess is a tracked process that is still alive, as shown to users.
type TrackedProcess struct {
	PID           int    `json:"pid"`
	Name          string `json:"name"`
	StartedAt     string `json:"started_at"`
	AgeSeconds    int64  `json:"age_seconds"`
	TTY           string `json:"tty"`
	Worktree      string `json:"worktree"`
	Cwd           string `json:"cwd"`
	Cmdline       string `json:"cmdline"`
	TrackedReason string `json:"tracked_reason"`
	PossiblyStale bool   `json:"possibly_stale"`
	// Reregistered is true when a client-state record from the current fseventsd
	// instance lists this process, i.e. it holds a stream with the new daemon.
	Reregistered bool `json:"reregistered_with_current_instance"`
	// Runtime, Expectation and the basis fields come from internal/classify: what
	// this process's runtime family is observed to do across a restart.
	// RuntimeSignal says how the runtime was detected, ExpectationEvidence cites
	// the harness results, ExpectationBasis is the two joined for humans.
	Runtime             string `json:"runtime"`
	Expectation         string `json:"expectation"`
	ExpectationBasis    string `json:"expectation_basis"`
	RuntimeSignal       string `json:"runtime_signal"`
	ExpectationEvidence string `json:"expectation_evidence"`
	// Verdict refines Expectation with observed evidence (internal/evidence):
	// no_watcher, alive, confirmed_deaf, expected_deaf, unknown, survives or
	// started_after_restart. VerdictEvidence says what it rests on.
	Verdict         string `json:"verdict"`
	VerdictEvidence string `json:"verdict_evidence"`
	// ExpectedAffected is PossiblyStale and Verdict is confirmed_deaf or
	// expected_deaf.
	ExpectedAffected bool `json:"expected_affected"`
}

// LiveTracked returns tracked rows whose (pid, start time) is present in the live
// process list, marking each as possibly stale or not against the live instance.
func LiveTracked(st *store.Store, live Live) ([]TrackedProcess, error) {
	rows, err := st.RecentProcesses(live.Now.Add(-7 * 24 * time.Hour).Unix())
	if err != nil {
		return nil, err
	}
	alive := map[[2]int64]procs.Process{}
	for _, p := range live.Procs {
		alive[[2]int64{int64(p.PID), p.StartedAt.Unix()}] = p
	}
	registered, err := st.ClientPIDsLoggedBy(live.Instance.PID, live.Instance.StartedAt.UnixMilli())
	if err != nil {
		return nil, err
	}
	instStart := live.Instance.StartedAt.Unix()
	evRows, err := st.AllProcessEvidence()
	if err != nil {
		return nil, err
	}
	complete, completePIDs, err := st.LatestCompleteClientDump(live.Instance.PID, live.Instance.StartedAt.UnixMilli())
	if err != nil {
		return nil, err
	}
	var out []TrackedProcess
	for _, r := range rows {
		lp, ok := alive[[2]int64{int64(r.PID), r.StartedAt}]
		if !ok {
			continue
		}
		dump, dumpAtMs := evidence.DumpFacts(registered, complete, completePIDs, r.PID, r.StartedAt)
		rereg := dump == evidence.DumpPresent
		stale := r.StartedAt < instStart && !rereg
		var v classify.Verdict
		if live.Classify != nil {
			v = live.Classify(r.PID, r.Name)
		} else {
			v = classify.FromBinary(r.Name, classify.Binary{})
		}
		var row *store.ProcessEvidence
		if e, ok := evRows[[2]int64{int64(r.PID), r.StartedAt}]; ok {
			row = &e
		}
		watcher, roseAt := evidence.WatcherFromRow(row, instStart)
		res := evidence.Decide(evidence.Facts{Expectation: v.Expectation, StartedBeforeRestart: r.StartedAt < instStart,
			Watcher: watcher, CPURoseAt: roseAt, Dump: dump, DumpAtMs: dumpAtMs})
		out = append(out, TrackedProcess{
			PID:                 r.PID,
			Name:                r.Name,
			StartedAt:           time.Unix(r.StartedAt, 0).Format(time.RFC3339),
			AgeSeconds:          live.Now.Unix() - r.StartedAt,
			TTY:                 lp.TTY,
			Worktree:            r.Worktree,
			Cwd:                 r.Cwd,
			Cmdline:             r.Cmdline,
			TrackedReason:       r.Reason,
			PossiblyStale:       stale,
			Reregistered:        rereg,
			Runtime:             string(v.Family),
			Expectation:         string(v.Expectation),
			ExpectationBasis:    v.Basis(),
			RuntimeSignal:       v.Signal,
			ExpectationEvidence: v.Evidence,
			Verdict:             string(res.Verdict),
			VerdictEvidence:     res.Evidence,
			ExpectedAffected:    stale && res.Verdict.Stale(),
		})
	}
	return out, nil
}

// Group is a set of processes sharing a terminal and a git worktree, the unit the user
// acts on ("go to that tab, restart that dev server").
type Group struct {
	// Expectation and Verdict are set when every process in the group shares
	// them (stale and restart lists group per verdict, so confirmed and
	// expected deaf groups come first).
	Expectation string           `json:"expectation,omitempty"`
	Verdict     string           `json:"verdict,omitempty"`
	TTY         string           `json:"tty"`
	Worktree    string           `json:"worktree"`
	Processes   []TrackedProcess `json:"processes"`
}

// GroupProcesses groups by (tty, worktree) in first-appearance order of the input,
// which callers sort by start time.
func GroupProcesses(list []TrackedProcess) []Group {
	var out []Group
	index := map[string]int{}
	for _, p := range list {
		key := p.TTY + "\x00" + p.Worktree
		i, ok := index[key]
		if !ok {
			i = len(out)
			index[key] = i
			out = append(out, Group{TTY: p.TTY, Worktree: p.Worktree})
		}
		out[i].Processes = append(out[i].Processes, p)
	}
	return out
}
