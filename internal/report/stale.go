// stale.go implements `stalewatch stale`: live tracked processes that started before the
// current fseventsd instance, each with the expectation internal/classify gives its
// runtime (deaf, unknown, survives), grouped by terminal and git worktree so the user can
// walk tab by tab. Processes expected deaf come first, then unknown, then those
// whose runtime was observed to survive a restart.
package report

import (
	"fmt"
	"io"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/store"
)

// StaleSchema versions the --json shape. Fields are only ever added.
const StaleSchema = "stalewatch.stale.v1"

// StaleHint is printed (and returned in JSON) with every stale list.
const StaleHint = "These processes started before the current fseventsd instance. Those expected deaf run on a runtime whose file watchers were observed to stop receiving events after a restart (see docs/COMPATIBILITY.md); restart the ones that rely on file events. Unknown means not measured; survives means observed to keep working."

// StaleReport is the `stalewatch stale` result and its JSON shape.
type StaleReport struct {
	Schema             string  `json:"schema"`
	GeneratedAt        string  `json:"generated_at"`
	FseventsdPID       int     `json:"fseventsd_pid"`
	FseventsdStartedAt string  `json:"fseventsd_started_at"`
	Count              int     `json:"count"`
	DeafCount          int     `json:"expected_deaf_count"`
	UnknownCount       int     `json:"expected_unknown_count"`
	SurvivesCount      int     `json:"expected_survives_count"`
	Groups             []Group `json:"groups"`
	Hint               string  `json:"hint"`
}

// BuildStale lists possibly-stale live processes, grouped per expectation (deaf,
// unknown, survives) and then by terminal and worktree, start time order inside.
func BuildStale(st *store.Store, live Live) (StaleReport, error) {
	r := StaleReport{Schema: StaleSchema, GeneratedAt: live.Now.Format(time.RFC3339), FseventsdPID: live.Instance.PID,
		FseventsdStartedAt: live.Instance.StartedAt.Format(time.RFC3339), Groups: []Group{}, Hint: StaleHint}
	tracked, err := LiveTracked(st, live)
	if err != nil {
		return r, err
	}
	var stale []TrackedProcess
	for _, p := range tracked {
		if !p.PossiblyStale {
			continue
		}
		stale = append(stale, p)
		switch classify.Expectation(p.Expectation) {
		case classify.Deaf:
			r.DeafCount++
		case classify.Survives:
			r.SurvivesCount++
		default:
			r.UnknownCount++
		}
	}
	r.Count = len(stale)
	r.Groups = GroupByExpectation(stale)
	return r, nil
}

// GroupByExpectation groups processes by (tty, worktree) separately for each
// expectation, deaf groups first, then unknown, then survives; input order (start
// time) is kept inside each. Shared with AffectedNow.
func GroupByExpectation(list []TrackedProcess) []Group {
	out := []Group{}
	for _, e := range []classify.Expectation{classify.Deaf, classify.Unknown, classify.Survives} {
		var subset []TrackedProcess
		for _, p := range list {
			pe := classify.Expectation(p.Expectation)
			if pe == e || (e == classify.Unknown && pe != classify.Deaf && pe != classify.Survives) {
				subset = append(subset, p)
			}
		}
		for _, g := range GroupProcesses(subset) {
			g.Expectation = string(e)
			out = append(out, g)
		}
	}
	return out
}

// RenderStale prints the counts, the grouped list and, once per runtime, the
// evidence behind its expectation.
func RenderStale(w io.Writer, r StaleReport) {
	fmt.Fprintf(w, "fseventsd pid %d started %s. %d tracked processes started before it: %d expected deaf, %d unknown, %d expected fine.\n",
		r.FseventsdPID, shortTime(r.FseventsdStartedAt), r.Count, r.DeafCount, r.UnknownCount, r.SurvivesCount)
	if r.Count == 0 {
		return
	}
	fmt.Fprintf(w, "hint: %s\n", r.Hint)
	RenderGroups(w, r.Groups)
	fmt.Fprintln(w, "\nevidence by runtime:")
	// One line per runtime and expectation: a runtime can carry two (a Go binary
	// that uses FSEvents is unknown, other Go binaries survive).
	seen := map[string]bool{}
	for _, g := range r.Groups {
		for _, p := range g.Processes {
			key := p.Runtime + "/" + p.Expectation
			if seen[key] {
				continue
			}
			seen[key] = true
			fmt.Fprintf(w, "  %-7s %-8s %s\n", p.Runtime, p.Expectation, p.ExpectationEvidence)
		}
	}
}

// RenderGroups prints process groups; shared by `stalewatch stale` and `stalewatch restart`.
// Each process line shows its expectation and runtime; the line under it says how
// the runtime was detected.
func RenderGroups(w io.Writer, groups []Group) {
	for _, g := range groups {
		wt := g.Worktree
		if wt == "" {
			wt = "(no git worktree)"
		} else {
			wt = format.ShortPath(wt)
		}
		if g.Expectation != "" {
			fmt.Fprintf(w, "\n[expected %s] [tty %s] %s\n", g.Expectation, g.TTY, wt)
		} else {
			fmt.Fprintf(w, "\n[tty %s] %s\n", g.TTY, wt)
		}
		for _, p := range g.Processes {
			cmd := p.Cmdline
			if len(cmd) > 80 {
				cmd = cmd[:80] + "..."
			}
			fmt.Fprintf(w, "  %6d  %-14s %-8s %-6s age %-7s %s\n", p.PID, truncateName(p.Name, 14), p.Expectation, p.Runtime,
				format.HumanDuration(time.Duration(p.AgeSeconds)*time.Second), cmd)
			fmt.Fprintf(w, "          runtime: %s\n", p.RuntimeSignal)
		}
	}
}

func truncateName(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "~"
}
