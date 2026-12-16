// Package supervise implements `stalewatch run [flags] -- <command> [args...]`:
// a zero-config, foreground wrapper that restarts its child whenever fseventsd
// restarts, because watchers (node, bun, python) started before an fseventsd
// restart go permanently deaf.
//
// It needs no daemon and no database. Flow:
//
//	Command   parses flags, wires the real system (fseventsd.CurrentInstance, a
//	          1 s ticker, SIGINT/SIGTERM/SIGHUP, the terminal) into Options, calls Run.
//	Run       starts the child, then loops: each tick looks up fseventsd's
//	          (pid, start time); a change arms a settle timer; once the settle
//	          delay has passed with no further change the child's process group
//	          gets SIGTERM, then SIGKILL after the grace period, and the child is
//	          started again. Several fseventsd changes inside the settle window
//	          (it restarts from each change) become one child restart.
//	          Signals to the wrapper are forwarded to the child's group; when the
//	          child exits for any reason other than a restart Run returns its
//	          exit code (128+signal when it was killed by a signal).
//
// Terminal handling (no pty): the child inherits the wrapper's stdin, stdout and
// stderr file descriptors, so it sees the real terminal and keeps its colours
// and key handling. It runs in its own process group (so a restart can signal
// the whole tree); when the wrapper is the terminal's foreground job, that
// group is made the terminal's foreground group (SysProcAttr.Foreground), so
// the child can read keys and Ctrl-C/Ctrl-Z reach it directly. Go's fork code
// does the hand-over with signals blocked, so it also works on a restart, when
// the wrapper itself is no longer in the foreground. When the wrapper exits the
// shell takes the terminal back as it does for any job.
//
// Lookup and clock are injected (Options.Lookup, Options.Now, Options.Ticks) so
// tests drive fseventsd changes without restarting fseventsd.
package supervise

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/andymboyle/stalewatch/internal/fseventsd"
)

// Options is everything Run needs; Command fills it from the real system.
type Options struct {
	Argv []string // the command and its arguments; Argv[0] is looked up in PATH

	Settle time.Duration // wait after the last fseventsd change before restarting the child
	Grace  time.Duration // wait after SIGTERM before SIGKILL to the child's group

	Lookup  func() (fseventsd.Instance, error) // the live fseventsd
	Now     func() time.Time                   // clock for the settle delay
	Ticks   <-chan time.Time                   // one fseventsd lookup per tick
	Signals <-chan os.Signal                   // signals to forward to the child's group

	// The child's stdio. *os.File so the child gets the descriptors themselves
	// (a terminal stays a terminal). nil means /dev/null.
	Stdin, Stdout, Stderr *os.File
	// Foreground makes the child's group the foreground group of the terminal
	// on Stdin. Only set it when the wrapper is that terminal's foreground job.
	Foreground bool
	// Log receives the wrapper's own "stalewatch: ..." lines.
	Log io.Writer

	// afterTick, when set, is called once Run has completely handled a tick
	// (including any child restart). Tests use it to step the fake clock and
	// lookup only between ticks; nil in real runs.
	afterTick func()
}

// child is one running instance of the command.
type child struct {
	cmd  *exec.Cmd
	pgid int           // == the child's pid (Setpgid)
	done chan struct{} // closed once cmd.Wait has returned
}

// watch is the fseventsd change detector, fed one lookup per tick.
type watch struct {
	seen        fseventsd.Instance // latest instance seen; zero until a lookup succeeds
	lookupErr   error              // error of the latest lookup, to report a failure streak once
	changes     int                // fseventsd changes coalesced into the pending restart
	changedAt   time.Time          // time of the latest of those changes
	changedFrom fseventsd.Instance // instance the current child was started under
}

// observe records one lookup at now and reports whether the child should be
// restarted: a change was seen and no further change came within settle.
func (w *watch) observe(inst fseventsd.Instance, err error, now time.Time, settle time.Duration, log io.Writer) bool {
	if err != nil {
		// Normal for a moment during an fseventsd restart; the next successful
		// lookup shows the new instance.
		if w.lookupErr == nil {
			fmt.Fprintf(log, "stalewatch: cannot find fseventsd (%v); still watching\n", err)
		}
		w.lookupErr = err
		return false
	}
	w.lookupErr = nil
	if w.seen.PID == 0 {
		w.seen = inst // first successful lookup: the baseline, not a restart
		return false
	}
	if !sameInstance(inst, w.seen) {
		if w.changes == 0 {
			w.changedFrom = w.seen
		}
		w.changes++
		w.changedAt = now
		w.seen = inst
	}
	return w.changes > 0 && now.Sub(w.changedAt) >= settle
}

// Run starts the child and supervises it until it exits on its own or after a
// forwarded signal, and returns its exit code. err is set (with code 127) only
// when the command could not be started.
func Run(opts Options) (int, error) {
	w := &watch{}
	w.seen, w.lookupErr = opts.Lookup()
	if w.lookupErr != nil {
		fmt.Fprintf(opts.Log, "stalewatch: cannot find fseventsd yet (%v); starting %s anyway\n", w.lookupErr, opts.Argv[0])
	}
	c, err := startChild(opts)
	if err != nil {
		return 127, err
	}

	stopping := false // a signal was forwarded: exit when the child does, never restart it
	for {
		select {
		case <-c.done:
			code := exitCode(c.cmd.ProcessState)
			// Grandchildren left in the group (the leader exited without them)
			// go too, so nothing keeps running unsupervised.
			killGroup(c, opts.Grace)
			return code, nil

		case sig := <-opts.Signals:
			stopping = true
			forward(c, sig)

		case <-opts.Ticks:
			inst, lookupErr := opts.Lookup()
			if !stopping && w.observe(inst, lookupErr, opts.Now(), opts.Settle, opts.Log) {
				note := ""
				if w.changes > 1 {
					note = fmt.Sprintf(", %d restarts coalesced", w.changes)
				}
				fmt.Fprintf(opts.Log, "stalewatch: fseventsd restarted (pid %d -> %d%s); restarting %s so its file watchers are fresh\n",
					w.changedFrom.PID, inst.PID, note, strings.Join(opts.Argv, " "))
				w.changes, w.changedAt = 0, time.Time{}
				if _, interrupted := stopChild(c, opts); interrupted {
					// The user asked to stop while the restart was under way.
					return exitCode(c.cmd.ProcessState), nil
				}
				c, err = startChild(opts)
				if err != nil {
					return 127, err
				}
				// Anything that changed while the old child was stopping is
				// part of this restart: the new child runs under the current one.
				if now, err := opts.Lookup(); err == nil {
					w.seen = now
				}
			}
			if opts.afterTick != nil {
				opts.afterTick()
			}
		}
	}
}

// startChild starts opts.Argv in a new process group with the wrapper's stdio.
func startChild(opts Options) (*child, error) {
	cmd := exec.Command(opts.Argv[0], opts.Argv[1:]...)
	// Assigned one by one: a nil *os.File stored in the io.Reader/io.Writer
	// fields would not be nil, and exec would try to use it.
	if opts.Stdin != nil {
		cmd.Stdin = opts.Stdin
	}
	if opts.Stdout != nil {
		cmd.Stdout = opts.Stdout
	}
	if opts.Stderr != nil {
		cmd.Stderr = opts.Stderr
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if opts.Foreground && opts.Stdin != nil {
		cmd.SysProcAttr.Foreground = true
		cmd.SysProcAttr.Ctty = int(opts.Stdin.Fd())
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", opts.Argv[0], err)
	}
	c := &child{cmd: cmd, pgid: cmd.Process.Pid, done: make(chan struct{})}
	go func() {
		_ = cmd.Wait() // the exit status is read from cmd.ProcessState
		close(c.done)
	}()
	return c, nil
}

// stopChild sends SIGTERM to the child's group and waits up to opts.Grace for
// the leader to exit, then sends SIGKILL; killGroup then clears any members
// left. A signal arriving meanwhile is forwarded and returned with
// interrupted=true once the group is gone, so Run exits instead of starting
// the child again.
func stopChild(c *child, opts Options) (os.Signal, bool) {
	_ = syscall.Kill(-c.pgid, syscall.SIGTERM)
	var got os.Signal
	deadline := time.After(opts.Grace)
	for {
		select {
		case <-c.done:
			killGroup(c, opts.Grace)
			return got, got != nil
		case sig := <-opts.Signals:
			got = sig
			forward(c, sig)
		case <-deadline:
			_ = syscall.Kill(-c.pgid, syscall.SIGKILL)
			<-c.done
			killGroup(c, opts.Grace)
			return got, got != nil
		}
	}
}

// killGroup makes sure no member of the child's process group outlives the
// leader: members still alive get SIGTERM, and SIGKILL once grace has passed.
// The leader has already been reaped when this runs.
func killGroup(c *child, grace time.Duration) {
	if syscall.Kill(-c.pgid, 0) != nil {
		return // ESRCH: the group is empty
	}
	_ = syscall.Kill(-c.pgid, syscall.SIGTERM)
	deadline := time.Now().Add(grace)
	for time.Now().Before(deadline) {
		if syscall.Kill(-c.pgid, 0) != nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(-c.pgid, syscall.SIGKILL)
}

// forward sends sig to the child's whole process group.
func forward(c *child, sig os.Signal) {
	if s, ok := sig.(syscall.Signal); ok {
		_ = syscall.Kill(-c.pgid, s)
	}
}

// sameInstance compares two lookups by pid and start time (pids are reused).
func sameInstance(a, b fseventsd.Instance) bool {
	return a.PID == b.PID && a.StartedAt.Equal(b.StartedAt)
}

// exitCode is the shell convention: the exit status, or 128+signal number when
// the process was killed by a signal.
func exitCode(ps *os.ProcessState) int {
	if ps == nil {
		return 1
	}
	if ws, ok := ps.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ps.ExitCode()
}

// isForegroundTTY reports whether f is a terminal whose foreground process
// group is this process's group, i.e. the wrapper was started as a foreground
// job. Only then may the child take the terminal over.
func isForegroundTTY(f *os.File) bool {
	fd := int(f.Fd())
	if _, err := unix.IoctlGetTermios(fd, unix.TIOCGETA); err != nil {
		return false
	}
	fg, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	return err == nil && fg == unix.Getpgrp()
}

// Command is the `stalewatch run` entry point: it parses args, wires the real
// system into Options and returns the exit code: the command's own, 2 for a
// usage error, 127 when the command could not be started (as a shell does).
func Command(args []string) int {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "Usage: stalewatch run [flags] -- <command> [args...]\n\n%s\n\nFlags:\n",
			"Run a command and restart it whenever fseventsd restarts, so its file watchers stay live.\nNeeds no daemon or database; exits with the command's exit code.")
		fs.PrintDefaults()
	}
	settle := fs.Duration("settle", 2*time.Second, "wait `D` after an fseventsd restart before restarting the command")
	grace := fs.Duration("grace", 10*time.Second, "wait `D` after SIGTERM before SIGKILL")
	poll := fs.Duration("poll", time.Second, "check fseventsd every `D`")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(fs.Output(), "stalewatch: run needs a command after --")
		fs.Usage()
		return 2
	}
	if *poll <= 0 || *settle < 0 || *grace < 0 {
		fmt.Fprintln(fs.Output(), "stalewatch: --poll must be positive; --settle and --grace must not be negative")
		return 2
	}

	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	defer signal.Stop(sigs)
	ticker := time.NewTicker(*poll)
	defer ticker.Stop()

	code, err := Run(Options{
		Argv:       fs.Args(),
		Settle:     *settle,
		Grace:      *grace,
		Lookup:     fseventsd.CurrentInstance,
		Now:        time.Now,
		Ticks:      ticker.C,
		Signals:    sigs,
		Stdin:      os.Stdin,
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
		Foreground: isForegroundTTY(os.Stdin),
		Log:        os.Stderr,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "stalewatch: %v\n", err)
	}
	return code
}
