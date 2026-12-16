package session

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/evidence"
	"github.com/andymboyle/stalewatch/internal/probe"
	"github.com/andymboyle/stalewatch/internal/store"
)

var t0 = time.Unix(1_800_000_000, 0)

func TestFindSession(t *testing.T) {
	table := ProcTable{
		1:   {PID: 1, PPID: 0, Name: "launchd"},
		10:  {PID: 10, PPID: 1, Name: "login"},
		20:  {PID: 20, PPID: 10, Name: "zsh"},
		30:  {PID: 30, PPID: 20, Name: "claude.exe", StartedAt: t0},
		40:  {PID: 40, PPID: 30, Name: "zsh"},
		50:  {PID: 50, PPID: 40, Name: "bun"},
		60:  {PID: 60, PPID: 20, Name: "claude", StartedAt: t0},
		70:  {PID: 70, PPID: 20, Name: "node"},
		80:  {PID: 80, PPID: 999, Name: "sh"}, // parent missing from the table
		300: {PID: 300, PPID: 30, Name: "claude.exe"},
	}
	cases := []struct {
		name  string
		start int
		want  int
		found bool
	}{
		{"hook shell under native claude", 40, 30, true},
		{"deeper descendant", 50, 30, true},
		{"argv0-style name", 60, 60, true},
		{"no claude ancestor", 70, 0, false},
		{"broken chain", 80, 0, false},
		{"nearest wins over outer session", 300, 300, true},
		{"unknown start pid", 12345, 0, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, ok := FindSession(table, c.start)
			if ok != c.found || p.PID != c.want {
				t.Fatalf("FindSession(%d) = %d,%v want %d,%v", c.start, p.PID, ok, c.want, c.found)
			}
		})
	}
}

func TestFindSessionCycleTerminates(t *testing.T) {
	table := ProcTable{5: {PID: 5, PPID: 6, Name: "a"}, 6: {PID: 6, PPID: 5, Name: "b"}}
	if _, ok := FindSession(table, 5); ok {
		t.Fatal("cycle should not find a session")
	}
}

func TestEvaluate(t *testing.T) {
	cfg := config.Default()
	fsev := Proc{PID: 400, StartedAt: t0}
	base := func() Inputs {
		return Inputs{
			Now: t0.Add(time.Hour), Cfg: cfg, Fseventsd: fsev,
			Session: Proc{PID: 30, StartedAt: t0.Add(time.Minute)}, SessionFound: true,
			SessionRuntime: classify.Verdict{Family: classify.FamilyBun, Expectation: classify.Deaf},
			FootprintBytes: 5 << 20, StringTableCount: 1000, LastPollAt: t0.Add(time.Hour).Unix() - 20,
		}
	}
	cases := []struct {
		name       string
		mod        func(*Inputs)
		stale      bool
		down       bool
		alertKinds []string
	}{
		{"all fine", func(*Inputs) {}, false, false, nil},
		{"session started before fseventsd", func(in *Inputs) { in.Session.StartedAt = t0.Add(-time.Second) }, true, false, nil},
		{"same second is not stale", func(in *Inputs) { in.Session.StartedAt = t0.Add(500 * time.Millisecond) }, false, false, nil},
		{"no session found never stale", func(in *Inputs) { in.SessionFound = false; in.Session = Proc{} }, false, false, nil},
		{"memory over threshold", func(in *Inputs) { in.FootprintBytes = cfg.MemoryAlertBytes + 1 }, false, false, []string{AlertMemory}},
		{"memory at threshold is fine", func(in *Inputs) { in.FootprintBytes = cfg.MemoryAlertBytes }, false, false, nil},
		{"string table over threshold", func(in *Inputs) { in.StringTableCount = cfg.StringTableAlertCount + 1 }, false, false, []string{AlertStringTable}},
		{"table too large", func(in *Inputs) { in.TableTooLargeCount = 2 }, false, false, []string{AlertTableTooLarge}},
		{"probe failures at threshold", func(in *Inputs) { in.ConsecutiveProbeFailures = cfg.ProbeFailureAlertCount }, false, false, []string{AlertProbeFailures}},
		{"probe failures below threshold", func(in *Inputs) { in.ConsecutiveProbeFailures = cfg.ProbeFailureAlertCount - 1 }, false, false, nil},
		{"daemon down hides alerts but keeps stale", func(in *Inputs) {
			in.LastPollAt = in.Now.Unix() - int64(cfg.DaemonStaleAfterSeconds) - 1
			in.FootprintBytes = cfg.MemoryAlertBytes + 1
			in.Session.StartedAt = t0.Add(-time.Hour)
		}, true, true, nil},
		{"never polled is down", func(in *Inputs) { in.LastPollAt = 0 }, false, true, nil},
		{"before restart but runtime survives is not stale", func(in *Inputs) {
			in.Session.StartedAt = t0.Add(-time.Hour)
			in.SessionRuntime = classify.Verdict{Family: classify.FamilyGo, Expectation: classify.Survives}
		}, false, false, nil},
		{"before restart with unknown runtime is not stale", func(in *Inputs) {
			in.Session.StartedAt = t0.Add(-time.Hour)
			in.SessionRuntime = classify.Verdict{Family: classify.FamilyOther, Expectation: classify.Unknown}
		}, false, false, nil},
		{"before restart with no watcher thread is not stale", func(in *Inputs) {
			in.Session.StartedAt = t0.Add(-time.Hour)
			in.SessionEvidence = &store.ProcessEvidence{CheckedAt: t0.Unix(), Method: "sample", HasWatcher: false}
		}, false, false, nil},
		{"before restart with watcher CPU after the restart is not stale", func(in *Inputs) {
			in.Session.StartedAt = t0.Add(-time.Hour)
			in.SessionEvidence = &store.ProcessEvidence{CheckedAt: t0.Unix(), Method: "libproc", HasWatcher: true,
				CPUInstanceStartedAt: t0.Unix(), CPURoseAt: t0.Unix() + 60}
		}, false, false, nil},
		{"CPU rise under an earlier fseventsd does not count", func(in *Inputs) {
			in.Session.StartedAt = t0.Add(-time.Hour)
			in.SessionEvidence = &store.ProcessEvidence{CheckedAt: t0.Unix(), Method: "libproc", HasWatcher: true,
				CPUInstanceStartedAt: t0.Unix() - 600, CPURoseAt: t0.Unix() - 60}
		}, true, false, nil},
		{"before restart, watcher thread, absent from a complete dump is stale", func(in *Inputs) {
			in.Session.StartedAt = t0.Add(-time.Hour)
			in.SessionEvidence = &store.ProcessEvidence{CheckedAt: t0.Unix(), Method: "libproc", HasWatcher: true}
			in.SessionDump, in.SessionDumpAtMs = evidence.DumpAbsent, t0.Add(time.Minute).UnixMilli()
		}, true, false, nil},
		{"listed in a current dump is not stale", func(in *Inputs) {
			in.Session.StartedAt = t0.Add(-time.Hour)
			in.SessionDump, in.SessionDumpAtMs = evidence.DumpPresent, t0.Add(time.Minute).UnixMilli()
		}, false, false, nil},
		{"stale plus two alerts", func(in *Inputs) {
			in.Session.StartedAt = t0.Add(-time.Hour)
			in.FootprintBytes = cfg.MemoryAlertBytes * 2
			in.TableTooLargeCount = 1
		}, true, false, []string{AlertMemory, AlertTableTooLarge}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := base()
			c.mod(&in)
			f := Evaluate(in)
			if f.Stale != c.stale || f.DaemonDown != c.down {
				t.Fatalf("stale=%v down=%v, want %v %v", f.Stale, f.DaemonDown, c.stale, c.down)
			}
			var kinds []string
			for _, a := range f.Alerts {
				kinds = append(kinds, a.Kind)
			}
			if len(kinds) != len(c.alertKinds) {
				t.Fatalf("alerts %v, want %v", kinds, c.alertKinds)
			}
			for i := range kinds {
				if kinds[i] != c.alertKinds[i] {
					t.Fatalf("alerts %v, want %v", kinds, c.alertKinds)
				}
			}
			if f.InstanceKey != "400@1800000000" {
				t.Errorf("instance key %q", f.InstanceKey)
			}
		})
	}
}

func TestLocate(t *testing.T) {
	table := ProcTable{
		7:  {PID: 7, PPID: 1, Name: "fseventsd", StartedAt: t0},
		30: {PID: 30, PPID: 1, Name: "claude.exe"},
		40: {PID: 40, PPID: 30, Name: "zsh"},
		41: {PID: 41, PPID: 1, Name: "zsh"},
	}
	if f, s, ok, err := Locate(table, 40, 0); err != nil || !ok || f.PID != 7 || s.PID != 30 {
		t.Fatalf("walk: %v %v %v %v", f, s, ok, err)
	}
	if _, s, ok, err := Locate(table, 41, 30); err != nil || !ok || s.PID != 30 {
		t.Fatalf("override: %v %v %v", s, ok, err)
	}
	if _, _, _, err := Locate(table, 40, 999); err == nil {
		t.Fatal("override with a dead pid should fail")
	}
	if _, _, _, err := Locate(ProcTable{40: table[40]}, 40, 0); err == nil {
		t.Fatal("missing fseventsd should fail")
	}
}

// TestGather checks that only the live instance's rows count: the previous
// instance's memory, string table and warnings must not leak into the new one.
func TestGather(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stalewatch.db")
	w, err := store.OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	cfg := config.Default()
	oldStart, newStart := t0.Unix(), t0.Unix()+3600
	old, _, _ := w.RecordInstance(400, oldStart, oldStart)
	cur, _, _ := w.RecordInstance(401, newStart, newStart)
	must(t, w.MarkRestartSource(401, newStart, store.SourceManual, "stalewatch restart"))
	must(t, w.InsertMemorySample(store.MemorySample{SampledAt: oldStart + 10, InstanceID: old.ID, FootprintBytes: 3 << 30}))
	must(t, w.InsertMemorySample(store.MemorySample{SampledAt: newStart + 10, InstanceID: cur.ID, FootprintBytes: 7 << 20}))
	_, err = w.InsertGlobalState(store.GlobalState{LoggedAtMs: oldStart*1000 + 5, DaemonPID: 400, StringTableCount: 9_000_000})
	must(t, err)
	_, err = w.InsertTableTooLarge(store.TableTooLarge{LoggedAtMs: oldStart*1000 + 5, DaemonPID: 400, Message: "x"})
	must(t, err)
	must(t, w.InsertProbe(store.ProbeRow{ProbedAt: newStart + 20, Kind: probe.KindFresh, OK: false}))
	must(t, w.InsertProbe(store.ProbeRow{ProbedAt: newStart + 30, Kind: probe.KindFresh, OK: false}))
	must(t, w.SetMeta(store.MetaLastPollAt, "1800003650"))

	r, err := store.OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	in, err := Gather(r, cfg, time.Unix(newStart+60, 0), Proc{PID: 401, StartedAt: time.Unix(newStart, 0)}, Proc{PID: 30, StartedAt: t0}, true)
	if err != nil {
		t.Fatal(err)
	}
	if !in.InstanceRecorded || in.RestartSource != store.SourceManual || in.FootprintBytes != 7<<20 {
		t.Errorf("instance: %+v", in)
	}
	if in.StringTableCount != -1 || in.TableTooLargeCount != 0 {
		t.Errorf("old instance leaked: strtab=%d toolarge=%d", in.StringTableCount, in.TableTooLargeCount)
	}
	if in.ConsecutiveProbeFailures != 2 || in.LastPollAt != 1800003650 {
		t.Errorf("probes=%d lastPoll=%d", in.ConsecutiveProbeFailures, in.LastPollAt)
	}

	// An instance the daemon has not recorded yet has no memory sample.
	in, err = Gather(r, cfg, time.Unix(newStart+60, 0), Proc{PID: 402, StartedAt: time.Unix(newStart+50, 0)}, Proc{}, false)
	if err != nil || in.InstanceRecorded || in.FootprintBytes != -1 {
		t.Errorf("unrecorded instance: %+v %v", in, err)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
