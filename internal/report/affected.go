// affected.go builds the "what will become possibly stale" snapshot taken right
// before fseventsd is killed, by both the interactive `stalewatch restart` and the
// daemon's unattended restart. It reads live process state (two ps calls plus
// lsof for cwds), not the database, so it works even when the daemon is down.
package report

import (
	"os"
	"sort"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/evidence"
	"github.com/andymboyle/stalewatch/internal/procs"
)

// AffectedNow lists the user's live processes matching the tracking patterns,
// with command line and worktree, grouped like `stalewatch stale`. Every one of
// them predates the instance a restart is about to create, so all are marked
// possibly stale, and each carries its runtime's expectation (internal/classify).
// Returns the groups and the process count.
func AffectedNow(cfg config.Config) ([]Group, int, error) {
	all, err := procs.ListUser(os.Getuid())
	if err != nil {
		return nil, 0, err
	}
	self := os.Getpid()
	var matched []procs.Process
	for _, p := range all {
		if p.PID != self && procs.Matches(p.Name, cfg.TrackProcessNames) {
			matched = append(matched, p)
		}
	}
	sort.Slice(matched, func(i, j int) bool { return matched[i].StartedAt.Before(matched[j].StartedAt) })
	details, err := procs.Details(matched, cfg.MaxCmdlineChars)
	if err != nil {
		return nil, 0, err
	}
	now := time.Now()
	var list []TrackedProcess
	for _, p := range matched {
		d := details[procs.Key{PID: p.PID, StartedAt: p.StartedAt.Unix()}]
		v := classify.Classify(p.PID, p.Name)
		// No evidence is read here: right before a restart every process is
		// judged on its runtime alone.
		res := evidence.Decide(evidence.Facts{Expectation: v.Expectation, StartedBeforeRestart: true})
		list = append(list, TrackedProcess{PID: p.PID, Name: p.Name, StartedAt: p.StartedAt.Format(time.RFC3339),
			AgeSeconds: now.Unix() - p.StartedAt.Unix(), TTY: p.TTY, Worktree: procs.WorktreeRoot(d.Cwd), Cwd: d.Cwd,
			Cmdline: d.Cmdline, TrackedReason: "name", PossiblyStale: true,
			Runtime: string(v.Family), Expectation: string(v.Expectation), ExpectationBasis: v.Basis(),
			RuntimeSignal: v.Signal, ExpectationEvidence: v.Evidence, Verdict: string(res.Verdict), VerdictEvidence: res.Evidence,
			ExpectedAffected: res.Verdict.Stale()})
	}
	return GroupByVerdict(list), len(list), nil
}
