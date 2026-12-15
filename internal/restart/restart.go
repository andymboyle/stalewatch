// Package restart is the `stalewatch restart` coordinator: the one sanctioned way to
// bounce fseventsd. It shows what will be affected, asks for confirmation, runs
// `sudo killall fseventsd` with the terminal attached (sudo prompts Andy itself;
// stalewatch never sees, stores or passes a password), waits for launchd to start a new
// fseventsd, leaves a marker for the daemon, and prints what to bounce.
//
// It reads live process state directly rather than the database, so it works even
// when the daemon is down. It writes nothing to the database: the daemon stays the
// single writer and picks the marker file up on its next poll.
package restart

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/daemon"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
	"github.com/andymboyle/stalewatch/internal/procs"
	"github.com/andymboyle/stalewatch/internal/report"
)

// ErrNotTerminal is returned when stdin is not a TTY; restarting needs a human.
var ErrNotTerminal = errors.New("stalewatch restart must be run from an interactive terminal (stdin is not a TTY); it asks for confirmation and sudo prompts for a password")

// ErrAborted is returned when the user does not answer y.
var ErrAborted = errors.New("aborted: fseventsd was not restarted")

// Run performs the coordinated restart.
func Run(cfg config.Config, paths config.Paths, stdin *os.File, out io.Writer) error {
	info, err := stdin.Stat()
	if err != nil {
		return fmt.Errorf("stat stdin: %w", err)
	}
	if info.Mode()&os.ModeCharDevice == 0 {
		return ErrNotTerminal
	}

	old, err := fseventsd.CurrentInstance()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "fseventsd pid %d, started %s (up %s)\n", old.PID, old.StartedAt.Format("2006-01-02 15:04:05"), format.HumanDuration(time.Since(old.StartedAt)))
	if m, err := fseventsd.SampleMemory(old.PID); err == nil {
		fmt.Fprintf(out, "memory footprint %s (%s compressed)\n", format.HumanBytes(m.FootprintBytes), format.HumanBytes(m.CompressedBytes))
	} else {
		fmt.Fprintf(out, "memory footprint unavailable: %v\n", err)
	}

	groups, count, err := affectedGroups(cfg)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\nAfter the restart these %d tracked processes will be possibly stale:\n", count)
	report.RenderGroups(out, groups)

	fmt.Fprint(out, "\nRestart fseventsd now with `sudo killall fseventsd`? [y/N] ")
	answer, _ := bufio.NewReader(stdin).ReadString('\n')
	if strings.ToLower(strings.TrimSpace(answer)) != "y" {
		fmt.Fprintln(out, "Not restarting.")
		return ErrAborted
	}

	// sudo reads the password from the terminal itself.
	cmd := exec.Command("/usr/bin/sudo", "/usr/bin/killall", "fseventsd")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("sudo killall fseventsd failed: %w", err)
	}

	fmt.Fprintln(out, "Waiting for launchd to start a new fseventsd...")
	var fresh fseventsd.Instance
	deadline := time.Now().Add(90 * time.Second)
	for {
		inst, err := fseventsd.CurrentInstance()
		if err == nil && (inst.PID != old.PID || !inst.StartedAt.Equal(old.StartedAt)) {
			fresh = inst
			break
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("no new fseventsd instance within 90s (old pid %d); check `pgrep -x fseventsd`", old.PID)
		}
		time.Sleep(time.Second)
	}
	fmt.Fprintf(out, "New fseventsd pid %d started %s.\n", fresh.PID, fresh.StartedAt.Format("15:04:05"))

	if err := appendMarker(paths.RestartMarkerPath, daemon.RestartMarker{RequestedAt: time.Now().Unix(), OldPID: old.PID, NewPID: fresh.PID, NewStartedAt: fresh.StartedAt.Unix()}); err != nil {
		fmt.Fprintf(out, "warning: could not record restart marker: %v\n", err)
	}

	fmt.Fprintf(out, "\nChecklist: bounce what relies on file events (grouped by terminal and worktree).\n%s\n", report.StaleHint)
	report.RenderGroups(out, groups)
	fmt.Fprintln(out, "\nRe-check any time with: stalewatch stale")
	return nil
}

// affectedGroups lists the user's live processes matching the tracking patterns,
// with command line and worktree, grouped like `stalewatch stale`. Every one of them
// predates the new instance, so all are marked possibly stale.
func affectedGroups(cfg config.Config) ([]report.Group, int, error) {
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
	var list []report.TrackedProcess
	for _, p := range matched {
		d := details[procs.Key{PID: p.PID, StartedAt: p.StartedAt.Unix()}]
		list = append(list, report.TrackedProcess{PID: p.PID, Name: p.Name, StartedAt: p.StartedAt.Format(time.RFC3339),
			AgeSeconds: now.Unix() - p.StartedAt.Unix(), TTY: p.TTY, Worktree: procs.WorktreeRoot(d.Cwd), Cwd: d.Cwd,
			Cmdline: d.Cmdline, TrackedReason: "name", PossiblyStale: true})
	}
	return report.GroupProcesses(list), len(list), nil
}

func appendMarker(path string, m daemon.RestartMarker) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	line, _ := json.Marshal(m)
	_, err = f.Write(append(line, '\n'))
	return err
}
