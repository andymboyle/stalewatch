package report

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/procs"
	"github.com/andymboyle/stalewatch/internal/store"
)

// fakeClassify returns a Live.Classify that answers from a pid -> expectation map
// (family "test"), so report tests never inspect real processes.
func fakeClassify(byPID map[int]classify.Expectation) func(int, string) classify.Verdict {
	return func(pid int, name string) classify.Verdict {
		e, ok := byPID[pid]
		if !ok {
			e = classify.Unknown
		}
		return classify.Verdict{Family: "test", Expectation: e, Signal: "fake signal for " + name, Evidence: "fake evidence"}
	}
}

// TestStatusVerdictFollowsExpectation: the one stale process (pid 101) drives the
// verdict only when its runtime is expected deaf (verdict expected deaf); an
// unknown or surviving runtime does not count as stale. The fixture's memory
// alert stays active, so those leave the verdict at "alert".
func TestStatusVerdictFollowsExpectation(t *testing.T) {
	cases := []struct {
		expect                  classify.Expectation
		verdict                 string
		deaf, unknown, survives int
		callerAffected          bool
	}{
		{classify.Deaf, "possibly_stale", 1, 0, 0, true},
		{classify.Unknown, "alert", 0, 1, 0, false},
		{classify.Survives, "alert", 0, 0, 1, false},
	}
	for _, c := range cases {
		t.Run(string(c.expect), func(t *testing.T) {
			st, live := fixture(t)
			live.Classify = fakeClassify(map[int]classify.Expectation{101: c.expect})
			s, err := BuildStatus(st, config.Default(), live, 0)
			if err != nil {
				t.Fatal(err)
			}
			if s.Verdict != c.verdict || s.PossiblyStaleCount != 1 || s.StaleDeafCount != c.deaf || s.StaleUnknownCount != c.unknown || s.StaleSurvivesCount != c.survives {
				t.Fatalf("status = verdict %s, stale %d, deaf %d, unknown %d, survives %d", s.Verdict, s.PossiblyStaleCount, s.StaleDeafCount, s.StaleUnknownCount, s.StaleSurvivesCount)
			}
			// pid 100 is the shell whose tracked child is pid 101.
			sc, err := BuildStatus(st, config.Default(), live, 100)
			if err != nil {
				t.Fatal(err)
			}
			if sc.Caller.PossiblyAffected != c.callerAffected {
				t.Fatalf("caller affected = %v (%s)", sc.Caller.PossiblyAffected, sc.Caller.Explanation)
			}
		})
	}
}

// TestStaleOrdersDeafFirst adds two more stale processes and checks the order
// (deaf, unknown, survives), the counts, the new JSON fields and the text.
func TestStaleOrdersDeafFirst(t *testing.T) {
	st, live := fixture(t)
	T := live.Instance.StartedAt
	extra := []store.Process{
		{PID: 500, StartedAt: T.Add(-3 * time.Hour).Unix(), PPID: 1, Name: "air", Cmdline: "air", Worktree: "/w/go", TTY: "ttys004", Reason: "name"},
		{PID: 501, StartedAt: T.Add(-2 * time.Hour).Unix(), PPID: 1, Name: "Code Helper", Cmdline: "Code Helper", Worktree: "", TTY: "??", Reason: "name"},
	}
	if err := st.SaveProcessScan(extra, nil, live.Now.Unix()); err != nil {
		t.Fatal(err)
	}
	live.Procs = append(live.Procs,
		procs.Process{PID: 500, PPID: 1, StartedAt: T.Add(-3 * time.Hour), TTY: "ttys004", Name: "air"},
		procs.Process{PID: 501, PPID: 1, StartedAt: T.Add(-2 * time.Hour), TTY: "??", Name: "Code Helper"})
	live.Classify = fakeClassify(map[int]classify.Expectation{101: classify.Deaf, 500: classify.Survives, 501: classify.Unknown})

	r, err := BuildStale(st, live)
	if err != nil {
		t.Fatal(err)
	}
	var order []int
	for _, g := range r.Groups {
		for _, p := range g.Processes {
			order = append(order, p.PID)
		}
	}
	if len(order) != 3 || order[0] != 101 || order[1] != 501 || order[2] != 500 {
		t.Fatalf("order = %v", order)
	}
	if r.Count != 3 || r.DeafCount != 1 || r.UnknownCount != 1 || r.SurvivesCount != 1 {
		t.Fatalf("counts = %+v", r)
	}

	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"expected_deaf_count":1`, `"expected_unknown_count":1`, `"expected_survives_count":1`, `"count":3`,
		`"expectation":"deaf"`, `"runtime":"test"`, `"expectation_basis":"fake signal for node; fake evidence"`, `"expected_affected":true`, `"possibly_stale":true`} {
		if !strings.Contains(string(data), key) {
			t.Errorf("json lacks %s: %s", key, data)
		}
	}

	var buf bytes.Buffer
	RenderStale(&buf, r, false)
	out := buf.String()
	for _, want := range []string{"3 tracked processes started before it, 1 count as stale: 0 confirmed deaf, 1 expected deaf, 0 alive, 0 no watcher, 1 unknown, 1 expected fine", "runtime: fake signal for air", "evidence by runtime:"} {
		if !strings.Contains(out, want) {
			t.Errorf("text lacks %q:\n%s", want, out)
		}
	}
}

// TestLiveTrackedWithoutClassifierUsesName: nil Live.Classify classifies by
// process name only (node -> deaf), never touching a real process.
func TestLiveTrackedWithoutClassifierUsesName(t *testing.T) {
	st, live := fixture(t)
	tracked, err := LiveTracked(st, live)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range tracked {
		if p.PID == 101 && (p.Runtime != "node" || p.Expectation != "deaf" || !p.ExpectedAffected) {
			t.Fatalf("pid 101 = %+v", p)
		}
		if p.PID == 400 && (p.Expectation != "unknown" || p.ExpectedAffected) {
			t.Fatalf("re-registered Finder must not be affected: %+v", p)
		}
	}
}
