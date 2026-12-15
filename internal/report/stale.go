// stale.go implements `stalewatch stale`: live tracked processes that started before the
// current fseventsd instance, grouped by terminal and git worktree so the user can walk
// tab by tab. "Possibly stale" (see live.go) is the strongest claim stalewatch can make.
package report

import (
	"fmt"
	"io"
	"time"

	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/store"
)

// StaleSchema versions the --json shape.
const StaleSchema = "stalewatch.stale.v1"

// StaleHint is printed (and returned in JSON) with every stale list.
const StaleHint = "These processes started before the current fseventsd instance; their file watchers may be silently deaf. Restart the ones that rely on file events (dev servers, tsserver, watchers, Claude Code sessions)."

// StaleReport is the `stalewatch stale` result and its JSON shape.
type StaleReport struct {
	Schema             string  `json:"schema"`
	GeneratedAt        string  `json:"generated_at"`
	FseventsdPID       int     `json:"fseventsd_pid"`
	FseventsdStartedAt string  `json:"fseventsd_started_at"`
	Count              int     `json:"count"`
	Groups             []Group `json:"groups"`
	Hint               string  `json:"hint"`
}

// BuildStale lists possibly-stale live processes, oldest first within groups.
func BuildStale(st *store.Store, live Live) (StaleReport, error) {
	r := StaleReport{Schema: StaleSchema, GeneratedAt: live.Now.Format(time.RFC3339), FseventsdPID: live.Instance.PID,
		FseventsdStartedAt: live.Instance.StartedAt.Format(time.RFC3339), Groups: []Group{}, Hint: StaleHint}
	tracked, err := LiveTracked(st, live)
	if err != nil {
		return r, err
	}
	var stale []TrackedProcess
	for _, p := range tracked {
		if p.PossiblyStale {
			stale = append(stale, p)
		}
	}
	r.Count = len(stale)
	if len(stale) > 0 {
		r.Groups = GroupProcesses(stale)
	}
	return r, nil
}

// RenderStale prints the grouped list.
func RenderStale(w io.Writer, r StaleReport) {
	fmt.Fprintf(w, "fseventsd pid %d started %s. %d possibly stale tracked processes.\n", r.FseventsdPID, shortTime(r.FseventsdStartedAt), r.Count)
	if r.Count == 0 {
		return
	}
	fmt.Fprintf(w, "hint: %s\n", r.Hint)
	RenderGroups(w, r.Groups)
}

// RenderGroups prints process groups; shared by `stalewatch stale` and `stalewatch restart`.
func RenderGroups(w io.Writer, groups []Group) {
	for _, g := range groups {
		wt := g.Worktree
		if wt == "" {
			wt = "(no git worktree)"
		} else {
			wt = format.ShortPath(wt)
		}
		fmt.Fprintf(w, "\n[tty %s] %s\n", g.TTY, wt)
		for _, p := range g.Processes {
			cmd := p.Cmdline
			if len(cmd) > 100 {
				cmd = cmd[:100] + "..."
			}
			fmt.Fprintf(w, "  %6d  %-14s age %-7s %s\n", p.PID, truncateName(p.Name, 14), format.HumanDuration(time.Duration(p.AgeSeconds)*time.Second), cmd)
		}
	}
}

func truncateName(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "~"
}
