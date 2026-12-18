// render.go prints the human `stalewatch leak` report and holds the command's
// --help summary. The JSON output is the Report struct itself.
package leak

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/format"
)

// HelpSummary is the --help text: what is tested, how, the verdict rules and
// the limits.
const HelpSummary = `Test one hypothesis about fseventsd's memory growth from stalewatch's own data: the
footprint and string table grow with the number of NEW paths created, not with the number
of watchers. The cause of the growth is not known; this is a hypothesis under test.

Method: within each fseventsd instance (never across a restart), hourly intervals between
memory samples (footprint) and intervals between consecutive state records (string table).
Per interval: new paths counted by churn, growth, client count where a state record exists.
Least-squares fits of growth against new paths, and against client-hours as the competing
explanation. Intervals touching a restart, daemon downtime, a churn gap or under 90% churn
coverage are dropped and counted. Intervals whose new-path count is a lower bound (FSEvents
coalesced or dropped events) stay out of the fit and are listed with their growth against
the fit's prediction at their minimum count.

Verdicts (each measure, then combined):
  not enough data yet  footprint: fewer than 24 kept intervals, new paths per interval with a
                       standard deviation under 5000, or under 64 MiB of growth; string table:
                       fewer than 6 intervals, the same spread, or under 100000 entries of
                       growth; or a fit between the two bars below; or watchers fit as well
  contradicts          slope <= 0, or new paths explain under 10% of the growth's variance (R²)
  supports             slope > 0, R² >= 0.5, and, when 6+ intervals have a client count,
                       new paths beat client-hours by at least 0.1 R²

Limits: churn sees only the watched roots, fseventsd the whole volume; churn counts creation
events, not distinct never-seen paths; top's footprint is coarse; string-table records arrive
only when fseventsd logs them; correlation is not proof.`

// Render prints the human report. color colours the verdict words (SUPPORTS
// green, CONTRADICTS red, NOT ENOUGH DATA YET yellow) in the result and
// verdict lines.
func Render(w io.Writer, r Report, color bool) {
	fmt.Fprintf(w, "hypothesis  %s\n", r.Hypothesis)
	start, _ := time.Parse(time.RFC3339, r.WindowStart)
	fmt.Fprintf(w, "window      since %s (%s); %d fseventsd instances with memory samples\n",
		format.LocalTime(start.Unix()), format.HumanDuration(time.Duration(r.WindowSecs)*time.Second), r.Instances)
	if c := r.Current; c != nil {
		fmt.Fprintf(w, "instance    fseventsd pid %d up %s; footprint %s -> %s since its first sample (%s, %s per day)\n",
			c.PID, format.HumanDuration(time.Duration(c.UptimeSeconds)*time.Second), format.HumanBytes(c.FirstFootprint),
			format.HumanBytes(c.LastFootprint), signed(format.HumanBytes(c.GrowthBytes)), signed(humanBytesF(c.GrowthPerDayBytes)))
	}
	renderLine(w, "footprint", "memory footprint from top", r.Footprint, color)
	renderLine(w, "string table", "string_table_count from fseventsd's state records", r.StringTable, color)
	if r.UnattributedStates > 0 {
		fmt.Fprintf(w, "            %d state records in the window came from fseventsd instances stalewatch never sampled (logged before it ran); not usable\n", r.UnattributedStates)
	}

	fmt.Fprintf(w, "\nverdict     %s\n", verdictLabel(r.Verdict, color))
	fmt.Fprintf(w, "            %s\n", r.Summary)
	if r.Verdict == VerdictNotEnough {
		// The per-measure "missing" lines above say what is missing; this
		// says roughly how long until a verdict is possible.
		fmt.Fprintf(w, "            when: %s\n", waitText(r.WaitHours, r.Footprint, r.StringTable))
	}

	fmt.Fprintln(w, "\nlimits")
	for _, l := range r.Limits {
		fmt.Fprintf(w, "  - %s\n", l)
	}
}

// renderLine prints one measure's block.
func renderLine(w io.Writer, title, source string, l Line, color bool) {
	fmt.Fprintf(w, "\n%s (%s; %s)\n", title, source, l.IntervalRule)
	if len(l.Intervals) == 0 && l.InProgress == 0 {
		fmt.Fprintln(w, "  intervals   none yet")
		fmt.Fprintf(w, "  result      %s\n", verdictLabel(l.Verdict, color))
		renderMissing(w, l)
		return
	}
	fmt.Fprintf(w, "  intervals   %d exact covering %s; %d lower bound; %d dropped%s", l.Kept,
		format.HumanDuration(time.Duration(l.KeptSeconds)*time.Second), l.LowerBoundIntervals, l.DroppedTotal, dropText(l.Dropped))
	if l.InProgress > 0 {
		fmt.Fprintf(w, "; %d in progress", l.InProgress)
	}
	fmt.Fprintln(w)
	if l.Kept == 0 {
		renderLowerBound(w, l)
		fmt.Fprintf(w, "  result      %s\n", verdictLabel(l.Verdict, color))
		renderMissing(w, l)
		return
	}
	fmt.Fprintf(w, "  new paths   %.0f in exact intervals (standard deviation %.0f per interval)\n", l.TotalNewPaths, l.NewPathsSD)
	fmt.Fprintf(w, "  growth      %s in exact intervals\n", signed(formatGrowth(l.Unit, l.TotalGrowth)))
	if l.Churn.OK {
		fmt.Fprintf(w, "  vs paths    %s per new path, intercept %s per interval, R² %.2f (n %d)\n",
			signed(formatSlope(l.Unit, l.Churn.Slope)), signed(formatGrowth(l.Unit, l.Churn.Intercept)), l.Churn.R2, l.Churn.N)
	} else {
		fmt.Fprintf(w, "  vs paths    no fit (needs 2+ intervals with different new-path counts; have %d)\n", l.Churn.N)
	}
	if l.ClientsCompared {
		fmt.Fprintf(w, "  vs clients  on the %d intervals with a client count: client-hours R² %.2f, new paths R² %.2f\n",
			l.ClientIntervals, l.Clients.R2, l.ChurnOnClientSubset.R2)
	} else {
		fmt.Fprintf(w, "  vs clients  not compared: %d kept intervals with a known client count (need %d)\n",
			l.ClientIntervals, DefaultThresholds().MinClientIntervals)
	}
	renderLowerBound(w, l)
	fmt.Fprintf(w, "  result      %s\n", verdictLabel(l.Verdict, color))
	for _, reason := range l.Reasons {
		fmt.Fprintf(w, "              %s\n", reason)
	}
	renderMissing(w, l)
}

// maxLowerBoundRows is how many lower-bound intervals the human report lists
// (largest minimum counts first); --json has all of them.
const maxLowerBoundRows = 8

// renderLowerBound prints the lower-bound intervals: totals, how many grew
// above or below the fit's prediction at their minimum count, which side is
// conclusive, and the largest ones individually.
func renderLowerBound(w io.Writer, l Line) {
	if l.LowerBoundIntervals == 0 {
		return
	}
	fmt.Fprintf(w, "  lower bnd   %d intervals (%s) not in the fit: >= %.0f new paths, growth %s",
		l.LowerBoundIntervals, format.HumanDuration(time.Duration(l.LowerBoundSeconds)*time.Second), l.LowerBoundNewPaths,
		signed(formatGrowth(l.Unit, l.LowerBoundGrowth)))
	if l.Churn.OK {
		fmt.Fprintf(w, ", fit predicts %s at those minimums; %d grew more, %d grew less", signed(formatGrowth(l.Unit, l.LowerBoundPredicted)),
			l.LowerBoundAboveFit, l.LowerBoundBelowFit)
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "              %s\n", l.LowerBoundNote)
	var rows []Interval
	for _, iv := range l.Intervals {
		if iv.Dropped == "" && iv.NewPathsLowerBound {
			rows = append(rows, iv)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].NewPaths > rows[j].NewPaths })
	for i, iv := range rows {
		if i == maxLowerBoundRows {
			fmt.Fprintf(w, "              ... and %d more (--json)\n", len(rows)-maxLowerBoundRows)
			break
		}
		pred := ""
		if iv.PredictedGrowth != nil {
			pred = ", fit " + signed(formatGrowth(l.Unit, *iv.PredictedGrowth))
		}
		fmt.Fprintf(w, "              %s  >= %8.0f new paths  growth %s%s\n", format.LocalTime(iv.Start), iv.NewPaths,
			signed(formatGrowth(l.Unit, iv.Growth)), pred)
	}
}

func renderMissing(w io.Writer, l Line) {
	for _, m := range l.Missing {
		fmt.Fprintf(w, "              missing: %s\n", m)
	}
}

// dropText lists drop counts by reason, e.g. " (2 fseventsd_restart, 1 churn_gap)".
func dropText(dropped map[string]int) string {
	var parts []string
	for _, reason := range dropOrder {
		if n := dropped[reason]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, reason))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

// waitText phrases the overall wait estimate.
func waitText(hours float64, f, s Line) string {
	if hours >= 0 {
		return fmt.Sprintf("about %s more at the current rates, if the gaps and workload stay similar", humanHours(hours))
	}
	// Neither line is fully estimable; give the known lower bound if any.
	lower := 0.0
	for _, l := range []Line{f, s} {
		if l.Verdict == VerdictNotEnough && l.WaitKnownHours > lower {
			lower = l.WaitKnownHours
		}
	}
	if lower > 0 {
		return fmt.Sprintf("at least %s more; the rest (spread of new paths, string-table records) depends on your workload and on when fseventsd logs", humanHours(lower))
	}
	return "cannot be estimated yet: it depends on your workload (busy and quiet hours) and on when fseventsd logs state records"
}

func humanHours(h float64) string {
	return format.HumanDuration(time.Duration(h * float64(time.Hour)))
}

// verdictLabel words a verdict; only the capitalised verdict word is coloured.
func verdictLabel(v string, color bool) string {
	switch v {
	case VerdictSupports:
		return format.Green(color, "SUPPORTS") + " the hypothesis"
	case VerdictContradicts:
		return format.Red(color, "CONTRADICTS") + " the hypothesis"
	}
	return format.Yellow(color, "NOT ENOUGH DATA YET")
}

// signed prefixes a non-negative amount with "+".
func signed(s string) string {
	if strings.HasPrefix(s, "-") {
		return s
	}
	return "+" + s
}

// humanBytesF formats a float byte amount with binary units.
func humanBytesF(v float64) string {
	return format.HumanBytes(int64(v))
}
