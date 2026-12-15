// Package restart is the `stalewatch restart` coordinator: the one sanctioned
// interactive way to bounce fseventsd. It shows what will be affected, asks for
// confirmation, kills fseventsd, waits for launchd to start a new fseventsd,
// leaves a marker for the daemon, and prints what to bounce.
//
// How it kills: when the sudoers helper (`stalewatch install-helper`) is
// installed it runs `sudo -n /usr/bin/killall fseventsd`, which needs no
// password. Otherwise it runs `sudo /usr/bin/killall fseventsd` with the terminal
// attached, so sudo prompts the user itself; stalewatch never sees, stores or passes a
// password.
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
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/daemon"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
	"github.com/andymboyle/stalewatch/internal/helper"
	"github.com/andymboyle/stalewatch/internal/report"
)

// ErrNotTerminal is returned when stdin is not a TTY; restarting needs a human.
var ErrNotTerminal = errors.New("stalewatch restart must be run from an interactive terminal (stdin is not a TTY); it asks for confirmation and sudo may prompt for a password")

// ErrAborted is returned when the user does not answer y.
var ErrAborted = errors.New("aborted: fseventsd was not restarted")

// Run performs the coordinated restart.
func Run(cfg config.Config, paths config.Paths, stdin *os.File, out io.Writer) error {
	if !helper.IsTerminal(stdin) {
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

	groups, count, err := report.AffectedNow(cfg)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "\nAfter the restart these %d tracked processes will be possibly stale:\n", count)
	report.RenderGroups(out, groups)

	useHelper := helper.Installed(helper.ExecRunner)
	how := "`sudo killall fseventsd` (sudo will ask for your password)"
	if useHelper {
		how = "`sudo -n killall fseventsd` (sudoers helper installed, no password needed)"
	}
	fmt.Fprintf(out, "\nRestart fseventsd now with %s? [y/N] ", how)
	answer, _ := bufio.NewReader(stdin).ReadString('\n')
	if strings.ToLower(strings.TrimSpace(answer)) != "y" {
		fmt.Fprintln(out, "Not restarting.")
		return ErrAborted
	}

	if useHelper {
		if err := helper.Kill(helper.ExecRunner); err != nil {
			return err
		}
	} else {
		// sudo reads the password from the terminal itself.
		cmd := exec.Command("/usr/bin/sudo", helper.KillCommand...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, out, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("sudo killall fseventsd failed: %w", err)
		}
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

	marker := daemon.RestartMarker{RequestedAt: time.Now().Unix(), OldPID: old.PID, NewPID: fresh.PID, NewStartedAt: fresh.StartedAt.Unix(), Reason: "stalewatch restart"}
	if err := appendMarker(paths.RestartMarkerPath, marker); err != nil {
		fmt.Fprintf(out, "warning: could not record restart marker: %v\n", err)
	}

	fmt.Fprintf(out, "\nChecklist: bounce what relies on file events (grouped by terminal and worktree).\n%s\n", report.StaleHint)
	report.RenderGroups(out, groups)
	fmt.Fprintln(out, "\nRe-check any time with: stalewatch stale")
	return nil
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
