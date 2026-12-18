// stale.go implements `stalewatch stale`: live tracked processes that started before the
// current fseventsd instance, each with the expectation internal/classify gives its
// runtime (deaf, unknown, survives) and the verdict internal/evidence refines it to
// (confirmed deaf, expected deaf, alive, no watcher), grouped by terminal and git
// worktree so the user can walk tab by tab. Groups come in evidence.Order:
// confirmed deaf, expected deaf, unknown, alive, no watcher, expected fine.
package report

import (
	"fmt"
	"io"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/evidence"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/store"
)

// StaleSchema versions the --json shape. Fields are only ever added.
const StaleSchema = "stalewatch.stale.v1"

// StaleHint is printed (and returned in JSON) with every stale list.
const StaleHint = "These processes started before the current fseventsd instance. Confirmed deaf: has an FSEvents watcher thread and no stream registered with the current fseventsd. Expected deaf: runs on a runtime whose file watchers were observed to stop receiving events after a restart (see docs/COMPATIBILITY.md), and nothing shows otherwise; restart the ones that rely on file events. Alive: heard from the current fseventsd. No watcher: had no FSEvents thread when checked. Unknown means not measured; expected fine means observed to keep working."

// VerdictCounts counts possibly-stale processes per verdict (internal/evidence).
type VerdictCounts struct {
	ConfirmedDeaf int `json:"confirmed_deaf"`
	ExpectedDeaf  int `json:"expected_deaf"`
	Alive         int `json:"alive"`
	NoWatcher     int `json:"no_watcher"`
	Unknown       int `json:"unknown"`
	Survives      int `json:"survives"`
}

// add counts one verdict.
func (c *VerdictCounts) add(v evidence.Verdict) {
	switch v {
	case evidence.ConfirmedDeaf:
		c.ConfirmedDeaf++
	case evidence.ExpectedDeaf:
		c.ExpectedDeaf++
	case evidence.Alive:
		c.Alive++
	case evidence.NoWatcher:
		c.NoWatcher++
	case evidence.Survives:
		c.Survives++
	default:
		c.Unknown++
	}
}

// Stale is how many count as stale (confirmed plus expected deaf).
func (c VerdictCounts) Stale() int { return c.ConfirmedDeaf + c.ExpectedDeaf }

// Text renders the counts as "N confirmed deaf, N expected deaf, ...", plain
// (it is also used inside status reasons, which go into --json).
func (c VerdictCounts) Text() string { return c.Render(false) }

// Render is Text with each label coloured by paintVerdict when color is on
// (the counts stay uncoloured).
func (c VerdictCounts) Render(color bool) string {
	return fmt.Sprintf("%d %s, %d %s, %d %s, %d %s, %d %s, %d %s",
		c.ConfirmedDeaf, paintVerdict(color, evidence.ConfirmedDeaf, evidence.ConfirmedDeaf.Label()),
		c.ExpectedDeaf, paintVerdict(color, evidence.ExpectedDeaf, evidence.ExpectedDeaf.Label()),
		c.Alive, paintVerdict(color, evidence.Alive, evidence.Alive.Label()),
		c.NoWatcher, paintVerdict(color, evidence.NoWatcher, evidence.NoWatcher.Label()),
		c.Unknown, paintVerdict(color, evidence.Unknown, evidence.Unknown.Label()),
		c.Survives, paintVerdict(color, evidence.Survives, evidence.Survives.Label()))
}

// paintVerdict colours text that names verdict v: confirmed deaf red, expected
// deaf yellow, alive and expected fine green, no watcher and unknown dim.
// Anything else (started after restart) stays plain.
func paintVerdict(color bool, v evidence.Verdict, text string) string {
	switch v {
	case evidence.ConfirmedDeaf:
		return format.Red(color, text)
	case evidence.ExpectedDeaf:
		return format.Yellow(color, text)
	case evidence.Alive, evidence.Survives:
		return format.Green(color, text)
	case evidence.NoWatcher, evidence.Unknown:
		return format.Dim(color, text)
	}
	return text
}

// StaleReport is the `stalewatch stale` result and its JSON shape.
type StaleReport struct {
	Schema             string `json:"schema"`
	GeneratedAt        string `json:"generated_at"`
	FseventsdPID       int    `json:"fseventsd_pid"`
	FseventsdStartedAt string `json:"fseventsd_started_at"`
	Count              int    `json:"count"`
	// DeafCount, UnknownCount and SurvivesCount split Count by the runtime's
	// expectation alone (internal/classify).
	DeafCount     int `json:"expected_deaf_count"`
	UnknownCount  int `json:"expected_unknown_count"`
	SurvivesCount int `json:"expected_survives_count"`
	// Verdicts splits Count by verdict; StaleCount is the part that counts as
	// stale (confirmed plus expected deaf).
	Verdicts   VerdictCounts `json:"verdict_counts"`
	StaleCount int           `json:"stale_count"`
	Groups     []Group       `json:"groups"`
	Hint       string        `json:"hint"`
}

// BuildStale lists possibly-stale live processes, grouped per verdict and then
// by terminal and worktree, start time order inside.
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
		r.Verdicts.add(evidence.Verdict(p.Verdict))
	}
	r.Count = len(stale)
	r.StaleCount = r.Verdicts.Stale()
	r.Groups = GroupByVerdict(stale)
	return r, nil
}

// GroupByVerdict groups processes by (tty, worktree) separately for each
// verdict, in evidence.Order; input order (start time) is kept inside each.
// Shared with AffectedNow. A process with an unrecognised verdict joins the
// unknown groups.
func GroupByVerdict(list []TrackedProcess) []Group {
	known := map[evidence.Verdict]bool{}
	for _, v := range evidence.Order {
		known[v] = true
	}
	out := []Group{}
	for _, v := range evidence.Order {
		var subset []TrackedProcess
		for _, p := range list {
			pv := evidence.Verdict(p.Verdict)
			if pv == v || (v == evidence.Unknown && !known[pv]) {
				subset = append(subset, p)
			}
		}
		for _, g := range GroupProcesses(subset) {
			g.Verdict = string(v)
			g.Expectation = g.Processes[0].Expectation
			out = append(out, g)
		}
	}
	return out
}

// RenderStale prints the counts, the grouped list and, once per runtime, the
// evidence behind its expectation. color turns on the verdict-label colours
// (format.ColorEnabled decides it in cmd/stalewatch).
func RenderStale(w io.Writer, r StaleReport, color bool) {
	fmt.Fprintf(w, "fseventsd pid %d started %s. %d tracked processes started before it, %d count as stale: %s.\n",
		r.FseventsdPID, shortTime(r.FseventsdStartedAt), r.Count, r.StaleCount, r.Verdicts.Render(color))
	if r.Count == 0 {
		return
	}
	fmt.Fprintf(w, "hint: %s\n", r.Hint)
	RenderGroups(w, r.Groups, color)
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
// Each process line shows its expectation and runtime; the lines under it say how
// the runtime was detected and what the verdict rests on. color colours the
// bracketed verdict header ("[confirmed deaf]"); restart passes false.
func RenderGroups(w io.Writer, groups []Group, color bool) {
	for _, g := range groups {
		wt := g.Worktree
		if wt == "" {
			wt = "(no git worktree)"
		} else {
			wt = format.ShortPath(wt)
		}
		if g.Verdict != "" {
			v := evidence.Verdict(g.Verdict)
			fmt.Fprintf(w, "\n%s [tty %s] %s\n", paintVerdict(color, v, "["+v.Label()+"]"), g.TTY, wt)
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
			if p.VerdictEvidence != "" {
				fmt.Fprintf(w, "          evidence: %s\n", p.VerdictEvidence)
			}
		}
	}
}

func truncateName(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "~"
}
