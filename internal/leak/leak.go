// Package leak implements `stalewatch leak`: it tests, from stalewatch's own
// stored data, one hypothesis about fseventsd's memory growth:
//
//	fseventsd's memory footprint and string table grow with the number of
//	distinct NEW paths created on the volume, not with the number of watchers.
//
// The cause of the growth is not known, and this is a hypothesis under test, not
// an established result. Two days of data on one machine already showed hours
// with over a million new paths and almost no growth, so if paths matter at all
// it is likely only after something fails late in an instance's life; the
// working guess (unverified) is that paths accumulate from that point on. With
// little growth in the window, the report says "not enough data yet".
//
// Data flow: Build loads the series read-only from the store (Load), then
// Analyze (pure, no I/O; tests feed it synthetic Input) does the work:
//
//  1. Cut time into intervals, never across an fseventsd restart (memory and
//     the string table reset there):
//     - footprint: per instance, hourly intervals between memory samples (an
//     interval ends at the first sample at least Bucket after its start);
//     - string table: per instance, between consecutive state records (they
//     arrive only when fseventsd logs them, so they set their own intervals).
//  2. For each interval: new paths counted by churn (churn intervals that
//     straddle an edge count in proportion to their overlap), growth (end
//     minus start), and the average client count when a state record falls in
//     it. Intervals that touch a restart, daemon downtime, a churn gap or too
//     little churn coverage are dropped and counted by reason.
//     An otherwise clean interval that overlaps a lower-bound churn interval
//     (events were lost: FSEvents must-scan/dropped flags or a full queue) is
//     not dropped but classed "lower bound": its new-path count is a minimum.
//  3. For each measure ("line"), fit growth = a + b * new paths by least
//     squares over the exact (kept) intervals only, and the competing fit
//     growth = a + b * client-hours on the intervals where the client count is
//     known. A fit needs exact x values; feeding it minimums would bias the
//     slope (busy hours would look like they grew more per path).
//  4. Compare each lower-bound interval's growth with the fit's prediction at
//     its minimum count, and report both counts. With a positive slope the
//     prediction at a minimum is itself a minimum, so growth BELOW it is
//     conclusive (that heavy hour grew less than the fit says it should,
//     whatever its true count); growth above it is not (the true count may be
//     higher). With a zero or negative slope the reverse holds.
//  5. Judge each line against explicit thresholds (DefaultThresholds) as
//     supports / contradicts / not enough data, then combine the two lines.
//
// The report also carries the current fseventsd instance's overall numbers
// (uptime, footprint growth since its first sample, growth per day), so a
// reader sees directly whether it is leaking at all right now.
//
// Rendering lives in render.go, the statistics in stats.go.
package leak

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/store"
)

// Schema versions the --json shape.
const Schema = "stalewatch.leak.v1"

// Hypothesis is the statement under test, printed with every report.
const Hypothesis = "fseventsd's memory footprint and string table grow with the number of new paths created, not with the number of watchers"

// Verdicts. Exactly these three exist, for each line and overall.
const (
	VerdictSupports    = "supports"
	VerdictContradicts = "contradicts"
	VerdictNotEnough   = "not_enough_data"
)

// Reasons an interval is dropped. Order matters: an interval gets the first
// reason that applies, in this order (see evaluate).
const (
	DropRestart      = "fseventsd_restart"  // an fseventsd restart inside it, or it was cut short by one
	DropDaemonDown   = "daemon_down"        // memory samples more than MaxSampleGap apart inside it
	DropChurnGap     = "churn_gap"          // overlaps a recorded churn gap (stream re-opening)
	DropChurnMissing = "churn_not_recorded" // churn intervals cover less than MinChurnCoverage of it
)

// Lower-bound intervals are not dropped (see Interval.NewPathsLowerBound); the
// "churn_overflowed" drop reason of earlier versions no longer occurs.

// dropOrder lists drop reasons for deterministic rendering.
var dropOrder = []string{DropRestart, DropDaemonDown, DropChurnGap, DropChurnMissing}

// LineThresholds are the "enough data" bars for one measure. All three must be
// met before a line may support or contradict the hypothesis.
type LineThresholds struct {
	// MinIntervals is the minimum number of kept intervals.
	MinIntervals int `json:"min_intervals"`
	// MinPredictorStdDev is the minimum standard deviation of new paths per
	// kept interval: busy and quiet intervals are both needed, or the slope
	// is fitted to noise.
	MinPredictorStdDev float64 `json:"min_new_paths_stddev"`
	// MinTotalGrowth is the minimum summed growth over kept intervals (bytes
	// or string-table entries): with less, there is no leak to explain yet.
	MinTotalGrowth float64 `json:"min_total_growth"`
}

// Thresholds are every rule the analysis applies, returned in --json so a
// verdict can be checked against them.
type Thresholds struct {
	// BucketSeconds is the target footprint interval (1 hour). Rationale:
	// memory is sampled every 2 minutes by default and top's footprint jitters
	// by a few hundred KiB between samples, so much shorter intervals measure
	// jitter; churn is flushed every 5 minutes, so an hour holds about 12
	// churn intervals and 30 memory samples; much longer intervals leave too
	// few points per fseventsd instance, which restarts reset.
	BucketSeconds int64 `json:"bucket_seconds"`
	// MaxSampleGapSeconds: two consecutive memory samples further apart than
	// this mean the daemon was not running (default sampling is every 120 s;
	// assumes memory_sample_interval_seconds is well below this).
	MaxSampleGapSeconds int64 `json:"max_sample_gap_seconds"`
	// MinChurnCoverage is the share of an interval churn intervals must cover.
	MinChurnCoverage float64 `json:"min_churn_coverage"`
	// SupportR2: a line supports the hypothesis when the slope is positive and
	// new paths explain at least this share of the growth's variance.
	SupportR2 float64 `json:"support_r2"`
	// ContradictR2: a line contradicts it when the slope is zero or negative,
	// or new paths explain less than this share. Between the two is
	// ambiguous, reported as not enough data.
	ContradictR2 float64 `json:"contradict_r2"`
	// MinClientIntervals is the minimum number of kept intervals with a known
	// client count before the competing (watchers) fit is compared.
	MinClientIntervals int `json:"min_client_intervals"`
	// ClientMargin: when compared, new paths must beat client-hours by at
	// least this much R² to support; otherwise the two cannot be told apart.
	ClientMargin float64 `json:"client_margin_r2"`
	// Footprint and StringTable are the per-line "enough data" bars.
	Footprint   LineThresholds `json:"footprint"`
	StringTable LineThresholds `json:"string_table"`
}

// DefaultThresholds are deliberately conservative. A footprint verdict needs a
// day of clean hourly intervals (24), busy and quiet hours (new paths per
// interval varying by a standard deviation of at least 5000; a quiet hour is
// hundreds, a dependency install or new worktree tens of thousands), and at
// least 64 MiB of growth, well above top's rounding. A string-table verdict
// needs 6 record-to-record intervals and 100000 entries of growth.
func DefaultThresholds() Thresholds {
	return Thresholds{
		BucketSeconds:       3600,
		MaxSampleGapSeconds: 15 * 60,
		MinChurnCoverage:    0.9,
		SupportR2:           0.5,
		ContradictR2:        0.1,
		MinClientIntervals:  6,
		ClientMargin:        0.1,
		Footprint:           LineThresholds{MinIntervals: 24, MinPredictorStdDev: 5000, MinTotalGrowth: 64 << 20},
		StringTable:         LineThresholds{MinIntervals: 6, MinPredictorStdDev: 5000, MinTotalGrowth: 100000},
	}
}

// Limits are the known weaknesses of the method, printed with every report.
var Limits = []string{
	"churn only sees the watched roots (default: your home directory minus ~/Library and ~/.Trash); fseventsd sees the whole volume, so paths created elsewhere are invisible here and show up as noise or in the intercept",
	"churn counts creation events, not distinct paths fseventsd has never seen: a path deleted and created again (a reinstalled node_modules) counts each time, though fseventsd may already hold it",
	"intervals that overlap a churn gap, daemon downtime or an fseventsd restart, or that churn covers less than 90% of, are dropped and counted, never estimated",
	"intervals whose new-path count is a lower bound (FSEvents coalesced or dropped events, or stalewatch's queue overflowed) are kept out of the fit and listed beside it with their minimum counts; their true counts are unknown, so only growth on the conclusive side of the fit's prediction says anything",
	"footprint comes from top, rounded to the unit top prints (K, M, G) and including allocator slack; one interval's growth can be inside that noise",
	"string_table_count and num_clients arrive only when fseventsd logs a state record on its own; they cannot be requested",
	"correlation is not proof: new paths and growth may both follow something else (time of day, one tool that both creates paths and adds watchers)",
}

// Input is everything Analyze reads. Load fills it from the store.
type Input struct {
	Now       int64 // unix seconds
	Since     int64 // window start, unix seconds
	Instances []store.Instance
	Samples   []store.MemorySample
	States    []store.GlobalState
	Churn     []store.ChurnIntervalTotal
	Gaps      []store.ChurnGap
	// CurrentFirst and CurrentLast are the first and latest memory samples of
	// the newest instance, whenever they were taken (the first may predate the
	// window). Nil means use that instance's samples inside the window.
	CurrentFirst *store.MemorySample
	CurrentLast  *store.MemorySample
}

// Interval is one measured span inside one fseventsd instance.
type Interval struct {
	InstancePID int     `json:"fseventsd_pid"`
	Start       int64   `json:"start_unix"`
	End         int64   `json:"end_unix"`
	NewPaths    float64 `json:"new_paths"`
	Coverage    float64 `json:"churn_coverage"`
	Growth      float64 `json:"growth"`
	// AvgClients is the mean num_clients of the state records in the interval
	// (nil when none falls in it).
	AvgClients *float64 `json:"avg_clients"`
	// Dropped is "" for a kept interval, else one of the Drop* reasons.
	Dropped string `json:"dropped"`
	// NewPathsLowerBound is true when a churn interval overlapping it lost
	// events: NewPaths is then a minimum. Such an interval (when not dropped)
	// is kept out of the fit and counted in Line.LowerBoundIntervals.
	NewPathsLowerBound bool `json:"new_paths_lower_bound"`
	// PredictedGrowth is the fit's growth at NewPaths, set on lower-bound
	// intervals that are not dropped when the fit is defined (else nil).
	PredictedGrowth *float64 `json:"predicted_growth"`
}

// Line is the analysis of one measure (footprint or string table).
type Line struct {
	Name         string         `json:"name"`
	Unit         string         `json:"unit"`
	IntervalRule string         `json:"interval_rule"`
	Kept         int            `json:"kept_intervals"`
	KeptSeconds  int64          `json:"kept_seconds"`
	Dropped      map[string]int `json:"dropped_intervals"`
	DroppedTotal int            `json:"dropped_total"`
	// InProgress is 1 when the current instance has a partial interval that
	// is not yet long enough (not dropped, just not finished).
	InProgress int `json:"in_progress_intervals"`
	// ExactIntervals equals Kept: intervals with an exact new-path count, the
	// only ones the fit uses.
	ExactIntervals int `json:"exact_intervals"`
	// LowerBound* describe clean intervals whose new-path count is a minimum
	// (not in the fit): how many, how long, their summed minimum counts and
	// growth, the summed fit prediction at those minimums, and how many grew
	// above / below their prediction. LowerBoundNote says which side is
	// conclusive for the fitted slope's sign.
	LowerBoundIntervals int     `json:"lower_bound_intervals"`
	LowerBoundSeconds   int64   `json:"lower_bound_seconds"`
	LowerBoundNewPaths  float64 `json:"lower_bound_new_paths"`
	LowerBoundGrowth    float64 `json:"lower_bound_growth"`
	LowerBoundPredicted float64 `json:"lower_bound_predicted_growth"`
	LowerBoundAboveFit  int     `json:"lower_bound_above_fit"`
	LowerBoundBelowFit  int     `json:"lower_bound_below_fit"`
	LowerBoundNote      string  `json:"lower_bound_note"`
	TotalNewPaths       float64 `json:"total_new_paths"`
	TotalGrowth         float64 `json:"total_growth"`
	NewPathsSD          float64 `json:"new_paths_stddev"`
	// Churn is growth against new paths over the kept intervals; Slope is
	// growth per new path (bytes or entries).
	Churn Fit `json:"fit_new_paths"`
	// ClientIntervals is how many kept intervals have a known client count.
	// When it reaches MinClientIntervals, ChurnOnClientSubset (new paths) and
	// Clients (client-hours) are fitted on exactly those intervals.
	ClientIntervals     int      `json:"client_intervals"`
	ClientsCompared     bool     `json:"clients_compared"`
	ChurnOnClientSubset Fit      `json:"fit_new_paths_client_subset"`
	Clients             Fit      `json:"fit_client_hours"`
	Verdict             string   `json:"verdict"`
	Reasons             []string `json:"reasons"`
	Missing             []string `json:"missing"`
	// WaitHours estimates how long until every missing bar could be met at
	// the current rates; -1 when some part cannot be estimated (WaitKnownHours
	// then holds the part that can, a lower bound).
	WaitHours      float64    `json:"wait_hours"`
	WaitKnownHours float64    `json:"wait_known_hours"`
	Intervals      []Interval `json:"intervals"`
}

// Report is the `stalewatch leak` result and its JSON shape.
type Report struct {
	Schema      string `json:"schema"`
	GeneratedAt string `json:"generated_at"`
	WindowStart string `json:"window_start"`
	WindowSecs  int64  `json:"window_seconds"`
	Hypothesis  string `json:"hypothesis"`
	// Instances is how many fseventsd instances have memory samples in the
	// window.
	Instances int `json:"instances_sampled"`
	// UnattributedStates counts state records in the window from an fseventsd
	// pid stalewatch has no instance row for (logged before it was installed);
	// they cannot be paired with churn and are not used.
	UnattributedStates int `json:"unattributed_state_records"`
	// Current is the newest fseventsd instance's overall footprint numbers
	// (nil when it has no memory samples).
	Current     *InstanceSummary `json:"current_instance"`
	Footprint   Line             `json:"footprint"`
	StringTable Line             `json:"string_table"`
	Verdict     string           `json:"verdict"`
	Summary     string           `json:"summary"`
	Missing     []string         `json:"missing"`
	WaitHours   float64          `json:"wait_hours"`
	Thresholds  Thresholds       `json:"thresholds"`
	Limits      []string         `json:"limits"`
}

// InstanceSummary is one fseventsd instance's overall footprint change: from
// its first memory sample to its latest, and that change per day.
type InstanceSummary struct {
	PID               int     `json:"fseventsd_pid"`
	StartedAt         string  `json:"started_at"`
	UptimeSeconds     int64   `json:"uptime_seconds"`
	FirstSampleAt     string  `json:"first_sample_at"`
	LastSampleAt      string  `json:"last_sample_at"`
	FirstFootprint    int64   `json:"first_footprint_bytes"`
	LastFootprint     int64   `json:"last_footprint_bytes"`
	GrowthBytes       int64   `json:"growth_bytes"`
	GrowthPerDayBytes float64 `json:"growth_per_day_bytes"`
}

// Build loads the window [now-since, now] from the store and analyses it.
func Build(st *store.Store, now time.Time, since time.Duration) (Report, error) {
	in, err := Load(st, now.Unix(), now.Add(-since).Unix())
	if err != nil {
		return Report{}, err
	}
	return Analyze(in, DefaultThresholds()), nil
}

// Load reads the series Analyze needs, read-only.
func Load(st *store.Store, now, since int64) (Input, error) {
	in := Input{Now: now, Since: since}
	var err error
	if in.Instances, err = st.Instances(); err != nil {
		return in, err
	}
	if in.Samples, err = st.MemorySamplesSince(since); err != nil {
		return in, err
	}
	if in.States, err = st.GlobalStatesSince(since * 1000); err != nil {
		return in, err
	}
	if in.Churn, err = st.ChurnIntervalTotalsSince(since); err != nil {
		return in, err
	}
	if in.Gaps, err = st.ChurnGapsSince(since); err != nil {
		return in, err
	}
	// The newest instance's first and latest samples, for its overall numbers.
	var newest *store.Instance
	for i := range in.Instances {
		if newest == nil || in.Instances[i].StartedAt > newest.StartedAt {
			newest = &in.Instances[i]
		}
	}
	if newest != nil {
		if in.CurrentFirst, err = st.FirstMemorySampleSince(newest.ID, 0); err != nil {
			return in, err
		}
		if in.CurrentLast, err = st.LatestMemorySample(newest.ID); err != nil {
			return in, err
		}
	}
	return in, nil
}

// ParseSince accepts a Go duration (48h, 90m) or a whole number of days (7d).
func ParseSince(s string) (time.Duration, error) {
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.Atoi(days)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("invalid --since %q: want a positive number of days such as 7d, or a duration such as 48h", s)
		}
		return time.Duration(n) * 24 * time.Hour, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("invalid --since %q: want a positive duration such as 48h, or days such as 7d", s)
	}
	return d, nil
}

// Analyze runs the whole method on in. Pure: same input, same report.
func Analyze(in Input, th Thresholds) Report {
	r := Report{
		Schema:      Schema,
		GeneratedAt: time.Unix(in.Now, 0).Format(time.RFC3339),
		WindowStart: time.Unix(in.Since, 0).Format(time.RFC3339),
		WindowSecs:  in.Now - in.Since,
		Hypothesis:  Hypothesis,
		Thresholds:  th,
		Limits:      Limits,
	}
	instances := append([]store.Instance(nil), in.Instances...)
	sort.SliceStable(instances, func(i, j int) bool { return instances[i].StartedAt < instances[j].StartedAt })

	// Group samples and state records by instance. A state record belongs to
	// the instance with its pid whose lifetime [started_at, next start)
	// contains its log time.
	samplesBy := map[int64][]store.MemorySample{}
	for _, s := range in.Samples {
		samplesBy[s.InstanceID] = append(samplesBy[s.InstanceID], s)
	}
	statesBy := map[int64][]store.GlobalState{}
	for _, g := range in.States {
		idx := instanceForState(instances, g)
		if idx < 0 {
			r.UnattributedStates++
			continue
		}
		statesBy[instances[idx].ID] = append(statesBy[instances[idx].ID], g)
	}

	var footprint, strtab []Interval
	inProgress := 0
	for idx, inst := range instances {
		samples := samplesBy[inst.ID]
		sort.SliceStable(samples, func(i, j int) bool { return samples[i].SampledAt < samples[j].SampledAt })
		if len(samples) > 0 {
			r.Instances++
		}
		restarted := idx < len(instances)-1
		ivs, partial := footprintIntervals(in, th, instances, inst, samples, statesBy[inst.ID], restarted)
		footprint = append(footprint, ivs...)
		inProgress += partial
		strtab = append(strtab, stringTableIntervals(in, th, instances, inst, samples, statesBy[inst.ID])...)
	}

	if len(instances) > 0 {
		newest := instances[len(instances)-1]
		r.Current = summarizeInstance(in, newest, samplesBy[newest.ID])
	}

	r.Footprint = analyzeLine("footprint", "bytes",
		"hourly intervals between memory samples, within one fseventsd instance", footprint, th, th.Footprint)
	r.Footprint.InProgress = inProgress
	r.StringTable = analyzeLine("string_table", "entries",
		"intervals between consecutive state records, within one fseventsd instance", strtab, th, th.StringTable)
	waitFootprint(&r.Footprint, th, in)
	waitStringTable(&r.StringTable, th, in)
	combine(&r)
	return r
}

// summarizeInstance returns inst's overall footprint change from its first to
// its latest sample (in.CurrentFirst/CurrentLast when set for it, else its
// samples inside the window), or nil without at least one sample. Growth per
// day is 0 when the two samples coincide.
func summarizeInstance(in Input, inst store.Instance, windowSamples []store.MemorySample) *InstanceSummary {
	var first, last *store.MemorySample
	if len(windowSamples) > 0 {
		first, last = &windowSamples[0], &windowSamples[len(windowSamples)-1]
	}
	if in.CurrentFirst != nil && in.CurrentFirst.InstanceID == inst.ID {
		first = in.CurrentFirst
	}
	if in.CurrentLast != nil && in.CurrentLast.InstanceID == inst.ID {
		last = in.CurrentLast
	}
	if first == nil || last == nil {
		return nil
	}
	s := &InstanceSummary{
		PID:            inst.PID,
		StartedAt:      time.Unix(inst.StartedAt, 0).Format(time.RFC3339),
		UptimeSeconds:  in.Now - inst.StartedAt,
		FirstSampleAt:  time.Unix(first.SampledAt, 0).Format(time.RFC3339),
		LastSampleAt:   time.Unix(last.SampledAt, 0).Format(time.RFC3339),
		FirstFootprint: first.FootprintBytes,
		LastFootprint:  last.FootprintBytes,
		GrowthBytes:    last.FootprintBytes - first.FootprintBytes,
	}
	if span := last.SampledAt - first.SampledAt; span > 0 {
		s.GrowthPerDayBytes = float64(s.GrowthBytes) / (float64(span) / 86400)
	}
	return s
}

// instanceForState returns the index of the instance that logged g, or -1.
func instanceForState(instances []store.Instance, g store.GlobalState) int {
	t := g.LoggedAtMs / 1000
	for i, inst := range instances {
		if inst.PID != g.DaemonPID || t < inst.StartedAt {
			continue
		}
		if i < len(instances)-1 && t >= instances[i+1].StartedAt {
			continue
		}
		return i
	}
	return -1
}

// footprintIntervals cuts one instance's memory samples into intervals of at
// least BucketSeconds, each starting and ending on a sample. A sample gap
// longer than MaxSampleGapSeconds closes the interval in progress as dropped
// (daemon down) and starts a new one at the sample after the gap. What is left
// at the end is a partial interval: dropped as cut by a restart when another
// instance followed, else returned as in progress (1) and not judged.
func footprintIntervals(in Input, th Thresholds, instances []store.Instance, inst store.Instance,
	samples []store.MemorySample, states []store.GlobalState, restarted bool) ([]Interval, int) {
	var out []Interval
	if len(samples) == 0 {
		return out, 0
	}
	times := sampleTimes(samples)
	anchor := 0
	for i := 1; i < len(samples); i++ {
		a, b := samples[anchor], samples[i]
		if samples[i].SampledAt-samples[i-1].SampledAt > th.MaxSampleGapSeconds {
			out = append(out, Interval{InstancePID: inst.PID, Start: a.SampledAt, End: b.SampledAt,
				Growth: float64(b.FootprintBytes - a.FootprintBytes), Dropped: DropDaemonDown})
			anchor = i
			continue
		}
		if b.SampledAt-a.SampledAt < th.BucketSeconds {
			continue
		}
		iv := evaluate(in, th, instances, inst, times, a.SampledAt, b.SampledAt)
		iv.Growth = float64(b.FootprintBytes - a.FootprintBytes)
		iv.AvgClients = avgClients(states, a.SampledAt, b.SampledAt)
		out = append(out, iv)
		anchor = i
	}
	last := len(samples) - 1
	if anchor == last {
		return out, 0
	}
	if restarted {
		a, b := samples[anchor], samples[last]
		out = append(out, Interval{InstancePID: inst.PID, Start: a.SampledAt, End: b.SampledAt,
			Growth: float64(b.FootprintBytes - a.FootprintBytes), Dropped: DropRestart})
		return out, 0
	}
	return out, 1
}

// stringTableIntervals pairs consecutive state records of one instance. Their
// growth is the string_table_count difference; the client count is the mean
// of the two records' num_clients.
func stringTableIntervals(in Input, th Thresholds, instances []store.Instance, inst store.Instance,
	samples []store.MemorySample, states []store.GlobalState) []Interval {
	var out []Interval
	sort.SliceStable(states, func(i, j int) bool { return states[i].LoggedAtMs < states[j].LoggedAtMs })
	times := sampleTimes(samples)
	for i := 1; i < len(states); i++ {
		a, b := states[i-1], states[i]
		start, end := a.LoggedAtMs/1000, b.LoggedAtMs/1000
		if end <= start {
			continue
		}
		iv := evaluate(in, th, instances, inst, times, start, end)
		iv.Growth = float64(b.StringTableCount - a.StringTableCount)
		clients := float64(a.NumClients+b.NumClients) / 2
		iv.AvgClients = &clients
		out = append(out, iv)
	}
	return out
}

func sampleTimes(samples []store.MemorySample) []int64 {
	out := make([]int64, 0, len(samples))
	for _, s := range samples {
		out = append(out, s.SampledAt)
	}
	return out
}

// evaluate measures churn over [start, end] and decides whether the interval
// is dropped, applying the reasons in dropOrder, and whether its new-path count
// is a lower bound (any overlapping churn interval lost events). Growth and
// clients are set by the caller.
func evaluate(in Input, th Thresholds, instances []store.Instance, inst store.Instance, sampleTimes []int64, start, end int64) Interval {
	iv := Interval{InstancePID: inst.PID, Start: start, End: end}

	// New paths: a churn interval overlapping the edge contributes in
	// proportion to the overlap (events are assumed spread evenly in it).
	var covered int64
	lowerBound := false
	for _, c := range in.Churn {
		lo, hi := max(c.StartedAt, start), min(c.EndedAt, end)
		if hi <= lo || c.EndedAt <= c.StartedAt {
			continue
		}
		covered += hi - lo
		iv.NewPaths += float64(c.Created) * float64(hi-lo) / float64(c.EndedAt-c.StartedAt)
		lowerBound = lowerBound || c.Overflowed
	}
	iv.Coverage = float64(covered) / float64(end-start)
	iv.NewPathsLowerBound = lowerBound

	switch {
	case restartInside(instances, inst, start, end):
		iv.Dropped = DropRestart
	case daemonDown(sampleTimes, start, end, th.MaxSampleGapSeconds):
		iv.Dropped = DropDaemonDown
	case gapInside(in.Gaps, start, end):
		iv.Dropped = DropChurnGap
	case iv.Coverage < th.MinChurnCoverage:
		iv.Dropped = DropChurnMissing
	}
	return iv
}

// restartInside reports whether any other instance started inside (start, end].
func restartInside(instances []store.Instance, inst store.Instance, start, end int64) bool {
	for _, other := range instances {
		if other.ID != inst.ID && other.StartedAt > start && other.StartedAt <= end {
			return true
		}
	}
	return false
}

// daemonDown reports whether, walking start, the samples strictly inside, then
// end, any step is longer than maxGap: the daemon was not sampling then.
func daemonDown(sampleTimes []int64, start, end, maxGap int64) bool {
	prev := start
	for _, t := range sampleTimes {
		if t <= start || t >= end {
			continue
		}
		if t-prev > maxGap {
			return true
		}
		prev = t
	}
	return end-prev > maxGap
}

// gapInside reports whether a recorded churn gap overlaps (start, end).
func gapInside(gaps []store.ChurnGap, start, end int64) bool {
	for _, g := range gaps {
		if g.StartedAt < end && g.EndedAt > start {
			return true
		}
	}
	return false
}

// avgClients is the mean num_clients of records logged in [start, end], or nil.
func avgClients(states []store.GlobalState, start, end int64) *float64 {
	var sum float64
	n := 0
	for _, g := range states {
		t := g.LoggedAtMs / 1000
		if t >= start && t <= end {
			sum += float64(g.NumClients)
			n++
		}
	}
	if n == 0 {
		return nil
	}
	avg := sum / float64(n)
	return &avg
}

// analyzeLine fits and judges one measure. See Thresholds for each rule. Only
// exact intervals enter the fit; lower-bound intervals are compared with it
// afterwards (compareLowerBound).
func analyzeLine(name, unit, rule string, ivs []Interval, th Thresholds, lt LineThresholds) Line {
	l := Line{Name: name, Unit: unit, IntervalRule: rule, Dropped: map[string]int{}, Intervals: ivs,
		Reasons: []string{}, Missing: []string{}}
	if l.Intervals == nil {
		l.Intervals = []Interval{}
	}
	var x, y []float64
	var subPaths, subClients, subGrowth []float64
	for _, iv := range ivs {
		if iv.Dropped != "" {
			l.Dropped[iv.Dropped]++
			l.DroppedTotal++
			continue
		}
		if iv.NewPathsLowerBound {
			continue
		}
		l.Kept++
		l.KeptSeconds += iv.End - iv.Start
		x = append(x, iv.NewPaths)
		y = append(y, iv.Growth)
		l.TotalNewPaths += iv.NewPaths
		l.TotalGrowth += iv.Growth
		if iv.AvgClients != nil {
			hours := float64(iv.End-iv.Start) / 3600
			subPaths = append(subPaths, iv.NewPaths)
			subClients = append(subClients, *iv.AvgClients*hours)
			subGrowth = append(subGrowth, iv.Growth)
		}
	}
	l.ExactIntervals = l.Kept
	l.NewPathsSD = StdDev(x)
	l.Churn = LeastSquares(x, y)
	compareLowerBound(&l)
	l.ClientIntervals = len(subPaths)
	if l.ClientIntervals >= th.MinClientIntervals {
		l.ClientsCompared = true
		l.ChurnOnClientSubset = LeastSquares(subPaths, subGrowth)
		l.Clients = LeastSquares(subClients, subGrowth)
	}

	if l.Kept < lt.MinIntervals {
		l.Missing = append(l.Missing, fmt.Sprintf("%d of %d kept intervals", l.Kept, lt.MinIntervals))
	}
	// With no kept interval the spread and growth bars are trivially unmet;
	// only the interval count is reported then.
	if l.Kept > 0 && l.NewPathsSD < lt.MinPredictorStdDev {
		l.Missing = append(l.Missing, fmt.Sprintf("new paths per interval vary too little: standard deviation %.0f, need %.0f (busy and quiet intervals both needed)", l.NewPathsSD, lt.MinPredictorStdDev))
	}
	if l.Kept > 0 && l.TotalGrowth < lt.MinTotalGrowth {
		l.Missing = append(l.Missing, fmt.Sprintf("growth over kept intervals %s, need %s", formatGrowth(unit, l.TotalGrowth), formatGrowth(unit, lt.MinTotalGrowth)))
	}
	switch {
	case len(l.Missing) > 0:
		l.Verdict = VerdictNotEnough
	case !l.Churn.OK:
		l.Verdict = VerdictNotEnough
		l.Reasons = append(l.Reasons, "the fit is undefined")
	case l.Churn.Slope <= 0:
		l.Verdict = VerdictContradicts
		l.Reasons = append(l.Reasons, fmt.Sprintf("growth does not rise with new paths (slope %s per new path)", formatSlope(unit, l.Churn.Slope)))
	case l.Churn.R2 < th.ContradictR2:
		l.Verdict = VerdictContradicts
		l.Reasons = append(l.Reasons, fmt.Sprintf("new paths explain %.0f%% of the growth's variation (below %.0f%%)", 100*l.Churn.R2, 100*th.ContradictR2))
	case l.Churn.R2 < th.SupportR2:
		l.Verdict = VerdictNotEnough
		l.Reasons = append(l.Reasons, fmt.Sprintf("ambiguous: new paths explain %.0f%% of the growth's variation, between %.0f%% (contradicts) and %.0f%% (supports)", 100*l.Churn.R2, 100*th.ContradictR2, 100*th.SupportR2))
		l.Missing = append(l.Missing, "a clearer fit (more intervals)")
	case l.ClientsCompared && l.Clients.R2+th.ClientMargin > l.ChurnOnClientSubset.R2:
		l.Verdict = VerdictNotEnough
		l.Reasons = append(l.Reasons, fmt.Sprintf("client-hours explain the growth about as well as new paths (R² %.2f vs %.2f on the same %d intervals)", l.Clients.R2, l.ChurnOnClientSubset.R2, l.ClientIntervals))
		l.Missing = append(l.Missing, "intervals where new paths and client count move apart")
	default:
		l.Verdict = VerdictSupports
		l.Reasons = append(l.Reasons, fmt.Sprintf("growth rises with new paths: %s per new path, explaining %.0f%% of the variation", formatSlope(unit, l.Churn.Slope), 100*l.Churn.R2))
		if !l.ClientsCompared {
			l.Reasons = append(l.Reasons, fmt.Sprintf("watchers not ruled out: only %d intervals with a known client count (need %d)", l.ClientIntervals, th.MinClientIntervals))
		}
	}
	if l.Verdict == VerdictContradicts && l.ClientsCompared && l.Clients.Slope > 0 && l.Clients.R2 >= th.SupportR2 {
		l.Reasons = append(l.Reasons, fmt.Sprintf("client-hours explain %.0f%% of it", 100*l.Clients.R2))
	}
	return l
}

// compareLowerBound fills the LowerBound* fields: each clean lower-bound
// interval's growth against the fit's prediction at its minimum count.
func compareLowerBound(l *Line) {
	for i := range l.Intervals {
		iv := &l.Intervals[i]
		if iv.Dropped != "" || !iv.NewPathsLowerBound {
			continue
		}
		l.LowerBoundIntervals++
		l.LowerBoundSeconds += iv.End - iv.Start
		l.LowerBoundNewPaths += iv.NewPaths
		l.LowerBoundGrowth += iv.Growth
		if !l.Churn.OK {
			continue
		}
		predicted := l.Churn.Intercept + l.Churn.Slope*iv.NewPaths
		iv.PredictedGrowth = &predicted
		l.LowerBoundPredicted += predicted
		if iv.Growth > predicted {
			l.LowerBoundAboveFit++
		} else {
			l.LowerBoundBelowFit++
		}
	}
	switch {
	case l.LowerBoundIntervals == 0:
	case !l.Churn.OK:
		l.LowerBoundNote = "no fit to compare them with"
	case l.Churn.Slope > 0:
		l.LowerBoundNote = "the slope is positive, so the prediction at a minimum count is itself a minimum: growth below it is conclusive (grew less than the fit says, whatever the true count), growth above it is not (the true count may be higher)"
	default:
		l.LowerBoundNote = "the slope is zero or negative, so the prediction at a minimum count is a maximum: growth above it is conclusive (grew more than the fit allows at any count), growth below it is not"
	}
}

// waitFootprint estimates hours until the footprint bars could be met:
// missing intervals at the observed keep rate, and missing growth at the
// observed growth rate. Spread depends on the workload and is not estimable.
func waitFootprint(l *Line, th Thresholds, in Input) {
	if l.Verdict != VerdictNotEnough {
		return
	}
	known, unknown := 0.0, false
	lt := th.Footprint
	if l.Kept < lt.MinIntervals {
		// Lower-bound intervals are not in the fit, so they count against the
		// keep rate like dropped ones.
		keepRate := 1.0
		if seen := l.Kept + l.DroppedTotal + l.LowerBoundIntervals; seen > 0 {
			keepRate = float64(l.Kept) / float64(seen)
		}
		if keepRate == 0 {
			unknown = true
		} else {
			known = math.Max(known, float64(lt.MinIntervals-l.Kept)*float64(th.BucketSeconds)/3600/keepRate)
		}
	}
	if l.TotalGrowth < lt.MinTotalGrowth {
		if l.KeptSeconds > 0 && l.TotalGrowth > 0 {
			rate := l.TotalGrowth / (float64(l.KeptSeconds) / 3600)
			known = math.Max(known, (lt.MinTotalGrowth-l.TotalGrowth)/rate)
		} else {
			unknown = true
		}
	}
	// Too little spread depends on the workload; an ambiguous fit with every
	// bar met needs more data of unknown amount. Neither can be estimated.
	barsMet := l.Kept >= lt.MinIntervals && l.NewPathsSD >= lt.MinPredictorStdDev && l.TotalGrowth >= lt.MinTotalGrowth
	if l.NewPathsSD < lt.MinPredictorStdDev || barsMet {
		unknown = true
	}
	setWait(l, known, unknown)
}

// waitStringTable estimates hours until enough record-to-record intervals
// exist, from the rate kept intervals appeared in the window. Growth, spread
// and an ambiguous fit depend on the workload and are not estimable.
func waitStringTable(l *Line, th Thresholds, in Input) {
	if l.Verdict != VerdictNotEnough {
		return
	}
	known, unknown := 0.0, false
	lt := th.StringTable
	if l.Kept < lt.MinIntervals {
		windowHours := float64(in.Now-in.Since) / 3600
		if windowHours > 0 && l.Kept > 0 {
			perHour := float64(l.Kept) / windowHours
			known = float64(lt.MinIntervals-l.Kept) / perHour
		} else {
			unknown = true
		}
	}
	if l.NewPathsSD < lt.MinPredictorStdDev || l.TotalGrowth < lt.MinTotalGrowth || l.Kept >= lt.MinIntervals {
		unknown = true
	}
	setWait(l, known, unknown)
}

func setWait(l *Line, known float64, unknown bool) {
	l.WaitKnownHours = known
	l.WaitHours = known
	if unknown {
		l.WaitHours = -1
	}
}

// combine sets the overall verdict: a line that decided wins over one that
// did not; two lines that decided differently are not enough data.
func combine(r *Report) {
	f, s := r.Footprint, r.StringTable
	r.Missing = []string{}
	switch {
	case f.Verdict != VerdictNotEnough && s.Verdict != VerdictNotEnough && f.Verdict != s.Verdict:
		r.Verdict = VerdictNotEnough
		r.Summary = fmt.Sprintf("Not enough data yet: footprint %s the hypothesis but the string table %s it.", verdictVerb(f.Verdict), verdictVerb(s.Verdict))
		r.Missing = append(r.Missing, "agreement between the footprint and string-table measures")
		r.WaitHours = -1
	case f.Verdict != VerdictNotEnough:
		r.Verdict = f.Verdict
		r.Summary = fmt.Sprintf("The data %s the hypothesis (footprint: %s).", verdictVerb(f.Verdict), strings.Join(f.Reasons, "; "))
	case s.Verdict != VerdictNotEnough:
		r.Verdict = s.Verdict
		r.Summary = fmt.Sprintf("The data %s the hypothesis (string table: %s).", verdictVerb(s.Verdict), strings.Join(s.Reasons, "; "))
	default:
		r.Verdict = VerdictNotEnough
		r.Summary = "Not enough data yet to support or contradict the hypothesis."
		for _, m := range f.Missing {
			r.Missing = append(r.Missing, "footprint: "+m)
		}
		for _, m := range s.Missing {
			r.Missing = append(r.Missing, "string table: "+m)
		}
		// The first line to become decidable decides, so the wait is the
		// shorter known estimate; unknown only when neither can be estimated.
		r.WaitHours = -1
		for _, w := range []float64{f.WaitHours, s.WaitHours} {
			if w >= 0 && (r.WaitHours < 0 || w < r.WaitHours) {
				r.WaitHours = w
			}
		}
	}
}

func verdictVerb(v string) string {
	switch v {
	case VerdictSupports:
		return "supports"
	case VerdictContradicts:
		return "contradicts"
	}
	return "cannot judge"
}

// formatGrowth prints a growth amount in the line's unit.
func formatGrowth(unit string, v float64) string {
	if unit == "bytes" {
		return humanBytesF(v)
	}
	return fmt.Sprintf("%.0f entries", v)
}

// formatSlope prints growth per new path in the line's unit.
func formatSlope(unit string, v float64) string {
	if unit == "bytes" {
		return fmt.Sprintf("%.1f bytes", v)
	}
	return fmt.Sprintf("%.3f entries", v)
}
