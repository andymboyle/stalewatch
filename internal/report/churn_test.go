package report

import (
	"bytes"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/store"
)

// churnFixture adds two churn intervals and one gap to the shared fixture:
//
//	interval A (now-50m): /w/app worktree, node_modules +900 (one new worktree via
//	                      .git +1), plain files +50; /w/scratch dir, +40
//	interval B (now-20m, overflowed): /w/app node_modules +100; /w/other worktree,
//	                      node_modules +10
//	an interval from 3h ago (outside a 1h window)
func churnFixture(t *testing.T) (*store.Store, Live) {
	st, live := fixture(t)
	now := live.Now
	add := func(start time.Time, overflowed bool, rows []store.ChurnRow) {
		t.Helper()
		iv := store.ChurnInterval{StartedAt: start.Unix(), EndedAt: start.Add(5 * time.Minute).Unix(), Events: 5000, Overflowed: overflowed}
		if overflowed {
			iv.QueueDropped = 7
		}
		if err := st.InsertChurnInterval(iv, rows); err != nil {
			t.Fatal(err)
		}
	}
	add(now.Add(-3*time.Hour), false, []store.ChurnRow{{Bucket: "/w/old", Created: 99999}})
	add(now.Add(-50*time.Minute), false, []store.ChurnRow{
		{Bucket: "/w/app", IsWorktree: true, Subtree: "node_modules", Created: 900, Removed: 10},
		{Bucket: "/w/app", IsWorktree: true, Subtree: ".git", Created: 1, NewWorktrees: 1},
		{Bucket: "/w/app", IsWorktree: true, Subtree: "", Created: 50, Modified: 300},
		{Bucket: "/w/scratch", Subtree: "", Created: 40},
	})
	add(now.Add(-20*time.Minute), true, []store.ChurnRow{
		{Bucket: "/w/app", IsWorktree: true, Subtree: "node_modules", Created: 100},
		{Bucket: "/w/other", IsWorktree: true, Subtree: "node_modules", Created: 10},
	})
	if err := st.InsertChurnGap(now.Add(-30*time.Minute).Unix(), now.Add(-29*time.Minute).Unix(), "fseventsd restarted; churn stream re-opened"); err != nil {
		t.Fatal(err)
	}
	return st, live
}

func TestBuildChurn(t *testing.T) {
	st, live := churnFixture(t)
	r, err := BuildChurn(st, live, time.Hour, 2)
	if err != nil {
		t.Fatal(err)
	}
	if r.Total.Created != 1101 || r.Total.NewWorktrees != 1 || r.Total.Removed != 10 || r.Total.Modified != 300 {
		t.Errorf("total = %+v", r.Total)
	}
	if r.Coverage.Intervals != 2 || r.Coverage.OverflowedIntervals != 1 || !r.LowerBound || r.Coverage.QueueDropped != 7 {
		t.Errorf("coverage = %+v lower bound %v", r.Coverage, r.LowerBound)
	}
	if len(r.Gaps) != 1 {
		t.Errorf("gaps = %+v", r.Gaps)
	}
	if len(r.Buckets) != 2 || r.OtherBuckets != 1 {
		t.Fatalf("buckets = %+v other %d", r.Buckets, r.OtherBuckets)
	}
	app := r.Buckets[0]
	if app.Bucket != "/w/app" || !app.IsWorktree || app.Total.Created != 1051 || app.Subtrees[0].Subtree != "node_modules" || app.Subtrees[0].Created != 1000 {
		t.Errorf("app = %+v", app)
	}
	if r.Buckets[1].Bucket != "/w/scratch" || r.Buckets[1].IsWorktree {
		t.Errorf("second = %+v", r.Buckets[1])
	}
	wantAdvisory := []string{
		"1010 of 1101 new paths (92%) were inside node_modules directories, in 2 buckets (2 of them git worktrees).",
		"1 git worktrees or clones were created in this window.",
	}
	if strings.Join(r.Advisory, "|") != strings.Join(wantAdvisory, "|") {
		t.Errorf("advisory = %q", r.Advisory)
	}
	c := r.Correlation
	if c.MemoryFromBytes == nil || *c.MemoryFromBytes != 100<<20 || *c.MemoryToBytes != 2<<30 {
		t.Errorf("memory correlation = %+v", c)
	}
	if c.StringTableFrom == nil || *c.StringTableTo != 5000 || c.Note != CorrelationNote {
		t.Errorf("string table correlation = %+v", c)
	}

	var buf bytes.Buffer
	RenderChurn(&buf, r)
	out := buf.String()
	for _, want := range []string{"LOWER BOUND in 1 intervals: events were lost", "gap ", "1101 new paths", "/w/app [worktree]",
		"node_modules +1000/-10", "... and 1 more buckets", "correlation, not proof", "100.0 MiB -> 2.0 GiB", "note: 1010 of 1101"} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q:\n%s", want, out)
		}
	}
}

// TestChurnOtherBucket stores a truncated interval whose directories past the
// cap were folded into "(other)": the report shows it as a catch-all line (no
// breakdown), says the interval was truncated with exact totals, and
// TopChurnSource never names it.
func TestChurnOtherBucket(t *testing.T) {
	st, live := fixture(t)
	iv := store.ChurnInterval{StartedAt: live.Now.Add(-10 * time.Minute).Unix(), EndedAt: live.Now.Add(-5 * time.Minute).Unix(), Events: 900,
		Created: 900, Truncated: true}
	rows := []store.ChurnRow{{Bucket: "(other)", Created: 600, Removed: 3}, {Bucket: "/w/app", IsWorktree: true, Subtree: "node_modules", Created: 300}}
	if err := st.InsertChurnInterval(iv, rows); err != nil {
		t.Fatal(err)
	}
	r, err := BuildChurn(st, live, time.Hour, 10)
	if err != nil {
		t.Fatal(err)
	}
	if r.Total.Created != 900 || r.LowerBound || r.Coverage.TruncatedIntervals != 1 {
		t.Fatalf("total %+v lower bound %v coverage %+v", r.Total, r.LowerBound, r.Coverage)
	}
	var buf bytes.Buffer
	RenderChurn(&buf, r)
	out := buf.String()
	for _, want := range []string{"truncated in 1 intervals", "totals are exact", "(other) [directories past churn.max_buckets]", "900 new paths"} {
		if !strings.Contains(out, want) {
			t.Errorf("render missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "LOWER BOUND") || strings.Contains(out, "(other) +600") {
		t.Errorf("render:\n%s", out)
	}
	best, n, total, err := TopChurnSource(st, iv.StartedAt)
	if err != nil || best != "/w/app" || n != 300 || total != 900 {
		t.Errorf("top source %q %d of %d err %v", best, n, total, err)
	}
}

func TestChurnJSONShapeAndEmpty(t *testing.T) {
	st, live := fixture(t)
	r, err := BuildChurn(st, live, time.Hour, 10)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(r)
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := "advisory,buckets,correlation,counts_are_lower_bound,coverage,gaps,generated_at,other_bucket_count,schema,total,window_seconds,window_start"
	if strings.Join(keys, ",") != want {
		t.Errorf("keys = %v", keys)
	}
	// Empty lists are [] not null, so agents can iterate without a nil check.
	if !strings.Contains(string(data), `"buckets":[]`) || !strings.Contains(string(data), `"gaps":[]`) || !strings.Contains(string(data), `"advisory":[]`) {
		t.Errorf("empty lists should be []: %s", data)
	}
	var buf bytes.Buffer
	RenderChurn(&buf, r)
	if !strings.Contains(buf.String(), "no churn intervals recorded") {
		t.Errorf("empty render = %s", buf.String())
	}
}

func TestStatusChurnAndPending(t *testing.T) {
	st, live := churnFixture(t)
	if err := st.SetMeta(store.MetaAutoPendingSince, "1765800000"); err != nil {
		t.Fatal(err)
	}
	_ = st.SetMeta(store.MetaAutoPendingTrigger, "memory: fseventsd footprint 5.0 GiB >= 4.0 GiB")
	_ = st.SetMeta(store.MetaAutoPendingBusy, "vitest")
	s, err := BuildStatus(st, config.Default(), live, 0)
	if err != nil {
		t.Fatal(err)
	}
	if s.Churn.Bucket != "/w/app" || s.Churn.Created != 1051 || s.Churn.TotalCreated != 1101 {
		t.Errorf("churn = %+v", s.Churn)
	}
	if s.AutoRestart.PendingBusy != "vitest" || s.AutoRestart.PendingSince == "" {
		t.Errorf("pending = %+v", s.AutoRestart)
	}
	var buf bytes.Buffer
	RenderStatus(&buf, s, false)
	for _, want := range []string{"churn       top source last hour: /w/app (1051 of 1101 new paths", "PENDING since", "deferred while busy: vitest"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("status missing %q:\n%s", want, buf.String())
		}
	}
	h, err := BuildHistory(st, live, 24)
	if err != nil {
		t.Fatal(err)
	}
	buf.Reset()
	RenderHistory(&buf, h, false)
	if h.PendingAutoRestart == nil || !strings.Contains(buf.String(), "PENDING automatic restart") {
		t.Errorf("history pending missing: %+v", h.PendingAutoRestart)
	}
}

func TestServicesReport(t *testing.T) {
	st, live := fixture(t)
	cfg := config.Default()
	cfg.Services = []config.Service{{Name: "api", Restart: "launchctl kickstart -k gui/501/dev.example.api", Match: "api"}, {Name: "worker", Restart: "true"}}
	if _, err := st.InsertServiceOutcome(store.ServiceOutcome{RunAtMs: live.Now.UnixMilli(), Name: "api", Trigger: "manual", Status: "ok", DurationMs: 40, VerifyStatus: "ok"}); err != nil {
		t.Fatal(err)
	}
	r, err := BuildServices(st, cfg, live.Now)
	if err != nil {
		t.Fatal(err)
	}
	if r.Services[0].Last == nil || r.Services[0].Last.Status != "ok" || r.Services[1].Last != nil {
		t.Fatalf("services = %+v", r.Services)
	}
	noDB, err := BuildServices(nil, cfg, live.Now)
	if err != nil || noDB.OutcomesSource != "no_database" || len(noDB.Services) != 2 {
		t.Fatalf("no database: %+v %v", noDB, err)
	}
	var buf bytes.Buffer
	RenderServices(&buf, r)
	if !strings.Contains(buf.String(), "(manual) ok, exit 0 in 40ms, verify ok") || !strings.Contains(buf.String(), "never bounced") {
		t.Errorf("render:\n%s", buf.String())
	}
}
