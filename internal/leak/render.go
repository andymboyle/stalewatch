// render.go prints the human `stalewatch leak` report and holds the command's
// --help summary. The JSON output is the Report struct itself.
package leak

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/format"
)

// HelpSummary is the --help text: what is tested, how, the verdict rules and
// the limits.
const HelpSummary = `Test the leak hypothesis from stalewatch's own data: fseventsd's memory footprint and
string table grow with the number of NEW paths created, not with the number of watchers.

Method: within each fseventsd instance (never across a restart), hourly intervals between
memory samples (footprint) and intervals between consecutive state records (string table).
Per interval: new paths counted by churn, growth, client count where a state record exists.
Least-squares fits of growth against new paths, and against client-hours as the competing
explanation. Intervals touching a restart, daemon downtime, a churn gap, an overflowed churn
interval or under 90% churn coverage are dropped and counted.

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

// Render prints the human report.
func Render(w io.Writer, r Report) {
	fmt.Fprintf(w, "hypothesis  %s\n", r.Hypothesis)
	start, _ := time.Parse(time.RFC3339, r.WindowStart)
	fmt.Fprintf(w, "window      since %s (%s); %d fseventsd instances with memory samples\n",
		format.LocalTime(start.Unix()), format.HumanDuration(time.Duration(r.WindowSecs)*time.Second), r.Instances)
	renderLine(w, "footprint", "memory footprint from top", r.Footprint)
	renderLine(w, "string table", "string_table_count from fseventsd's state records", r.StringTable)
	if r.UnattributedStates > 0 {
		fmt.Fprintf(w, "            %d state records in the window came from fseventsd instances stalewatch never sampled (logged before it ran); not usable\n", r.UnattributedStates)
	}

	fmt.Fprintf(w, "\nverdict     %s\n", verdictLabel(r.Verdict))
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
func renderLine(w io.Writer, title, source string, l Line) {
	fmt.Fprintf(w, "\n%s (%s; %s)\n", title, source, l.IntervalRule)
	if len(l.Intervals) == 0 && l.InProgress == 0 {
		fmt.Fprintln(w, "  intervals   none yet")
		fmt.Fprintf(w, "  result      %s\n", verdictLabel(l.Verdict))
		renderMissing(w, l)
		return
	}
	fmt.Fprintf(w, "  intervals   %d kept covering %s; %d dropped%s", l.Kept,
		format.HumanDuration(time.Duration(l.KeptSeconds)*time.Second), l.DroppedTotal, dropText(l.Dropped))
	if l.InProgress > 0 {
		fmt.Fprintf(w, "; %d in progress", l.InProgress)
	}
	fmt.Fprintln(w)
	if l.Kept == 0 {
		fmt.Fprintf(w, "  result      %s\n", verdictLabel(l.Verdict))
		renderMissing(w, l)
		return
	}
	fmt.Fprintf(w, "  new paths   %.0f in kept intervals (standard deviation %.0f per interval)\n", l.TotalNewPaths, l.NewPathsSD)
	fmt.Fprintf(w, "  growth      %s in kept intervals\n", signed(formatGrowth(l.Unit, l.TotalGrowth)))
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
	fmt.Fprintf(w, "  result      %s\n", verdictLabel(l.Verdict))
	for _, reason := range l.Reasons {
		fmt.Fprintf(w, "              %s\n", reason)
	}
	renderMissing(w, l)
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

func verdictLabel(v string) string {
	switch v {
	case VerdictSupports:
		return "SUPPORTS the hypothesis"
	case VerdictContradicts:
		return "CONTRADICTS the hypothesis"
	}
	return "NOT ENOUGH DATA YET"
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
