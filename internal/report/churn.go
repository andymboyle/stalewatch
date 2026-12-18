// churn.go implements `stalewatch churn`: which directories created the most new
// paths in a window (whether that relates to fseventsd's memory growth is not
// known; see internal/leak), with a
// per-bucket breakdown by heavy subtree, the system-wide total, coverage (gaps,
// lower-bound intervals where events were lost, truncated intervals whose
// attribution was folded into the "(other)" bucket), and fseventsd's memory and string_table_count change
// over the same window. That last part is shown as correlation only: stalewatch
// cannot see which paths fseventsd keeps, only what it was sent.
//
// BuildChurn reads only the store plus the Live snapshot (no FSEvents), so tests
// feed it a temp database. Buckets come from the daemon's churn stream; see
// internal/churn for how paths are attributed.
package report

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/churn"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/store"
)

// ChurnSchema versions the --json shape.
const ChurnSchema = "stalewatch.churn.v1"

// ChurnReport is the `stalewatch churn` result and its JSON shape.
type ChurnReport struct {
	Schema       string             `json:"schema"`
	GeneratedAt  string             `json:"generated_at"`
	WindowStart  string             `json:"window_start"`
	WindowSecs   int64              `json:"window_seconds"`
	Coverage     store.ChurnSummary `json:"coverage"`
	LowerBound   bool               `json:"counts_are_lower_bound"`
	Gaps         []store.ChurnGap   `json:"gaps"`
	Total        ChurnTotals        `json:"total"`
	Buckets      []ChurnBucket      `json:"buckets"`
	OtherBuckets int                `json:"other_bucket_count"`
	Correlation  ChurnCorrelation   `json:"correlation"`
	Advisory     []string           `json:"advisory"`
}

// ChurnTotals are system-wide sums over all buckets.
type ChurnTotals struct {
	Created      int64 `json:"created"`
	Removed      int64 `json:"removed"`
	Renamed      int64 `json:"renamed"`
	Modified     int64 `json:"modified"`
	NewWorktrees int64 `json:"new_worktrees"`
}

// ChurnBucket is one bucket with its heavy-subtree breakdown (largest first;
// subtree "" is "not inside a heavy subtree").
type ChurnBucket struct {
	Bucket     string           `json:"bucket"`
	IsWorktree bool             `json:"is_worktree"`
	Total      ChurnTotals      `json:"total"`
	Subtrees   []store.ChurnRow `json:"subtrees"`
	ShareOfNew float64          `json:"share_of_created"`
}

// ChurnCorrelation is fseventsd's own growth over the window, for the current
// instance only (a restart resets both numbers). Nil fields mean no data.
type ChurnCorrelation struct {
	Note                  string `json:"note"`
	FseventsdPID          int    `json:"fseventsd_pid"`
	RestartsInWindow      int    `json:"restarts_in_window"`
	MemoryFromBytes       *int64 `json:"memory_from_bytes"`
	MemoryToBytes         *int64 `json:"memory_to_bytes"`
	StringTableFrom       *int64 `json:"string_table_from"`
	StringTableTo         *int64 `json:"string_table_to"`
	StringTableFromLogged string `json:"string_table_from_logged_at"`
	StringTableToLogged   string `json:"string_table_to_logged_at"`
}

// CorrelationNote is printed and returned with the correlation numbers.
const CorrelationNote = "correlation, not proof: these are fseventsd's own numbers over the same window; stalewatch cannot see which paths fseventsd retains"

// BuildChurn assembles the report for the window [now-since, now], keeping the
// top N buckets by created paths.
func BuildChurn(st *store.Store, live Live, since time.Duration, top int) (ChurnReport, error) {
	start := live.Now.Add(-since)
	r := ChurnReport{Schema: ChurnSchema, GeneratedAt: live.Now.Format(time.RFC3339), WindowStart: start.Format(time.RFC3339),
		WindowSecs: int64(since.Seconds()), Buckets: []ChurnBucket{}, Advisory: []string{}}
	var err error
	if r.Coverage, err = st.ChurnSummarySince(start.Unix()); err != nil {
		return r, err
	}
	r.LowerBound = r.Coverage.OverflowedIntervals > 0
	if r.Gaps, err = st.ChurnGapsSince(start.Unix()); err != nil {
		return r, err
	}
	rows, err := st.ChurnRowsSince(start.Unix())
	if err != nil {
		return r, err
	}

	byBucket := map[string]*ChurnBucket{}
	var order []string
	for _, row := range rows {
		b, ok := byBucket[row.Bucket]
		if !ok {
			b = &ChurnBucket{Bucket: row.Bucket, Subtrees: []store.ChurnRow{}}
			byBucket[row.Bucket] = b
			order = append(order, row.Bucket)
		}
		b.IsWorktree = b.IsWorktree || row.IsWorktree
		addTotals(&b.Total, row)
		b.Subtrees = append(b.Subtrees, row)
		addTotals(&r.Total, row)
	}
	var all []ChurnBucket
	for _, name := range order {
		b := byBucket[name]
		if r.Total.Created > 0 {
			b.ShareOfNew = float64(b.Total.Created) / float64(r.Total.Created)
		}
		all = append(all, *b)
	}
	sort.SliceStable(all, func(i, j int) bool {
		if all[i].Total.Created != all[j].Total.Created {
			return all[i].Total.Created > all[j].Total.Created
		}
		return all[i].Bucket < all[j].Bucket
	})
	if top > 0 && len(all) > top {
		r.OtherBuckets = len(all) - top
		all = all[:top]
	}
	if all != nil {
		r.Buckets = all
	}
	r.Advisory = churnAdvisory(rows, r.Total)

	if r.Correlation, err = buildCorrelation(st, live, start); err != nil {
		return r, err
	}
	return r, nil
}

func addTotals(t *ChurnTotals, row store.ChurnRow) {
	t.Created += row.Created
	t.Removed += row.Removed
	t.Renamed += row.Renamed
	t.Modified += row.Modified
	t.NewWorktrees += row.NewWorktrees
}

// churnAdvisory states facts when one heavy subtree dominates the new paths
// (at least half of them). No advice: only what was counted.
func churnAdvisory(rows []store.ChurnRow, total ChurnTotals) []string {
	out := []string{}
	if total.Created == 0 {
		return out
	}
	created := map[string]int64{}
	buckets := map[string]map[string]bool{}
	worktrees := map[string]map[string]bool{}
	for _, row := range rows {
		if row.Subtree == "" || row.Created == 0 {
			continue
		}
		created[row.Subtree] += row.Created
		if buckets[row.Subtree] == nil {
			buckets[row.Subtree], worktrees[row.Subtree] = map[string]bool{}, map[string]bool{}
		}
		buckets[row.Subtree][row.Bucket] = true
		if row.IsWorktree {
			worktrees[row.Subtree][row.Bucket] = true
		}
	}
	best, bestN := "", int64(0)
	for name, n := range created {
		if n > bestN || (n == bestN && name < best) {
			best, bestN = name, n
		}
	}
	if best != "" && bestN*2 >= total.Created {
		out = append(out, fmt.Sprintf("%d of %d new paths (%.0f%%) were inside %s directories, in %d buckets (%d of them git worktrees).",
			bestN, total.Created, 100*float64(bestN)/float64(total.Created), best, len(buckets[best]), len(worktrees[best])))
	}
	if total.NewWorktrees > 0 {
		out = append(out, fmt.Sprintf("%d git worktrees or clones were created in this window.", total.NewWorktrees))
	}
	return out
}

// buildCorrelation reads the live instance's memory and string_table_count at
// the start and end of the window.
func buildCorrelation(st *store.Store, live Live, start time.Time) (ChurnCorrelation, error) {
	c := ChurnCorrelation{Note: CorrelationNote, FseventsdPID: live.Instance.PID}
	instances, err := st.Instances()
	if err != nil {
		return c, err
	}
	var currentID int64
	for _, i := range instances {
		if i.PID == live.Instance.PID && i.StartedAt == live.Instance.StartedAt.Unix() {
			currentID = i.ID
		}
		if i.RestartSource != "" && i.StartedAt >= start.Unix() {
			c.RestartsInWindow++
		}
	}
	if currentID != 0 {
		first, last, err := st.MemoryRange(currentID, start.Unix())
		if err != nil {
			return c, err
		}
		if first != nil && last != nil {
			c.MemoryFromBytes, c.MemoryToBytes = &first.FootprintBytes, &last.FootprintBytes
		}
	}
	states, err := st.GlobalStatesSince(start.UnixMilli())
	if err != nil {
		return c, err
	}
	var mine []store.GlobalState
	for _, g := range states {
		if g.DaemonPID == live.Instance.PID && g.LoggedAtMs >= live.Instance.StartedAt.UnixMilli() {
			mine = append(mine, g)
		}
	}
	if len(mine) > 0 {
		first, last := mine[0], mine[len(mine)-1]
		c.StringTableFrom, c.StringTableTo = &first.StringTableCount, &last.StringTableCount
		c.StringTableFromLogged = time.UnixMilli(first.LoggedAtMs).Format(time.RFC3339)
		c.StringTableToLogged = time.UnixMilli(last.LoggedAtMs).Format(time.RFC3339)
	}
	return c, nil
}

// RenderChurn prints the human report.
func RenderChurn(w io.Writer, r ChurnReport) {
	cov := r.Coverage
	fmt.Fprintf(w, "churn since %s (%s window)\n", shortTime(r.WindowStart), format.HumanDuration(time.Duration(r.WindowSecs)*time.Second))
	if cov.Intervals == 0 {
		fmt.Fprintln(w, "no churn intervals recorded in this window (is churn.enabled on and the daemon running? intervals are stored every churn.interval_seconds)")
		return
	}
	fmt.Fprintf(w, "coverage    %d intervals, %s observed, %d events (%d excluded)\n", cov.Intervals,
		format.HumanDuration(time.Duration(cov.CoveredSeconds)*time.Second), cov.Events, cov.Excluded)
	if r.LowerBound {
		fmt.Fprintf(w, "            LOWER BOUND in %d intervals: events were lost, so counts are a lower bound (queue dropped %d, FSEvents must-scan/dropped %d in watched paths",
			cov.OverflowedIntervals, cov.QueueDropped, cov.MustScan)
		if cov.UserDropped > 0 || cov.KernelDropped > 0 {
			fmt.Fprintf(w, "; user-dropped %d, kernel-dropped %d", cov.UserDropped, cov.KernelDropped)
		}
		fmt.Fprintln(w, ")")
	}
	if cov.TruncatedIntervals > 0 {
		fmt.Fprintf(w, "            truncated in %d intervals: past churn.max_buckets new directories are counted under (other); totals are exact\n", cov.TruncatedIntervals)
	}
	for _, g := range r.Gaps {
		fmt.Fprintf(w, "gap         %s .. %s (%s): %s\n", format.LocalTime(g.StartedAt), format.LocalTime(g.EndedAt),
			format.HumanDuration(time.Duration(g.EndedAt-g.StartedAt)*time.Second), g.Reason)
	}
	t := r.Total
	fmt.Fprintf(w, "total       %d new paths, %d removed, %d renamed, %d modified\n\n", t.Created, t.Removed, t.Renamed, t.Modified)

	fmt.Fprintf(w, "%10s %6s  %s\n", "new paths", "share", "bucket (subtree breakdown)")
	for _, b := range r.Buckets {
		// The catch-all bucket has no directory and no useful breakdown.
		if churn.IsCatchAllBucket(b.Bucket) {
			fmt.Fprintf(w, "%10d %5.1f%%  %s [directories past churn.max_buckets]\n", b.Total.Created, 100*b.ShareOfNew, churn.OtherBucket)
			continue
		}
		kind := "dir"
		if b.IsWorktree {
			kind = "worktree"
		}
		fmt.Fprintf(w, "%10d %5.1f%%  %s [%s]\n", b.Total.Created, 100*b.ShareOfNew, format.ShortPath(b.Bucket), kind)
		var parts []string
		for _, s := range b.Subtrees {
			if s.Created == 0 && s.Removed == 0 {
				continue
			}
			name := s.Subtree
			if name == "" {
				name = "(other)"
			}
			parts = append(parts, fmt.Sprintf("%s +%d/-%d", name, s.Created, s.Removed))
			if len(parts) == 5 {
				break
			}
		}
		if len(parts) > 0 {
			fmt.Fprintf(w, "%18s %s\n", "", strings.Join(parts, ", "))
		}
	}
	if r.OtherBuckets > 0 {
		fmt.Fprintf(w, "%18s ... and %d more buckets (--top N)\n", "", r.OtherBuckets)
	}

	c := r.Correlation
	fmt.Fprintf(w, "\nfseventsd pid %d over the same window (%s):\n", c.FseventsdPID, c.Note)
	if c.RestartsInWindow > 0 {
		fmt.Fprintf(w, "  %d restarts in this window; figures below cover the current instance only\n", c.RestartsInWindow)
	}
	if c.MemoryFromBytes != nil {
		fmt.Fprintf(w, "  memory footprint      %s -> %s\n", format.HumanBytes(*c.MemoryFromBytes), format.HumanBytes(*c.MemoryToBytes))
	} else {
		fmt.Fprintln(w, "  memory footprint      no samples for the current instance in this window")
	}
	if c.StringTableFrom != nil {
		fmt.Fprintf(w, "  string_table_count    %d -> %d (records %s .. %s)\n", *c.StringTableFrom, *c.StringTableTo, shortTime(c.StringTableFromLogged), shortTime(c.StringTableToLogged))
	} else {
		fmt.Fprintln(w, "  string_table_count    no state records from the current instance in this window")
	}
	for _, a := range r.Advisory {
		fmt.Fprintf(w, "\nnote: %s", a)
	}
	if len(r.Advisory) > 0 {
		fmt.Fprintln(w)
	}
}

// TopChurnSource returns the bucket with the most new paths since `since` and
// its count ("" when none), for the one-line summary in `stalewatch status`.
// The catch-all "(other)" bucket counts toward the total but is never the top
// source (it is not a directory).
func TopChurnSource(st *store.Store, since int64) (string, int64, int64, error) {
	rows, err := st.ChurnRowsSince(since)
	if err != nil {
		return "", 0, 0, err
	}
	perBucket := map[string]int64{}
	var total int64
	for _, r := range rows {
		total += r.Created
		if churn.IsCatchAllBucket(r.Bucket) {
			continue
		}
		perBucket[r.Bucket] += r.Created
	}
	best, bestN := "", int64(0)
	for b, n := range perBucket {
		if n > bestN || (n == bestN && b < best) {
			best, bestN = b, n
		}
	}
	return best, bestN, total, nil
}
