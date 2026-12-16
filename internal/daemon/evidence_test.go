package daemon

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/evidence"
	"github.com/andymboyle/stalewatch/internal/store"
)

// fakeEvidence drives evidenceStep without touching real processes: threads
// per pid (mutable between polls), sample reports per pid, and a record of
// which pids were sampled.
type fakeEvidence struct {
	mu      sync.Mutex
	threads map[int][]evidence.Thread
	reports map[int]string
	sampled []int
}

func (f *fakeEvidence) state() *evidenceState {
	es := newEvidenceState()
	es.listThreads = func(pid int) ([]evidence.Thread, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		return append([]evidence.Thread(nil), f.threads[pid]...), nil
	}
	es.runSample = func(pid int) evidence.SampleRun {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.sampled = append(f.sampled, pid)
		return evidence.SampleRun{Output: f.reports[pid], Wall: time.Second, CPU: 100 * time.Millisecond}
	}
	es.classify = func(pid int, name string) classify.Verdict {
		switch name {
		case "node", "bun":
			return classify.Verdict{Expectation: classify.Deaf}
		case "air":
			return classify.Verdict{Expectation: classify.Survives}
		}
		return classify.Verdict{Expectation: classify.Unknown}
	}
	return es
}

func (f *fakeEvidence) setCPU(pid int, tid uint64, ns uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.threads[pid] {
		if f.threads[pid][i].ID == tid {
			f.threads[pid][i].CPUNs = ns
		}
	}
}

func (f *fakeEvidence) sampledPIDs() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.sampled...)
}

// waitBatch blocks until the in-flight sample batch has been handed back.
func waitBatch(t *testing.T, es *evidenceState) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for len(es.results) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("sample batch never finished")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func fixtureReport(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("..", "evidence", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestEvidenceStep walks one fseventsd restart: CPU baseline, Bun's watcher
// found by name with no sample, a node process sampled exactly once in the
// background, its thread's CPU rise recorded, and a second restart resetting
// the baseline. Processes started after the restart or on other runtimes are
// never looked at.
func TestEvidenceStep(t *testing.T) {
	st, err := store.OpenWriter(filepath.Join(t.TempDir(), "stalewatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	cfg := config.Default()
	const nodeTID = 181822459 // the uv__cf_loop_runner thread in the fixture
	f := &fakeEvidence{
		threads: map[int][]evidence.Thread{
			10: {{ID: 100, Name: "MainThread", CPUNs: 5}, {ID: 115, Name: evidence.BunWatcherThreadName, CPUNs: 40}},
			20: {{ID: 181822240, Name: "MainThread", CPUNs: 5}, {ID: nodeTID, CPUNs: 1000}},
		},
		reports: map[int]string{20: fixtureReport(t, "sample_node_watcher.txt")},
	}
	es := f.state()
	inst := store.Instance{PID: 4242, StartedAt: 1000}
	tracked := []store.Process{
		{PID: 10, StartedAt: 500, Name: "bun"},
		{PID: 20, StartedAt: 600, Name: "node"},
		{PID: 30, StartedAt: 700, Name: "air"},   // survives: ignored
		{PID: 40, StartedAt: 1500, Name: "node"}, // started after the first restart: ignored until the second
	}
	poll := func(at int64) { evidenceStep(st, cfg, logger, es, inst, tracked, time.Unix(at, 0)) }
	get := func(pid int, started int64) *store.ProcessEvidence {
		t.Helper()
		e, err := st.ProcessEvidenceFor(pid, started)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}

	poll(2000)
	bun := get(10, 500)
	if bun == nil || !bun.HasWatcher || bun.Method != evidence.MethodLibproc || bun.WatcherTIDs != "115" || bun.CPUBaseline[115] != 40 || bun.CPUInstanceStartedAt != 1000 {
		t.Fatalf("bun row %+v", bun)
	}
	if node := get(20, 600); node == nil || node.CheckedAt != 0 || node.CPUBaseline[nodeTID] != 1000 {
		t.Fatalf("node row before its sample %+v", node)
	}
	if get(30, 700) != nil || get(40, 1500) != nil {
		t.Fatal("survives and post-restart processes must not get rows")
	}
	waitBatch(t, es)

	poll(2030)
	node := get(20, 600)
	if !node.HasWatcher || node.Method != evidence.MethodSample || node.WatcherTIDs == "" || node.SampledAt == 0 || node.CPURoseAt != 0 {
		t.Fatalf("node row after sample %+v", node)
	}
	f.setCPU(20, nodeTID, 1500)
	poll(2060)
	if node := get(20, 600); node.CPURoseAt != 2060 {
		t.Fatalf("node CPU rise not recorded: %+v", node)
	}
	if bun := get(10, 500); bun.CPURoseAt != 0 {
		t.Fatalf("bun thread did not run: %+v", bun)
	}
	poll(2090)
	if got := f.sampledPIDs(); len(got) != 1 || got[0] != 20 {
		t.Fatalf("sampled %v, want only pid 20 once", got)
	}

	// Another restart: new baseline, the old rise no longer counts.
	inst = store.Instance{PID: 5000, StartedAt: 3000}
	poll(3010)
	if node := get(20, 600); node.CPUInstanceStartedAt != 3000 || node.CPURoseAt != 0 || node.CPUBaseline[nodeTID] != 1500 || !node.HasWatcher {
		t.Fatalf("node row after second restart %+v", node)
	}
	// pid 40 predates the new instance, so it is checked now; pid 20 is not
	// sampled again.
	waitBatch(t, es)
	if got := f.sampledPIDs(); len(got) != 2 || got[1] != 40 {
		t.Fatalf("after the second restart sampled %v, want [20 40]", got)
	}
}

// TestEvidenceResampleOnPersistentNewThread: a process sampled with no watcher
// is sampled again only after a newer thread has lived 10 minutes and the last
// sample is an hour old.
func TestEvidenceResampleOnPersistentNewThread(t *testing.T) {
	st, err := store.OpenWriter(filepath.Join(t.TempDir(), "stalewatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	cfg := config.Default()
	f := &fakeEvidence{
		threads: map[int][]evidence.Thread{50: {{ID: 181822220, Name: "MainThread"}, {ID: 181822236}}},
		reports: map[int]string{50: fixtureReport(t, "sample_node_no_watcher.txt")},
	}
	es := f.state()
	inst := store.Instance{PID: 4242, StartedAt: 1000}
	tracked := []store.Process{{PID: 50, StartedAt: 500, Name: "node"}}
	poll := func(at int64) { evidenceStep(st, cfg, logger, es, inst, tracked, time.Unix(at, 0)) }

	poll(2000)
	waitBatch(t, es)
	poll(2030)
	row, _ := st.ProcessEvidenceFor(50, 500)
	if row == nil || row.CheckedAt == 0 || row.HasWatcher {
		t.Fatalf("row %+v", row)
	}
	// A short-lived thread newer than the sample comes and goes: no re-sample.
	f.mu.Lock()
	f.threads[50] = append(f.threads[50], evidence.Thread{ID: 181900000})
	f.mu.Unlock()
	poll(5000)
	f.mu.Lock()
	f.threads[50] = f.threads[50][:2]
	f.threads[50] = append(f.threads[50], evidence.Thread{ID: 181900001})
	f.mu.Unlock()
	poll(5300)
	poll(5600) // 181900001 has lived 300 s
	if es.inFlight || len(f.sampledPIDs()) != 1 {
		t.Fatalf("re-sampled too early: %v", f.sampledPIDs())
	}
	poll(5960) // 660 s: persistent, and the last sample is over an hour old
	if !es.inFlight {
		t.Fatal("persistent new thread should trigger a re-sample")
	}
	waitBatch(t, es)
	if got := f.sampledPIDs(); len(got) != 2 {
		t.Fatalf("sampled %v", got)
	}
}
