package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/procs"
	"github.com/andymboyle/stalewatch/internal/store"
)

// evidenceFixture extends fixture with three more pre-restart node processes
// and the daemon's evidence for them, plus a complete client dump of the
// current instance (it lists fseventsd itself and Finder):
//
//	pid 101 node  no evidence                          -> expected deaf
//	pid 102 node  watcher thread, absent from the dump -> confirmed deaf
//	pid 103 node  sampled, no watcher thread           -> no watcher
//	pid 104 node  watcher thread CPU rose after restart -> alive
func evidenceFixture(t *testing.T) (*store.Store, Live) {
	t.Helper()
	st, live := fixture(t)
	T := live.Instance.StartedAt
	inst := T.Unix()
	var rows []store.Process
	for i, pid := range []int{102, 103, 104} {
		start := T.Add(-time.Duration(30+i) * time.Minute)
		rows = append(rows, store.Process{PID: pid, StartedAt: start.Unix(), PPID: 1, Name: "node", Cmdline: "node w.js", Worktree: "/w/project", TTY: "ttys005", Reason: "name"})
		live.Procs = append(live.Procs, procs.Process{PID: pid, PPID: 1, StartedAt: start, TTY: "ttys005", Name: "node"})
	}
	if err := st.SaveProcessScan(rows, nil, live.Now.Unix()); err != nil {
		t.Fatal(err)
	}
	checked := T.Add(5 * time.Minute).Unix()
	ev := []store.ProcessEvidence{
		{PID: 102, StartedAt: rows[0].StartedAt, CheckedAt: checked, Method: "sample", HasWatcher: true, WatcherTIDs: "9", WatcherKind: "libuv FSEvents thread (uv__cf_loop_runner)",
			CPUInstanceStartedAt: inst, CPUBaseline: map[uint64]uint64{9: 100}},
		{PID: 103, StartedAt: rows[1].StartedAt, CheckedAt: checked, Method: "sample", HasWatcher: false, CPUInstanceStartedAt: inst, CPUBaseline: map[uint64]uint64{}},
		{PID: 104, StartedAt: rows[2].StartedAt, CheckedAt: checked, Method: "sample", HasWatcher: true, WatcherTIDs: "11", WatcherKind: "libuv FSEvents thread (uv__cf_loop_runner)",
			CPUInstanceStartedAt: inst, CPUBaseline: map[uint64]uint64{11: 100}, CPURoseAt: T.Add(20 * time.Minute).Unix()},
	}
	if err := st.SaveProcessEvidence(ev); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertClientDump(store.ClientDump{LoggedAtMs: T.Add(30 * time.Minute).UnixMilli(), DaemonPID: 4242, NumClients: 2},
		[]store.ClientRow{{PID: 4242, Name: "fseventsd"}, {PID: 400, Name: "Finder"}}); err != nil {
		t.Fatal(err)
	}
	return st, live
}

// TestStaleCountRule: only confirmed and expected deaf count as stale, in
// stale, status (exit code and reason) and status --pid.
func TestStaleCountRule(t *testing.T) {
	st, live := evidenceFixture(t)
	r, err := BuildStale(st, live)
	if err != nil {
		t.Fatal(err)
	}
	want := VerdictCounts{ConfirmedDeaf: 1, ExpectedDeaf: 1, Alive: 1, NoWatcher: 1}
	if r.Count != 4 || r.Verdicts != want || r.StaleCount != 2 || r.DeafCount != 4 {
		t.Fatalf("stale report counts: count %d verdicts %+v stale %d deaf %d", r.Count, r.Verdicts, r.StaleCount, r.DeafCount)
	}
	var order []string
	for _, g := range r.Groups {
		order = append(order, g.Verdict)
	}
	if strings.Join(order, ",") != "confirmed_deaf,expected_deaf,alive,no_watcher" {
		t.Fatalf("group order %v", order)
	}
	data, _ := json.Marshal(r)
	for _, key := range []string{`"stale_count":2`, `"verdict_counts":{"confirmed_deaf":1,"expected_deaf":1,"alive":1,"no_watcher":1,"unknown":0,"survives":0}`,
		`"verdict":"no_watcher"`, `"verdict_evidence":"no FSEvents run-loop thread when checked`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("json lacks %s", key)
		}
	}
	var buf bytes.Buffer
	RenderStale(&buf, r, false)
	for _, w := range []string{"4 tracked processes started before it, 2 count as stale: 1 confirmed deaf, 1 expected deaf, 1 alive, 1 no watcher, 0 unknown, 0 expected fine",
		"[confirmed deaf] [tty ttys005]", "[no watcher] [tty ttys005]", "evidence: has a libuv FSEvents thread (uv__cf_loop_runner), and no stream registered in the complete client dump"} {
		if !strings.Contains(buf.String(), w) {
			t.Errorf("text lacks %q:\n%s", w, buf.String())
		}
	}

	s, err := BuildStatus(st, config.Default(), live, 0)
	if err != nil {
		t.Fatal(err)
	}
	if s.Verdict != "possibly_stale" || s.ExitCode != 1 || s.StaleCount != 2 || s.StaleVerdicts != want || !strings.Contains(strings.Join(s.Reasons, "\n"), "2 count as stale") {
		t.Fatalf("status %s exit %d stale %d %+v %v", s.Verdict, s.ExitCode, s.StaleCount, s.StaleVerdicts, s.Reasons)
	}
	for pid, affected := range map[int]bool{101: true, 102: true, 103: false, 104: false} {
		sc, err := BuildStatus(st, config.Default(), live, pid)
		if err != nil {
			t.Fatal(err)
		}
		if sc.Caller.PossiblyAffected != affected {
			t.Errorf("pid %d affected = %v: %s", pid, sc.Caller.PossiblyAffected, sc.Caller.Explanation)
		}
	}
}

// TestNoWatcherAndAliveDoNotMakeExitOne: with only alive and no-watcher
// processes before the restart, status is not possibly_stale (the fixture's
// memory alert keeps it at "alert").
func TestNoWatcherAndAliveDoNotMakeExitOne(t *testing.T) {
	st, live := evidenceFixture(t)
	var kept []procs.Process
	for _, p := range live.Procs {
		if p.PID != 101 && p.PID != 102 {
			kept = append(kept, p)
		}
	}
	live.Procs = kept
	s, err := BuildStatus(st, config.Default(), live, 0)
	if err != nil {
		t.Fatal(err)
	}
	if s.Verdict != "alert" || s.StaleCount != 0 || s.PossiblyStaleCount != 2 {
		t.Fatalf("status %s stale %d possibly %d reasons %v", s.Verdict, s.StaleCount, s.PossiblyStaleCount, s.Reasons)
	}
}
