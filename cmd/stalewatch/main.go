// Command stalewatch is a registry and restart coordinator for macOS fseventsd.
//
// This file only dispatches subcommands to the internal packages:
//
//	daemon             internal/daemon   poll loop, the only database writer
//	status/stale/      internal/report   read-only views (text or --json)
//	clients/history
//	restart            internal/restart  confirmed `sudo killall fseventsd` + checklist
//	install/uninstall  internal/launchd  per-user LaunchAgent
//	install-helper/    internal/helper   sudoers drop-in allowing only
//	uninstall-helper                     `killall fseventsd` without a password
//	hook               internal/hook       Claude Code SessionStart/UserPromptSubmit hook
//	statusline         internal/statusline Claude Code status line
//
// Exit codes: 0 ok, 1 possibly stale / alert (status only), 2 error. hook and
// statusline always exit 0 (hook --explain exits 2 on error).
//
// hook and statusline find their Claude Code session by walking up the parent
// process chain. STALEWATCH_SESSION_PID=<pid> overrides that walk with a given
// pid; it exists for testing and debugging (for example to see what a session
// started before the last fseventsd restart would be told).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/daemon"
	"github.com/andymboyle/stalewatch/internal/helper"
	"github.com/andymboyle/stalewatch/internal/hook"
	"github.com/andymboyle/stalewatch/internal/launchd"
	"github.com/andymboyle/stalewatch/internal/report"
	"github.com/andymboyle/stalewatch/internal/restart"
	"github.com/andymboyle/stalewatch/internal/session"
	"github.com/andymboyle/stalewatch/internal/statusline"
	"github.com/andymboyle/stalewatch/internal/store"
)

const usage = `stalewatch - fseventsd registry and restart coordinator

Usage:
  stalewatch status [--json] [--pid N]   fseventsd health; is pid N possibly affected? (exit 0 ok, 1 stale/alert, 2 error)
  stalewatch stale [--json]              tracked processes that started before the current fseventsd
  stalewatch clients [--json]            latest FSEvents client dump from the unified log
  stalewatch history [--json] [--hours N]  restarts, memory and string-table series
  stalewatch restart                     confirm, sudo killall fseventsd, print what to bounce
  stalewatch daemon                      run the poll loop in the foreground (launchd runs this)
  stalewatch install [--bin-dir D] [--link-dir D]    install and load the LaunchAgent
  stalewatch uninstall [--bin-dir D] [--link-dir D]  unload and remove it (keeps data)
  stalewatch install-helper              install /etc/sudoers.d/stalewatch (only killall fseventsd, no password)
  stalewatch uninstall-helper            remove it
  stalewatch hook [--explain]            Claude Code hook (SessionStart, UserPromptSubmit): JSON on stdin,
                                         prints context only when something is new; --explain shows it now
  stalewatch statusline                  Claude Code status line: one short line, e.g. "fsev 5.1MB ok"

Environment:
  STALEWATCH_SESSION_PID=<pid>           hook/statusline: treat pid as the Claude Code session (testing)
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	os.Exit(run(os.Args[1], os.Args[2:]))
}

// run executes one subcommand and returns the process exit code.
func run(cmd string, args []string) int {
	paths, err := config.DefaultPaths()
	if err != nil {
		return fail(err)
	}
	// hook and statusline must never fail loudly, so they are dispatched before
	// the config is loaded and handle every error themselves.
	switch cmd {
	case "hook":
		return runHook(paths, args)
	case "statusline":
		return runStatusline(paths)
	}
	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		return fail(err)
	}

	switch cmd {
	case "daemon":
		return runDaemon(cfg, paths)
	case "status":
		fs := flag.NewFlagSet("status", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "print JSON")
		pid := fs.Int("pid", 0, "also judge whether this pid is possibly affected")
		if err := fs.Parse(args); err != nil {
			return 2
		}
		return runStatus(cfg, paths, *asJSON, *pid)
	case "stale", "clients", "history":
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "print JSON")
		hours := fs.Int("hours", 48, "history window for the memory series")
		if err := fs.Parse(args); err != nil {
			return 2
		}
		return runView(cmd, paths, *asJSON, *hours)
	case "restart":
		err := restart.Run(cfg, paths, os.Stdin, os.Stdout)
		if errors.Is(err, restart.ErrAborted) {
			return 1
		}
		if err != nil {
			return fail(err)
		}
		return 0
	case "install", "uninstall":
		home, _ := os.UserHomeDir()
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		binDir := fs.String("bin-dir", filepath.Join(home, ".local", "bin"), "directory for the installed binary")
		linkDir := fs.String("link-dir", "/opt/homebrew/bin", "directory on PATH for a symlink to the binary ('' to skip)")
		if err := fs.Parse(args); err != nil {
			return 2
		}
		opts := launchd.Options{BinDir: *binDir, LinkDir: *linkDir}
		if cmd == "install" {
			err = launchd.Install(opts, paths, os.Stdout)
		} else {
			err = launchd.Uninstall(opts, os.Stdout)
		}
		if err != nil {
			return fail(err)
		}
		return 0
	case "install-helper":
		u, err := user.Current()
		if err != nil {
			return fail(err)
		}
		err = helper.Install(u.Username, helper.IsTerminal(os.Stdin), os.Stdin, os.Stdout, helper.ExecRunner, os.TempDir())
		if errors.Is(err, helper.ErrAborted) {
			fmt.Fprintln(os.Stdout, err)
			return 1
		}
		if err != nil {
			return fail(err)
		}
		return 0
	case "uninstall-helper":
		err := helper.Uninstall(helper.IsTerminal(os.Stdin), os.Stdin, os.Stdout, helper.ExecRunner)
		if errors.Is(err, helper.ErrAborted) {
			fmt.Fprintln(os.Stdout, err)
			return 1
		}
		if err != nil {
			return fail(err)
		}
		return 0
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "stalewatch: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
}

// claudeDeadline is the hard limit for hook and statusline; past it they give up
// silently (hook) or print "fsev ?" (statusline).
const claudeDeadline = 500 * time.Millisecond

// sessionPIDOverride reads STALEWATCH_SESSION_PID; 0 when unset or invalid.
func sessionPIDOverride() int {
	pid, err := strconv.Atoi(os.Getenv("STALEWATCH_SESSION_PID"))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// runHook builds the hook's environment from the real system. Hook output and
// state live beside the daemon's files; the hook never writes the database.
func runHook(paths config.Paths, args []string) int {
	fs := flag.NewFlagSet("hook", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	explain := fs.Bool("explain", false, "print what the hook would say now for this shell's session, ignoring once-only state")
	if err := fs.Parse(args); err != nil {
		session.AppendLog(filepath.Join(paths.LogDir, "hook.log"), map[string]any{"command": "hook", "error": "bad flags: " + err.Error()})
		return 0
	}
	env := hook.Env{
		Paths:       paths,
		StateDir:    filepath.Join(paths.DataDir, "hook-state"),
		LogPath:     filepath.Join(paths.LogDir, "hook.log"),
		Now:         time.Now,
		ParentPID:   os.Getppid(),
		SessionPID:  sessionPIDOverride(),
		LoadTable:   session.LoadProcTable,
		Deadline:    claudeDeadline,
		PruneStates: true,
	}
	if *explain {
		return hook.Explain(os.Stdout, env)
	}
	return hook.Run(os.Stdin, os.Stdout, env)
}

func runStatusline(paths config.Paths) int {
	env := statusline.Env{
		Paths:      paths,
		LogPath:    filepath.Join(paths.LogDir, "statusline.log"),
		Now:        time.Now,
		ParentPID:  os.Getppid(),
		SessionPID: sessionPIDOverride(),
		LoadTable:  session.LoadProcTable,
		Deadline:   claudeDeadline,
		Color:      os.Getenv("NO_COLOR") == "",
	}
	return statusline.Run(os.Stdin, os.Stdout, env)
}

// runDaemon sets up the JSON log file (rotated once at 10 MiB on start) and runs
// the poll loop.
func runDaemon(cfg config.Config, paths config.Paths) int {
	if err := os.MkdirAll(paths.LogDir, 0o755); err != nil {
		return fail(err)
	}
	if info, err := os.Stat(paths.LogPath); err == nil && info.Size() > 10<<20 {
		_ = os.Rename(paths.LogPath, paths.LogPath+".1")
	}
	f, err := os.OpenFile(paths.LogPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return fail(err)
	}
	defer f.Close()
	logger := slog.New(slog.NewJSONHandler(f, &slog.HandlerOptions{Level: slog.LevelInfo}))
	if err := daemon.Run(cfg, paths, logger); err != nil {
		logger.Error("daemon exited with error", "err", err.Error())
		return fail(err)
	}
	return 0
}

func runStatus(cfg config.Config, paths config.Paths, asJSON bool, pid int) int {
	live, err := report.GatherLive()
	if err != nil {
		return failView("status", asJSON, err)
	}
	st, err := store.OpenReader(paths.DBPath)
	if err != nil {
		return failView("status", asJSON, err)
	}
	defer st.Close()
	s, err := report.BuildStatus(st, cfg, live, pid)
	if err != nil {
		return failView("status", asJSON, err)
	}
	if asJSON {
		printJSON(os.Stdout, s)
	} else {
		report.RenderStatus(os.Stdout, s)
	}
	return s.ExitCode
}

// runView handles the read-only list commands.
func runView(cmd string, paths config.Paths, asJSON bool, hours int) int {
	live, err := report.GatherLive()
	if err != nil {
		return failView(cmd, asJSON, err)
	}
	st, err := store.OpenReader(paths.DBPath)
	if err != nil {
		return failView(cmd, asJSON, err)
	}
	defer st.Close()
	switch cmd {
	case "stale":
		r, err := report.BuildStale(st, live)
		if err != nil {
			return failView(cmd, asJSON, err)
		}
		if asJSON {
			printJSON(os.Stdout, r)
		} else {
			report.RenderStale(os.Stdout, r)
		}
	case "clients":
		r, err := report.BuildClients(st, live)
		if err != nil {
			return failView(cmd, asJSON, err)
		}
		if asJSON {
			printJSON(os.Stdout, r)
		} else {
			report.RenderClients(os.Stdout, r)
		}
	case "history":
		r, err := report.BuildHistory(st, live, hours)
		if err != nil {
			return failView(cmd, asJSON, err)
		}
		if asJSON {
			printJSON(os.Stdout, r)
		} else {
			report.RenderHistory(os.Stdout, r)
		}
	}
	return 0
}

// failView reports an error in the requested format and returns exit code 2. In
// JSON mode agents get {"schema":"stalewatch.error.v1","command":...,"error":...}.
func failView(cmd string, asJSON bool, err error) int {
	if asJSON {
		printJSON(os.Stdout, map[string]any{"schema": "stalewatch.error.v1", "command": cmd, "exit_code": 2, "error": err.Error()})
		return 2
	}
	return fail(err)
}

func fail(err error) int {
	fmt.Fprintf(os.Stderr, "stalewatch: %v\n", err)
	return 2
}

func printJSON(w io.Writer, v any) {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
