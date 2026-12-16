// live.go gathers the real-system inputs for Select and Bounce (the user's
// processes with command lines, and the user's identity) and renders outcomes.
// Both the daemon (automatic restarts) and the CLI (`restart --bounce`,
// `services bounce`) call these.
package services

import (
	"fmt"
	"io"
	"os"
	"os/user"
	"sort"
	"strings"

	"github.com/andymboyle/stalewatch/internal/procs"
	"github.com/andymboyle/stalewatch/internal/store"
)

// RunningProcs lists the user's processes with start times and command lines
// (one ps call), ordered by pid.
func RunningProcs() ([]Proc, error) {
	args, err := procs.ListUserArgs(os.Getuid())
	if err != nil {
		return nil, err
	}
	var out []Proc
	for pid, a := range args {
		out = append(out, Proc{PID: pid, StartedAt: a.StartedAt.Unix(), Cmdline: a.Cmdline})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PID < out[j].PID })
	return out, nil
}

// CurrentEnv is the identity service commands run as: the current user.
func CurrentEnv() (Env, error) {
	u, err := user.Current()
	if err != nil {
		return Env{}, fmt.Errorf("look up current user: %w", err)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return Env{}, fmt.Errorf("resolve home directory: %w", err)
	}
	return Env{Home: home, User: u.Username, TmpDir: os.TempDir(), EUID: os.Geteuid()}, nil
}

// RenderOutcomes prints one line per outcome plus an indented output tail for
// failures.
func RenderOutcomes(w io.Writer, outcomes []store.ServiceOutcome) {
	for _, o := range outcomes {
		if o.Status == StatusSkipped {
			fmt.Fprintf(w, "  %-16s skipped: %s\n", o.Name, o.SkipReason)
			continue
		}
		verify := ""
		if o.VerifyStatus != "" {
			verify = fmt.Sprintf(", verify %s (exit %d)", o.VerifyStatus, o.VerifyExit)
		}
		fmt.Fprintf(w, "  %-16s %s: exit %d in %dms%s\n", o.Name, o.Status, o.ExitCode, o.DurationMs, verify)
		if o.Status != StatusOK && o.OutputTail != "" {
			for _, line := range strings.Split(o.OutputTail, "\n") {
				fmt.Fprintf(w, "      | %s\n", line)
			}
		}
	}
}
