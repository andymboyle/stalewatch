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
// Before asking, it prints what currently looks busy (builds, test runs,
// installs, high load; see internal/autorestart/busy.go), since a restart now
// deafens the watchers those jobs may rely on. --dry-run stops after printing
// what would be affected, what is busy and which services would be bounced,
// and needs no terminal. --bounce runs the declared services after the restart
// (internal/services).
//
// It reads live process state directly rather than the database, so it works even
// when the daemon is down. It writes nothing to the database: the daemon stays the
// single writer and picks the marker files (restart marker, service outcomes) up
// on its next poll.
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

	"github.com/andymboyle/stalewatch/internal/autorestart"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/daemon"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
	"github.com/andymboyle/stalewatch/internal/helper"
	"github.com/andymboyle/stalewatch/internal/report"
	"github.com/andymboyle/stalewatch/internal/services"
)

// ErrNotTerminal is returned when stdin is not a TTY; restarting needs a human.
var ErrNotTerminal = errors.New("stalewatch restart must be run from an interactive terminal (stdin is not a TTY); it asks for confirmation and sudo may prompt for a password")

// ErrAborted is returned when the user does not answer y.
var ErrAborted = errors.New("aborted: fseventsd was not restarted")

// Options are the `stalewatch restart` flags.
type Options struct {
	DryRun bool // print what would happen, restart nothing
	Bounce bool // bounce declared services after the restart
}

// Run performs the coordinated restart.
func Run(cfg config.Config, paths config.Paths, stdin *os.File, out io.Writer, opts Options) error {
	if !opts.DryRun && !helper.IsTerminal(stdin) {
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
	report.RenderGroups(out, groups, false)

	printBusy(cfg, out)
	if opts.DryRun || opts.Bounce {
		if err := printServicePlan(cfg, out, time.Now().Unix()); err != nil {
			return err
		}
	}
	if opts.DryRun {
		fmt.Fprintln(out, "\nDry run: fseventsd was not restarted and nothing was run.")
		return nil
	}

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

	if opts.Bounce {
		if err := bounceServices(cfg, paths, out, fresh.StartedAt.Unix(), "manual"); err != nil {
			fmt.Fprintf(out, "warning: service bounce failed: %v\n", err)
		}
	}

	fmt.Fprintf(out, "\nChecklist: bounce what relies on file events (grouped by terminal and worktree).\n%s\n", report.StaleHint)
	report.RenderGroups(out, groups, false)
	fmt.Fprintln(out, "\nRe-check any time with: stalewatch stale")
	return nil
}

// printBusy shows what currently looks busy, so the user can wait for a build
// or test run to finish before deafening its watchers.
func printBusy(cfg config.Config, out io.Writer) {
	matchers, err := autorestart.CompileBusy(cfg.AutoRestart.BusyPatterns)
	if err != nil {
		fmt.Fprintf(out, "\nbusy check unavailable: %v\n", err)
		return
	}
	snap, err := autorestart.Gather()
	if err != nil {
		fmt.Fprintf(out, "\nbusy check unavailable: %v\n", err)
		return
	}
	busy := autorestart.Classify(snap, matchers, cfg.AutoRestart.BusyLoadFraction, os.Getpid())
	// What the daemon's quiet-moment rule would do with this snapshot, using the
	// same pure decision with a simulated memory trigger (and auto-restart
	// treated as enabled), so the user sees the rule applied to the real machine.
	sim := cfg.AutoRestart
	sim.Enabled = true
	d := autorestart.Decide(autorestart.Input{Cfg: sim, HelperInstalled: true, FootprintBytes: sim.MemoryBytes, Now: time.Now().Unix(), Busy: busy})
	defer fmt.Fprintf(out, "Quiet-moment rule (simulated memory trigger): an automatic restart now would %s.\n", decisionText(d, sim))
	if len(busy) == 0 {
		fmt.Fprintf(out, "\nNothing looks busy (no build, test or install running; 1-min load %.1f on %d cores).\n", snap.Load1, snap.Cores)
		return
	}
	fmt.Fprintln(out, "\nLooks busy right now (a restart deafens the watchers these may rely on; an automatic restart would wait for quiet):")
	for _, b := range busy {
		if b.Kind == "load" {
			fmt.Fprintf(out, "  %s\n", b.Detail)
			continue
		}
		fmt.Fprintf(out, "  %-16s pid %-7d %s\n", b.Name, b.PID, b.Detail)
	}
}

// decisionText describes a simulated quiet-moment decision.
func decisionText(d autorestart.Decision, cfg config.AutoRestart) string {
	switch {
	case d.Action == autorestart.ActionDefer:
		ceiling := "no memory ceiling"
		if cfg.ForceMemoryBytes > 0 {
			ceiling = "at once if the footprint reaches " + format.HumanBytes(cfg.ForceMemoryBytes)
		}
		return fmt.Sprintf("be DEFERRED while busy (up to %s; %s)", format.HumanDuration(time.Duration(cfg.MaxDeferSeconds)*time.Second), ceiling)
	case d.Forced != "":
		return "go ahead although busy (" + d.Forced + ")"
	case !cfg.DeferWhenBusy:
		return "go ahead (defer_when_busy is off)"
	default:
		return "go ahead (nothing busy)"
	}
}

// printServicePlan shows which declared services a restart at restartAt would
// bounce, and why the others would be skipped.
func printServicePlan(cfg config.Config, out io.Writer, restartAt int64) error {
	if len(cfg.Services) == 0 {
		fmt.Fprintln(out, "\nNo services declared (config key \"services\"); nothing would be bounced.")
		return nil
	}
	running, err := services.RunningProcs()
	if err != nil {
		return err
	}
	fmt.Fprintln(out, "\nServices that would be bounced after the restart:")
	for _, p := range services.Select(cfg.Services, running, restartAt) {
		if p.Run {
			fmt.Fprintf(out, "  %-16s run: %s\n", p.Service.Name, p.Service.Restart)
		} else {
			fmt.Fprintf(out, "  %-16s skip: %s\n", p.Service.Name, p.SkipReason)
		}
	}
	return nil
}

// bounceServices runs the declared services for a restart whose new fseventsd
// started at restartAt, prints each outcome and the summary, and appends the
// outcomes to the marker file for the daemon to record. Exported through
// BounceNow for `stalewatch services bounce`.
func bounceServices(cfg config.Config, paths config.Paths, out io.Writer, restartAt int64, trigger string) error {
	if len(cfg.Services) == 0 {
		fmt.Fprintln(out, "No services declared; nothing to bounce.")
		return nil
	}
	running, err := services.RunningProcs()
	if err != nil {
		return err
	}
	env, err := services.CurrentEnv()
	if err != nil {
		return err
	}
	plans := services.Select(cfg.Services, running, restartAt)
	fmt.Fprintln(out, "\nBouncing declared services (sequentially, as you, with a clean environment):")
	outcomes, err := services.Bounce(plans, services.ExecRunner, env, trigger, time.Now())
	if err != nil {
		return err
	}
	services.RenderOutcomes(out, outcomes)
	fmt.Fprintln(out, services.SummaryLine(outcomes))
	if err := os.MkdirAll(paths.DataDir, 0o755); err != nil {
		return err
	}
	if err := services.AppendOutcomes(services.MarkerPath(paths.DataDir), outcomes); err != nil {
		fmt.Fprintf(out, "warning: outcomes not handed to the daemon: %v\n", err)
	}
	return nil
}

// BounceNow is `stalewatch services bounce`: bounce the declared services as if
// fseventsd had just restarted, judging `match` against the CURRENT fseventsd
// instance's start (processes started before it may hold deaf streams). It
// never restarts fseventsd, so it is also the safe way to exercise the bounce
// path end to end.
func BounceNow(cfg config.Config, paths config.Paths, out io.Writer) error {
	inst, err := fseventsd.CurrentInstance()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "fseventsd pid %d started %s; bouncing services whose processes predate it.\n", inst.PID, inst.StartedAt.Format("2006-01-02 15:04:05"))
	return bounceServices(cfg, paths, out, inst.StartedAt.Unix(), "bounce_command")
}

func appendMarker(path string, m daemon.RestartMarker) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	line, _ := json.Marshal(m)
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
