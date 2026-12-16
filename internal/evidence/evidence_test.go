package evidence

import (
	"os"
	"strings"
	"testing"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/store"
)

// TestDecide is the verdict table: each row is fake evidence and the verdict
// it must produce, plus whether that verdict counts as stale.
func TestDecide(t *testing.T) {
	has := &WatcherCheck{HasWatcher: true, Kind: "Bun CFThreadLoop thread", Method: MethodLibproc, CheckedAt: 100}
	none := &WatcherCheck{HasWatcher: false, Method: MethodSample, CheckedAt: 100}
	cases := []struct {
		name  string
		f     Facts
		want  Verdict
		stale bool
	}{
		{"started after restart", Facts{Expectation: classify.Deaf, StartedBeforeRestart: false}, AfterRestart, false},
		{"deaf runtime, no evidence", Facts{Expectation: classify.Deaf, StartedBeforeRestart: true}, ExpectedDeaf, true},
		{"deaf runtime, watcher thread only", Facts{Expectation: classify.Deaf, StartedBeforeRestart: true, Watcher: has}, ExpectedDeaf, true},
		{"no watcher thread", Facts{Expectation: classify.Deaf, StartedBeforeRestart: true, Watcher: none}, NoWatcher, false},
		{"no watcher thread beats absent from dump", Facts{Expectation: classify.Deaf, StartedBeforeRestart: true, Watcher: none, Dump: DumpAbsent, DumpAtMs: 200_000}, NoWatcher, false},
		{"watcher thread and absent from complete dump", Facts{Expectation: classify.Deaf, StartedBeforeRestart: true, Watcher: has, Dump: DumpAbsent, DumpAtMs: 200_000}, ConfirmedDeaf, true},
		{"absent from dump but never checked", Facts{Expectation: classify.Deaf, StartedBeforeRestart: true, Dump: DumpAbsent, DumpAtMs: 200_000}, ExpectedDeaf, true},
		{"CPU rose after restart", Facts{Expectation: classify.Deaf, StartedBeforeRestart: true, Watcher: has, CPURoseAt: 300}, Alive, false},
		{"CPU rose beats absent from dump", Facts{Expectation: classify.Deaf, StartedBeforeRestart: true, Watcher: has, CPURoseAt: 300, Dump: DumpAbsent, DumpAtMs: 200_000}, Alive, false},
		{"listed in a current dump", Facts{Expectation: classify.Deaf, StartedBeforeRestart: true, Watcher: has, Dump: DumpPresent, DumpAtMs: 200_000}, Alive, false},
		{"listed in a current dump, unknown runtime", Facts{Expectation: classify.Unknown, StartedBeforeRestart: true, Dump: DumpPresent, DumpAtMs: 200_000}, Alive, false},
		{"unknown runtime", Facts{Expectation: classify.Unknown, StartedBeforeRestart: true, Watcher: has}, Unknown, false},
		{"unclassified runtime", Facts{StartedBeforeRestart: true}, Unknown, false},
		{"surviving runtime", Facts{Expectation: classify.Survives, StartedBeforeRestart: true}, Survives, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := Decide(c.f)
			if r.Verdict != c.want {
				t.Fatalf("verdict %s (%s), want %s", r.Verdict, r.Evidence, c.want)
			}
			if r.Verdict.Stale() != c.stale {
				t.Fatalf("%s stale = %v, want %v", r.Verdict, r.Verdict.Stale(), c.stale)
			}
			if r.Evidence == "" {
				t.Fatal("empty evidence text")
			}
		})
	}
	// The wording names what the verdict rests on.
	if r := Decide(Facts{Expectation: classify.Deaf, StartedBeforeRestart: true, Watcher: has, Dump: DumpAbsent, DumpAtMs: 200_000}); !strings.Contains(r.Evidence, "complete client dump") {
		t.Errorf("confirmed deaf evidence: %q", r.Evidence)
	}
	if r := Decide(Facts{Expectation: classify.Deaf, StartedBeforeRestart: true, Watcher: none}); !strings.Contains(r.Evidence, "could start watching later") {
		t.Errorf("no watcher evidence must say it can change: %q", r.Evidence)
	}
}

// TestOnlyDeafVerdictsAreStale pins the one staleness rule.
func TestOnlyDeafVerdictsAreStale(t *testing.T) {
	for _, v := range Order {
		want := v == ConfirmedDeaf || v == ExpectedDeaf
		if v.Stale() != want {
			t.Errorf("%s.Stale() = %v", v, v.Stale())
		}
		if v.Label() == "" {
			t.Errorf("%s has no label", v)
		}
	}
}

func TestFromThreadNames(t *testing.T) {
	threads := []Thread{{ID: 10, Name: "MainThread"}, {ID: 12, Name: "Bun Pool 0"}, {ID: 15, Name: BunWatcherThreadName}, {ID: 20}}
	d := FromThreadNames(threads)
	if !d.HasWatcher || len(d.TIDs) != 1 || d.TIDs[0] != 15 || d.MaxTID != 20 || d.Method != MethodLibproc {
		t.Fatalf("detection %+v", d)
	}
	// libuv's thread is unnamed: names alone cannot find it.
	if d := FromThreadNames([]Thread{{ID: 1, Name: "MainThread"}, {ID: 2}, {ID: 3, Name: "libuv-worker"}}); d.HasWatcher {
		t.Fatalf("unnamed threads must not count: %+v", d)
	}
}

func TestRose(t *testing.T) {
	baseline := map[uint64]uint64{15: 1000, 16: 50}
	if Rose([]uint64{15}, baseline, []Thread{{ID: 15, CPUNs: 1000}, {ID: 16, CPUNs: 900}}) {
		t.Fatal("a non-watcher thread's CPU must not count")
	}
	if !Rose([]uint64{15}, baseline, []Thread{{ID: 15, CPUNs: 1001}}) {
		t.Fatal("watcher thread above baseline must count")
	}
	if Rose([]uint64{17}, baseline, []Thread{{ID: 17, CPUNs: 5000}}) {
		t.Fatal("a thread missing from the baseline is not comparable")
	}
	if Rose([]uint64{15}, baseline, nil) {
		t.Fatal("an exited thread must not count")
	}
}

func TestTIDsRoundTrip(t *testing.T) {
	if got := JoinTIDs([]uint64{181822459, 7}); got != "181822459,7" {
		t.Fatalf("join %q", got)
	}
	got := SplitTIDs("181822459,7")
	if len(got) != 2 || got[0] != 181822459 || got[1] != 7 {
		t.Fatalf("split %v", got)
	}
	if got := SplitTIDs(""); len(got) != 0 {
		t.Fatalf("split empty %v", got)
	}
}

// TestParseSampleFixtures parses trimmed real sample reports (macOS 14.6).
func TestParseSampleFixtures(t *testing.T) {
	cases := []struct {
		file    string
		threads int
		watcher bool
		tid     uint64
		kind    string
	}{
		// node with fs.watch in use: libuv's unnamed uv__cf_loop_runner thread.
		{"sample_node_watcher.txt", 13, true, 181822459, "libuv FSEvents thread (uv__cf_loop_runner)"},
		// node that never watched: no secondary run loop at all.
		{"sample_node_no_watcher.txt", 11, false, 0, ""},
		// Bun single-file executable: the CFThreadLoop thread.
		{"sample_bun_watcher.txt", 4, true, 193432270, "Bun CFThreadLoop thread"},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			data, err := os.ReadFile("testdata/" + c.file)
			if err != nil {
				t.Fatal(err)
			}
			threads := ParseSample(string(data))
			if len(threads) != c.threads {
				t.Fatalf("threads = %d, want %d", len(threads), c.threads)
			}
			if !threads[0].Main {
				t.Fatalf("first thread should be the main thread: %+v", threads[0])
			}
			d := FromSample(threads)
			if d.HasWatcher != c.watcher || d.Method != MethodSample {
				t.Fatalf("detection %+v", d)
			}
			if c.watcher && (len(d.TIDs) != 1 || d.TIDs[0] != c.tid || d.Kind != c.kind) {
				t.Fatalf("detection %+v, want tid %d kind %q", d, c.tid, c.kind)
			}
			if d.MaxTID == 0 {
				t.Fatal("MaxTID not set")
			}
		})
	}
}

func TestParseSampleNames(t *testing.T) {
	report := "header\nCall graph:\n" +
		"    10 Thread_1   DispatchQueue_1: com.apple.main-thread  (serial)\n" +
		"    + 10 CFRunLoopRunSpecific  (in CoreFoundation) + 1\n" +
		"    10 Thread_2: V8Worker\n" +
		"    + 10 semaphore_wait_trap\n" +
		"    10 Thread_3: python-observer\n" +
		"    + 10 watchdog_read_events  (in _watchdog_fsevents.so) + 4\n" +
		"    +   ! 10 CFRunLoopRun  (in CoreFoundation) + 64\n" +
		"    10 Thread_4\n" +
		"      10 start_wqthread\n" +
		"\nTotal number in stack\n    10 Thread_9: after the graph\n"
	threads := ParseSample(report)
	if len(threads) != 4 {
		t.Fatalf("threads %+v", threads)
	}
	if !threads[0].Main || !threads[0].RunLoop || threads[1].Name != "V8Worker" || threads[2].Name != "python-observer" {
		t.Fatalf("threads %+v", threads)
	}
	// The main thread's run loop survives restarts, so only thread 3 counts.
	d := FromSample(threads)
	if !d.HasWatcher || len(d.TIDs) != 1 || d.TIDs[0] != 3 || d.Kind != "Python watchdog FSEvents thread" || d.MaxTID != 4 {
		t.Fatalf("detection %+v", d)
	}
	if got := ParseSample("no call graph here"); len(got) != 0 {
		t.Fatalf("garbage parsed to %+v", got)
	}
}

func TestDumpFacts(t *testing.T) {
	present := map[int]int64{10: 5_000_000, 11: 1_000}
	complete := &store.ClientDump{LoggedAtMs: 6_000_000}
	completePIDs := map[int]bool{10: true}
	if p, at := DumpFacts(present, complete, completePIDs, 10, 4_000); p != DumpPresent || at != 5_000_000 {
		t.Fatalf("pid 10: %v %d", p, at)
	}
	// Listed, but in a dump logged before the process started: pid reuse, no evidence.
	if p, _ := DumpFacts(present, nil, nil, 11, 4_000); p != DumpNone {
		t.Fatalf("pid 11 reused: %v", p)
	}
	if p, at := DumpFacts(present, complete, completePIDs, 12, 4_000); p != DumpAbsent || at != 6_000_000 {
		t.Fatalf("pid 12 absent: %v %d", p, at)
	}
	// Started after the complete dump: absence says nothing.
	if p, _ := DumpFacts(present, complete, completePIDs, 12, 7_000); p != DumpNone {
		t.Fatalf("pid 12 started after dump: %v", p)
	}
	if p, _ := DumpFacts(present, nil, nil, 12, 4_000); p != DumpNone {
		t.Fatalf("no complete dump: %v", p)
	}
}

func TestWatcherFromRow(t *testing.T) {
	if w, r := WatcherFromRow(nil, 100); w != nil || r != 0 {
		t.Fatal("nil row")
	}
	row := &store.ProcessEvidence{CheckedAt: 50, HasWatcher: true, Method: MethodSample, WatcherKind: "k", CPUInstanceStartedAt: 100, CPURoseAt: 120}
	w, r := WatcherFromRow(row, 100)
	if w == nil || !w.HasWatcher || w.Kind != "k" || r != 120 {
		t.Fatalf("row: %+v %d", w, r)
	}
	if _, r := WatcherFromRow(row, 200); r != 0 {
		t.Fatal("rise under an earlier instance must not count")
	}
	if w, _ := WatcherFromRow(&store.ProcessEvidence{CPUInstanceStartedAt: 100}, 100); w != nil {
		t.Fatal("unchecked row must give no watcher check")
	}
}

// TestListThreadsSelf reads this test process's own threads through libproc.
func TestListThreadsSelf(t *testing.T) {
	threads, err := ListThreads(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	var cpu uint64
	for _, th := range threads {
		cpu += th.CPUNs
		if th.ID == 0 {
			t.Fatalf("thread without id: %+v", th)
		}
	}
	if len(threads) == 0 || cpu == 0 {
		t.Fatalf("threads %+v", threads)
	}
	if _, err := ListThreads(-1); err == nil {
		t.Fatal("pid -1 must fail")
	}
}
