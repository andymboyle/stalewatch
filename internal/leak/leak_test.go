package leak

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/store"
)

// Synthetic data: each instance gets, per hour, 12 churn intervals of 5
// minutes and 30 memory samples every 2 minutes (plus one closing sample), the
// daemon's default cadences. Footprint rises evenly within an hour by that
// hour's growth, so hourly buckets measure exactly the growth given.

// t0 is a whole hour, so hourly buckets line up with the synthetic hours.
const t0 = int64(1_700_002_800)

// hourSpec is one synthetic hour: new paths counted by churn and footprint growth.
type hourSpec struct {
	paths  int64
	growth int64
}

// addInstance appends one fseventsd instance starting at start whose data
// stops at start+endOffset (endOffset 0 means after the last hour).
func addInstance(in *Input, id int64, pid int, start int64, hours []hourSpec, base, endOffset int64) {
	in.Instances = append(in.Instances, store.Instance{ID: id, PID: pid, StartedAt: start, FirstSeen: start, LastSeen: start})
	if endOffset == 0 {
		endOffset = int64(len(hours)) * 3600
	}
	end := start + endOffset
	fp := base
	for h, spec := range hours {
		hs := start + int64(h)*3600
		for k := int64(0); k < 12; k++ {
			c := store.ChurnIntervalTotal{StartedAt: hs + k*300, EndedAt: hs + (k+1)*300,
				Created: spec.paths*(k+1)/12 - spec.paths*k/12}
			if c.EndedAt <= end {
				in.Churn = append(in.Churn, c)
			}
		}
		for k := int64(0); k < 30; k++ {
			if t := hs + k*120; t <= end {
				in.Samples = append(in.Samples, store.MemorySample{SampledAt: t, InstanceID: id, FootprintBytes: fp + spec.growth*k/30})
			}
		}
		fp += spec.growth
	}
	if closing := start + int64(len(hours))*3600; closing <= end {
		in.Samples = append(in.Samples, store.MemorySample{SampledAt: closing, InstanceID: id, FootprintBytes: fp})
	}
}

// varied returns n hours whose new paths cycle through 1200, 13200, 25200,
// 37200, 49200 (standard deviation about 17000), with growth from growthOf.
func varied(n int, growthOf func(paths int64) int64) []hourSpec {
	out := make([]hourSpec, n)
	for h := range out {
		p := int64(1200 + (h%5)*12000)
		out[h] = hourSpec{paths: p, growth: growthOf(p)}
	}
	return out
}

func window(in *Input, hours int64) {
	in.Since = t0 - 3600
	in.Now = t0 + hours*3600 + 60
}

func TestSupportsWhenGrowthFollowsNewPaths(t *testing.T) {
	in := Input{}
	addInstance(&in, 1, 100, t0, varied(30, func(p int64) int64 { return 1000 * p }), 5<<20, 0)
	window(&in, 30)
	r := Analyze(in, DefaultThresholds())
	f := r.Footprint
	if f.Kept != 30 || f.DroppedTotal != 0 || f.InProgress != 0 {
		t.Fatalf("intervals: kept %d dropped %d in progress %d", f.Kept, f.DroppedTotal, f.InProgress)
	}
	if !near(f.Churn.Slope, 1000) || !near(f.Churn.R2, 1) {
		t.Fatalf("fit %+v", f.Churn)
	}
	if f.Verdict != VerdictSupports || r.Verdict != VerdictSupports {
		t.Fatalf("verdict %s / %s, reasons %v, missing %v", f.Verdict, r.Verdict, f.Reasons, f.Missing)
	}
	if !strings.Contains(strings.Join(f.Reasons, " "), "watchers not ruled out") {
		t.Fatalf("supports without a client comparison must say so: %v", f.Reasons)
	}
}

func TestContradictsWhenGrowthIgnoresNewPaths(t *testing.T) {
	in := Input{}
	// 4 MiB every hour whatever the churn: 120 MiB in total, slope 0.
	addInstance(&in, 1, 100, t0, varied(30, func(int64) int64 { return 4 << 20 }), 5<<20, 0)
	window(&in, 30)
	r := Analyze(in, DefaultThresholds())
	if r.Footprint.Verdict != VerdictContradicts || r.Verdict != VerdictContradicts {
		t.Fatalf("verdict %s / %s, fit %+v, missing %v", r.Footprint.Verdict, r.Verdict, r.Footprint.Churn, r.Footprint.Missing)
	}
}

func TestNotEnoughDataAfterAFewHours(t *testing.T) {
	in := Input{}
	// Strong relationship, but only 3 hours and 3.4 MiB of growth.
	addInstance(&in, 1, 100, t0, []hourSpec{{1200, 12000}, {37200, 372000}, {13200, 132000}}, 5<<20, 0)
	window(&in, 3)
	r := Analyze(in, DefaultThresholds())
	if r.Verdict != VerdictNotEnough || r.Footprint.Verdict != VerdictNotEnough {
		t.Fatalf("verdict %s", r.Verdict)
	}
	missing := strings.Join(r.Footprint.Missing, "\n")
	if !strings.Contains(missing, "3 of 24 kept intervals") || !strings.Contains(missing, "need 64.0 MiB") {
		t.Fatalf("missing: %s", missing)
	}
	// 21 more clean hours for the interval count; growth at 172 KiB/h is far
	// slower, so the estimate is the growth one: (64 MiB - 516000 B) / 172000 B/h.
	want := (float64(64<<20) - 516000) / 172000
	if !near(r.Footprint.WaitHours, want) || !near(r.WaitHours, want) {
		t.Fatalf("wait %v / %v, want %v", r.Footprint.WaitHours, r.WaitHours, want)
	}
	var buf bytes.Buffer
	Render(&buf, r, false)
	out := buf.String()
	for _, s := range []string{"NOT ENOUGH DATA YET", "missing: 3 of 24 kept intervals", "when: about", "correlation is not proof"} {
		if !strings.Contains(out, s) {
			t.Fatalf("render lacks %q:\n%s", s, out)
		}
	}
}

func TestClientsExplainingAsWellIsNotEnough(t *testing.T) {
	in := Input{}
	hours := varied(30, func(p int64) int64 { return 1000 * p })
	addInstance(&in, 1, 100, t0, hours, 5<<20, 0)
	// One state record mid-hour whose client count tracks the new paths
	// exactly, so client-hours fit the growth as well as new paths do.
	for h, spec := range hours {
		in.States = append(in.States, store.GlobalState{LoggedAtMs: (t0 + int64(h)*3600 + 1800) * 1000, DaemonPID: 100, NumClients: spec.paths / 100})
	}
	window(&in, 30)
	r := Analyze(in, DefaultThresholds())
	f := r.Footprint
	if !f.ClientsCompared || f.ClientIntervals != 30 || !near(f.Clients.R2, 1) {
		t.Fatalf("client comparison: %+v n=%d", f.Clients, f.ClientIntervals)
	}
	if f.Verdict != VerdictNotEnough || !strings.Contains(strings.Join(f.Reasons, " "), "client-hours explain the growth about as well") {
		t.Fatalf("verdict %s reasons %v", f.Verdict, f.Reasons)
	}
}

func TestDroppedIntervalRules(t *testing.T) {
	in := Input{}
	hours := make([]hourSpec, 10)
	for h := range hours {
		hours[h] = hourSpec{paths: int64(1200 * (h + 1)), growth: 1000}
	}
	addInstance(&in, 1, 100, t0, hours, 5<<20, 0)
	hs := func(h int64) int64 { return t0 + h*3600 }

	// Hour 1: a recorded churn gap of 20 s.
	in.Gaps = append(in.Gaps, store.ChurnGap{StartedAt: hs(1) + 600, EndedAt: hs(1) + 620, Reason: "fseventsd restarted; churn stream re-opened"})
	// Hour 2: one lower-bound churn interval (events lost): not dropped, but
	// kept out of the fit.
	for i := range in.Churn {
		if in.Churn[i].StartedAt == hs(2)+900 {
			in.Churn[i].Overflowed = true
		}
	}
	// Hour 3: the first 10 minutes of churn missing (83% coverage).
	var churn []store.ChurnIntervalTotal
	for _, c := range in.Churn {
		if c.StartedAt >= hs(3) && c.StartedAt < hs(3)+600 {
			continue
		}
		churn = append(churn, c)
	}
	in.Churn = churn
	// Hour 5: no memory samples from 5h10m to 5h30m (a 24-minute gap from
	// 5h08m to 5h32m).
	var samples []store.MemorySample
	for _, s := range in.Samples {
		if s.SampledAt >= hs(5)+600 && s.SampledAt <= hs(5)+1800 {
			continue
		}
		samples = append(samples, s)
	}
	in.Samples = samples
	window(&in, 10)

	r := Analyze(in, DefaultThresholds())
	f := r.Footprint
	want := map[string]int{DropChurnGap: 1, DropChurnMissing: 1, DropDaemonDown: 1}
	for reason, n := range want {
		if f.Dropped[reason] != n {
			t.Fatalf("dropped %v, want %v", f.Dropped, want)
		}
	}
	// Kept: hour 0, hour 4, then 5h32..6h32, 6h32..7h32, 7h32..8h32, 8h32..9h32;
	// hour 2 is lower bound; 9h32..10h is in progress (no restart followed).
	if f.Kept != 6 || f.ExactIntervals != 6 || f.LowerBoundIntervals != 1 || f.DroppedTotal != 3 || f.InProgress != 1 {
		t.Fatalf("kept %d lower bound %d dropped %d in progress %d", f.Kept, f.LowerBoundIntervals, f.DroppedTotal, f.InProgress)
	}
	// 5h32..6h32 cuts the churn intervals 5h30..5h35 and 6h30..6h35, which
	// count in proportion: hour 5 (600 per 5 min) gives 180/300*600 + 5*600 =
	// 3360, hour 6 (700 per 5 min) gives 6*700 + 120/300*700 = 4480; 7840.
	found := false
	for _, iv := range f.Intervals {
		if iv.Start == hs(5)+1920 && iv.Dropped == "" {
			found = true
			if !near(iv.NewPaths, 7840) || !near(iv.Coverage, 1) {
				t.Fatalf("straddling interval %+v", iv)
			}
		}
	}
	if !found {
		t.Fatalf("no kept interval starting at 5h32m: %+v", f.Intervals)
	}
}

func TestIntervalsNeverCrossARestart(t *testing.T) {
	in := Input{}
	// Instance A (pid 100) grows to about 1 GiB, stops at 2h30m; B (pid 200)
	// starts 30 s later from 4 MiB. Any interval spanning both would show a
	// large negative growth.
	addInstance(&in, 1, 100, t0, varied(3, func(p int64) int64 { return 10000 * p }), 1<<30, 9000)
	bStart := t0 + 9030
	addInstance(&in, 2, 200, bStart, varied(2, func(p int64) int64 { return 1000 * p }), 4<<20, 0)
	window(&in, 5)
	r := Analyze(in, DefaultThresholds())
	f := r.Footprint
	if f.Kept != 4 || f.Dropped[DropRestart] != 1 || f.DroppedTotal != 1 {
		t.Fatalf("kept %d dropped %v", f.Kept, f.Dropped)
	}
	for _, iv := range f.Intervals {
		if iv.Growth < 0 {
			t.Fatalf("interval crossed the restart: %+v", iv)
		}
		switch iv.InstancePID {
		case 100:
			if iv.End > t0+9000 {
				t.Fatalf("pid 100 interval past its end: %+v", iv)
			}
		case 200:
			if iv.Start < bStart {
				t.Fatalf("pid 200 interval before its start: %+v", iv)
			}
		}
		if iv.Dropped == DropRestart && (iv.InstancePID != 100 || iv.Start != t0+7200) {
			t.Fatalf("restart drop should be A's 2h..2h30m tail: %+v", iv)
		}
	}
}

func TestStringTableLineAndUnattributedRecords(t *testing.T) {
	in := Input{}
	hours := make([]hourSpec, 14)
	for h := range hours {
		hours[h] = hourSpec{paths: int64(1200 + (h%3)*12000)}
	}
	addInstance(&in, 1, 100, t0, hours, 5<<20, 0)
	// A state record every 2 hours; the string table grows by 10 entries per
	// new path counted in the 2 hours before it. Client count is constant.
	var count int64 = 1000
	for h := 0; h <= 14; h += 2 {
		if h > 0 {
			count += 10 * (hours[h-2].paths + hours[h-1].paths)
		}
		in.States = append(in.States, store.GlobalState{LoggedAtMs: (t0 + int64(h)*3600) * 1000, DaemonPID: 100, NumClients: 50, StringTableCount: count})
	}
	// A record from an fseventsd stalewatch never sampled.
	in.States = append(in.States, store.GlobalState{LoggedAtMs: (t0 - 600) * 1000, DaemonPID: 999, NumClients: 10, StringTableCount: 5})
	window(&in, 14)

	r := Analyze(in, DefaultThresholds())
	s := r.StringTable
	if s.Kept != 7 || !near(s.Churn.Slope, 10) || !near(s.Churn.R2, 1) || s.Verdict != VerdictSupports {
		t.Fatalf("string table: kept %d fit %+v verdict %s missing %v", s.Kept, s.Churn, s.Verdict, s.Missing)
	}
	if r.Footprint.Verdict != VerdictNotEnough || r.Verdict != VerdictSupports {
		t.Fatalf("footprint %s overall %s", r.Footprint.Verdict, r.Verdict)
	}
	if r.UnattributedStates != 1 {
		t.Fatalf("unattributed %d", r.UnattributedStates)
	}
}

func TestMeasuresDisagreeIsNotEnough(t *testing.T) {
	in := Input{}
	hours := varied(30, func(p int64) int64 { return 1000 * p })
	addInstance(&in, 1, 100, t0, hours, 5<<20, 0)
	// String table grows by a constant 50000 per record pair: contradicts.
	for h := 0; h <= 30; h += 2 {
		in.States = append(in.States, store.GlobalState{LoggedAtMs: (t0 + int64(h)*3600) * 1000, DaemonPID: 100, NumClients: 10, StringTableCount: int64(h/2) * 50000})
	}
	window(&in, 30)
	r := Analyze(in, DefaultThresholds())
	if r.Footprint.Verdict != VerdictSupports || r.StringTable.Verdict != VerdictContradicts || r.Verdict != VerdictNotEnough {
		t.Fatalf("footprint %s string table %s overall %s", r.Footprint.Verdict, r.StringTable.Verdict, r.Verdict)
	}
}

func TestParseSince(t *testing.T) {
	cases := map[string]time.Duration{"7d": 7 * 24 * time.Hour, "48h": 48 * time.Hour, "90m": 90 * time.Minute}
	for in, want := range cases {
		if got, err := ParseSince(in); err != nil || got != want {
			t.Fatalf("%s: %v %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "0d", "-1d", "xd", "-5h", "soon"} {
		if _, err := ParseSince(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

// TestBuildFromStore checks Load's queries feed Analyze: a churn interval that
// straddles the window start is included, samples before it are not.
func TestBuildFromStore(t *testing.T) {
	st, err := store.OpenWriter(filepath.Join(t.TempDir(), "stalewatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	inst, _, err := st.RecordInstance(100, t0, t0)
	if err != nil {
		t.Fatal(err)
	}
	for k := int64(0); k <= 30; k++ {
		if err := st.InsertMemorySample(store.MemorySample{SampledAt: t0 + k*120, InstanceID: inst.ID, FootprintBytes: 5<<20 + k*1000}); err != nil {
			t.Fatal(err)
		}
	}
	for k := int64(0); k < 12; k++ {
		rows := []store.ChurnRow{{Bucket: "/w/a", Created: 100}, {Bucket: "/w/b", Subtree: "node_modules", Created: 20}}
		if err := st.InsertChurnInterval(store.ChurnInterval{StartedAt: t0 + k*300, EndedAt: t0 + (k+1)*300, Created: 120}, rows); err != nil {
			t.Fatal(err)
		}
	}
	r, err := Build(st, time.Unix(t0+3600+30, 0), time.Hour+90*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	f := r.Footprint
	if f.Kept != 1 || !near(f.TotalNewPaths, 1440) || !near(f.TotalGrowth, 30000) || r.Instances != 1 {
		t.Fatalf("kept %d paths %v growth %v instances %d", f.Kept, f.TotalNewPaths, f.TotalGrowth, r.Instances)
	}
	// The current instance's numbers come from its first sample ever, not the
	// window: 31 samples, 1000 bytes apart, over one hour.
	c := r.Current
	if c == nil || c.PID != 100 || c.GrowthBytes != 30000 || !near(c.GrowthPerDayBytes, 30000*24) || c.UptimeSeconds != 3630 {
		t.Fatalf("current instance %+v", c)
	}
}

// TestDaemonDownWalk covers the check string-table intervals rely on: the walk
// start, samples strictly inside, end must have no step over maxGap.
func TestDaemonDownWalk(t *testing.T) {
	samples := []int64{100, 200, 300, 1500, 1600}
	cases := []struct {
		start, end int64
		down       bool
	}{
		{0, 400, false},     // 0,100,200,300,400
		{0, 1600, true},     // 300 -> 1500 is 1200 s
		{1500, 1600, false}, // nothing inside, one 100 s step
		{350, 1450, true},   // no samples inside a 1100 s span
		{1400, 2700, true},  // 1600 -> 2700 at the end
	}
	for _, c := range cases {
		if got := daemonDown(samples, c.start, c.end, 900); got != c.down {
			t.Fatalf("daemonDown(%d, %d) = %v, want %v", c.start, c.end, got, c.down)
		}
	}
}

// TestLowerBoundIntervalsStayOutOfTheFit marks four hours of a clean linear
// dataset as lower bound and gives them growth below or above the fit: the fit
// is unchanged, and each is compared with the prediction at its minimum count.
func TestLowerBoundIntervalsStayOutOfTheFit(t *testing.T) {
	in := Input{}
	hours := varied(30, func(p int64) int64 { return 1000 * p })
	// Hours 30..33 are heavy and lower bound: two grew far less than the fit
	// predicts at their minimum counts, two far more.
	hours = append(hours, hourSpec{500000, 1 << 20}, hourSpec{400000, 2 << 20}, hourSpec{20000, 400 << 20}, hourSpec{30000, 500 << 20})
	addInstance(&in, 1, 100, t0, hours, 5<<20, 0)
	for i := range in.Churn {
		if in.Churn[i].StartedAt >= t0+30*3600 && (in.Churn[i].StartedAt-t0)%3600 == 0 {
			in.Churn[i].Overflowed = true
		}
	}
	window(&in, 34)
	r := Analyze(in, DefaultThresholds())
	f := r.Footprint
	if f.Kept != 30 || f.ExactIntervals != 30 || f.LowerBoundIntervals != 4 || f.DroppedTotal != 0 {
		t.Fatalf("kept %d lower bound %d dropped %v", f.Kept, f.LowerBoundIntervals, f.Dropped)
	}
	if !near(f.Churn.Slope, 1000) || !near(f.Churn.R2, 1) || f.Verdict != VerdictSupports {
		t.Fatalf("fit %+v verdict %s: lower-bound intervals must not enter the fit", f.Churn, f.Verdict)
	}
	if f.LowerBoundBelowFit != 2 || f.LowerBoundAboveFit != 2 || !near(f.LowerBoundNewPaths, 950000) || f.LowerBoundSeconds != 4*3600 {
		t.Fatalf("below %d above %d paths %v seconds %d", f.LowerBoundBelowFit, f.LowerBoundAboveFit, f.LowerBoundNewPaths, f.LowerBoundSeconds)
	}
	if !strings.Contains(f.LowerBoundNote, "growth below it is conclusive") {
		t.Fatalf("note %q", f.LowerBoundNote)
	}
	n := 0
	for _, iv := range f.Intervals {
		switch {
		case iv.NewPathsLowerBound:
			n++
			if iv.PredictedGrowth == nil || !near(*iv.PredictedGrowth, 1000*iv.NewPaths) {
				t.Fatalf("lower-bound interval %+v", iv)
			}
		case iv.PredictedGrowth != nil:
			t.Fatalf("exact interval with a prediction: %+v", iv)
		}
	}
	if n != 4 {
		t.Fatalf("%d lower-bound intervals listed", n)
	}
	var buf bytes.Buffer
	Render(&buf, r, false)
	out := buf.String()
	for _, s := range []string{"30 exact covering", "4 lower bound", "lower bnd   4 intervals", "2 grew more, 2 grew less", ">=   500000 new paths", "instance    fseventsd pid 100 up"} {
		if !strings.Contains(out, s) {
			t.Fatalf("render lacks %q:\n%s", s, out)
		}
	}
}

// TestLowerBoundWithoutFitAndNegativeSlope covers the note for the other two
// cases: no fit at all, and a negative slope (the conclusive side flips).
func TestLowerBoundWithoutFitAndNegativeSlope(t *testing.T) {
	l := Line{Intervals: []Interval{{Start: 0, End: 3600, NewPaths: 100, Growth: 5, NewPathsLowerBound: true}}}
	compareLowerBound(&l)
	if l.LowerBoundIntervals != 1 || l.LowerBoundNote != "no fit to compare them with" || l.Intervals[0].PredictedGrowth != nil {
		t.Fatalf("no fit: %+v", l)
	}
	l = Line{Churn: Fit{OK: true, Slope: -1, Intercept: 1000}, Intervals: []Interval{{Start: 0, End: 3600, NewPaths: 100, Growth: 2000, NewPathsLowerBound: true}}}
	compareLowerBound(&l)
	if l.LowerBoundAboveFit != 1 || !near(l.LowerBoundPredicted, 900) || !strings.Contains(l.LowerBoundNote, "growth above it is conclusive") {
		t.Fatalf("negative slope: %+v", l)
	}
}
