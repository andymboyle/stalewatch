// Command stalewatch is a registry and restart coordinator for macOS fseventsd.
//
// This file only dispatches subcommands to the internal packages:
//
//	daemon             internal/daemon   poll loop, the only database writer
//	status/stale/      internal/report   read-only views (text or --json)
//	clients/history
//	restart            internal/restart  confirmed `sudo killall fseventsd` + checklist,
//	                                     busy check, optional service bounce
//	churn              internal/report   which directories create the most new paths
//	services           internal/report,  declared services: list, check, bounce
//	                   internal/services
//	install/uninstall  internal/launchd  per-user LaunchAgent (and --purge)
//	doctor             internal/doctor   read-only self-check
//	setup claude-code  internal/claudesetup  hooks + status line in ~/.claude/settings.json
//	config check       internal/config   validate config.json, print the effective config
//	version            internal/version  build identity (set with -ldflags)
//	install-helper/    internal/helper   sudoers drop-in allowing only
//	uninstall-helper                     `killall fseventsd` without a password
//	hook               internal/hook       Claude Code SessionStart/UserPromptSubmit hook
//	statusline         internal/statusline Claude Code status line
//
// Config: no command fails because config.json is invalid. The daemon resolves
// its own config (see internal/daemon); readers use session.LoadConfig, which
// falls back to the daemon's last valid config and reports the problem.
//
// Exit codes: 0 ok, 1 possibly stale / alert (status), a failed check (doctor),
// an invalid config (config check) or a refused change (setup), 2 error. hook and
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
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/claudesetup"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/daemon"
	"github.com/andymboyle/stalewatch/internal/doctor"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
	"github.com/andymboyle/stalewatch/internal/helper"
	"github.com/andymboyle/stalewatch/internal/hook"
	"github.com/andymboyle/stalewatch/internal/launchd"
	"github.com/andymboyle/stalewatch/internal/report"
	"github.com/andymboyle/stalewatch/internal/restart"
	"github.com/andymboyle/stalewatch/internal/services"
	"github.com/andymboyle/stalewatch/internal/session"
	"github.com/andymboyle/stalewatch/internal/statusline"
	"github.com/andymboyle/stalewatch/internal/store"
	"github.com/andymboyle/stalewatch/internal/version"
)

const usage = `stalewatch - fseventsd registry and restart coordinator

Usage:
  stalewatch status [--json] [--pid N]   fseventsd health; is pid N possibly affected? (exit 0 ok, 1 stale/alert, 2 error)
  stalewatch stale [--json]              tracked processes that started before the current fseventsd
  stalewatch clients [--json]            latest FSEvents client dump from the unified log
  stalewatch history [--json] [--hours N]  restarts, memory and string-table series
  stalewatch doctor [--json]             read-only self-check: what works, what does not, how to fix it
  stalewatch restart [--bounce] [--dry-run]  confirm, sudo killall fseventsd, print what to bounce;
                                         --bounce runs the declared services after; --dry-run changes nothing
  stalewatch churn [--since 24h] [--top N] [--json]  directories creating the most new paths
  stalewatch services [--json]           declared services and their last bounce outcome
  stalewatch services check              validate the declarations without running anything
  stalewatch services bounce             run the declared services now, judged against the current
                                         fseventsd instance (never restarts fseventsd)
  stalewatch daemon                      run the poll loop in the foreground (launchd runs this)
  stalewatch install [--bin-dir D] [--link-dir D] [--skip-launchctl]
                                         install and load the LaunchAgent (creates the config)
  stalewatch uninstall [--purge] [--bin-dir D] [--link-dir D] [--skip-launchctl]
                                         unload and remove it; --purge also deletes data, config and logs
  stalewatch install-helper              install /etc/sudoers.d/stalewatch (only killall fseventsd, no password)
  stalewatch uninstall-helper            remove it
  stalewatch setup claude-code [--remove] [--dry-run] [--force] [--no-statusline]
                                         add (or remove) the hook and status line in ~/.claude/settings.json
  stalewatch config check [--json]       validate config.json and print the effective config
  stalewatch hook [--explain]            Claude Code hook (SessionStart, UserPromptSubmit): JSON on stdin,
                                         prints context only when something is new; --explain shows it now
  stalewatch statusline                  Claude Code status line: one short line, e.g. "fsev 5.1MB ok"
  stalewatch version                     version, commit and build date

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
	// anything else and handle every error themselves.
	switch cmd {
	case "hook":
		return runHook(paths, args)
	case "statusline":
		return runStatusline(paths)
	}

	switch cmd {
	case "daemon":
		return runDaemon(paths)
	case "status":
		fs := flag.NewFlagSet("status", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "print JSON")
		pid := fs.Int("pid", 0, "also judge whether this pid is possibly affected")
		if err := fs.Parse(args); err != nil {
			return 2
		}
		return runStatus(paths, *asJSON, *pid)
	case "stale", "clients", "history":
		fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "print JSON")
		hours := fs.Int("hours", 48, "history window for the memory series")
		if err := fs.Parse(args); err != nil {
			return 2
		}
		return runView(cmd, paths, *asJSON, *hours)
	case "doctor":
		fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "print JSON")
		if err := fs.Parse(args); err != nil {
			return 2
		}
		return runDoctor(paths, *asJSON)
	case "churn":
		fs := flag.NewFlagSet("churn", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "print JSON")
		since := fs.Duration("since", 24*time.Hour, "window, e.g. 1h, 24h")
		top := fs.Int("top", 10, "number of buckets to show")
		if err := fs.Parse(args); err != nil {
			return 2
		}
		return runChurn(paths, *asJSON, *since, *top)
	case "services":
		return runServices(paths, args)
	case "restart":
		fs := flag.NewFlagSet("restart", flag.ContinueOnError)
		bounce := fs.Bool("bounce", false, "bounce the declared services after the restart")
		dryRun := fs.Bool("dry-run", false, "show what would be affected, busy and bounced; restart nothing")
		if err := fs.Parse(args); err != nil {
			return 2
		}
		// An invalid config must not block a restart; the defaults (no services,
		// default busy patterns) are used instead and the problem is shown.
		cfg, problem := config.LoadWithFallback(paths.ConfigPath, "")
		if problem != nil {
			fmt.Fprintf(os.Stderr, "stalewatch: warning: %v; using defaults\n", problem)
		}
		err := restart.Run(cfg, paths, os.Stdin, os.Stdout, restart.Options{Bounce: *bounce, DryRun: *dryRun})
		if errors.Is(err, restart.ErrAborted) {
			return 1
		}
		if err != nil {
			return fail(err)
		}
		return 0
	case "install", "uninstall":
		return runInstall(cmd, paths, args)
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
	case "setup":
		return runSetup(args)
	case "config":
		return runConfig(paths, args)
	case "version", "--version":
		fmt.Println(version.String())
		return 0
	case "help", "-h", "--help":
		fmt.Print(usage)
		return 0
	default:
		fmt.Fprintf(os.Stderr, "stalewatch: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
}

// selfPath is the running binary with symlinks resolved, the input to the
// install-location rule (launchd.BinaryLocation).
func selfPath() (string, error) {
	self, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate running binary: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(self)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", self, err)
	}
	return resolved, nil
}

// claudeSettingsPath is Claude Code's user settings file.
func claudeSettingsPath(home string) string {
	return filepath.Join(home, ".claude", "settings.json")
}

// runInstall handles install and uninstall. --skip-launchctl writes or removes
// the files without loading or unloading the job (packaging, testing under a
// scratch HOME).
func runInstall(cmd string, paths config.Paths, args []string) int {
	home, err := os.UserHomeDir()
	if err != nil {
		return fail(err)
	}
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	binDir := fs.String("bin-dir", filepath.Join(home, ".local", "bin"), "directory for the binary copy (ignored for a Homebrew install)")
	linkDir := fs.String("link-dir", "", "optional directory on PATH for a symlink to the copy")
	skip := fs.Bool("skip-launchctl", false, "do not load or unload the LaunchAgent")
	purge := fs.Bool("purge", false, "uninstall only: also delete the database, config, logs and hook state")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	self, err := selfPath()
	if err != nil {
		return fail(err)
	}
	opts := launchd.Options{Home: home, Self: self, BinDir: *binDir, LinkDir: *linkDir, PathEnv: os.Getenv("PATH"),
		UID: os.Getuid(), Run: launchd.ExecRunner, Sleep: time.Sleep}
	if *skip {
		opts.Run = nil
	}
	if cmd == "install" {
		err = launchd.Install(opts, paths, os.Stdout)
	} else {
		_, statErr := os.Stat(helper.SudoersPath)
		opts.HelperPresent = statErr == nil
		in, _ := claudesetup.Inspect(claudeSettingsPath(home))
		opts.ClaudeHooksPresent = in.Any()
		err = launchd.Uninstall(opts, paths, *purge, os.Stdout)
	}
	if err != nil {
		return fail(err)
	}
	return 0
}

// runSetup handles `setup claude-code`. The binary written into the settings
// is the one the LaunchAgent runs (launchd.BinaryLocation) when it exists, else
// the running binary.
func runSetup(args []string) int {
	if len(args) == 0 || args[0] != "claude-code" {
		fmt.Fprintf(os.Stderr, "stalewatch: usage: stalewatch setup claude-code [--remove] [--dry-run] [--force] [--no-statusline]\n")
		return 2
	}
	fs := flag.NewFlagSet("setup claude-code", flag.ContinueOnError)
	remove := fs.Bool("remove", false, "remove stalewatch's hook and status line")
	dryRun := fs.Bool("dry-run", false, "print the change as a diff and write nothing")
	force := fs.Bool("force", false, "replace an existing status line that is not stalewatch's")
	noStatus := fs.Bool("no-statusline", false, "add only the hooks")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fail(err)
	}
	self, err := selfPath()
	if err != nil {
		return fail(err)
	}
	binary, _ := launchd.BinaryLocation(self, filepath.Join(home, ".local", "bin"))
	if _, err := os.Stat(binary); err != nil {
		binary = self
		if !*remove {
			fmt.Printf("note: %s is not installed yet; using %s (run stalewatch install first to use a stable path)\n", filepath.Join(home, ".local", "bin", "stalewatch"), self)
		}
	}
	opts := claudesetup.Options{Binary: binary, Remove: *remove, Force: *force, NoStatusLine: *noStatus}
	err = claudesetup.Apply(claudeSettingsPath(home), opts, *dryRun, time.Now(), os.Stdout)
	if errors.Is(err, claudesetup.ErrStatusLineTaken) {
		fmt.Fprintf(os.Stderr, "stalewatch: %v\nnothing was changed\n", err)
		return 1
	}
	if err != nil {
		return fail(err)
	}
	if !*dryRun && !*remove {
		fmt.Println("Claude Code picks up settings changes automatically; already-open sessions may need a restart for the hooks.")
	}
	return 0
}

// runConfig handles `config check`: exit 0 and the effective config when
// valid, exit 1 and the reason when not (nothing is created or changed).
func runConfig(paths config.Paths, args []string) int {
	if len(args) == 0 || args[0] != "check" {
		fmt.Fprintf(os.Stderr, "stalewatch: usage: stalewatch config check [--json]\n")
		return 2
	}
	fs := flag.NewFlagSet("config check", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	cfg, err := config.Check(paths.ConfigPath)
	valid := err == nil || errors.Is(err, config.ErrNoConfigFile)
	if *asJSON {
		res := map[string]any{"schema": "stalewatch.config_check.v1", "path": paths.ConfigPath, "valid": valid, "effective": cfg}
		if err != nil {
			res["error"] = err.Error()
		}
		if !valid {
			res["effective"] = nil
		}
		printJSON(os.Stdout, res)
	} else if !valid {
		fmt.Printf("config invalid: %v\n", err)
	} else {
		if err != nil {
			fmt.Printf("%v\n\neffective config (defaults):\n", err)
		} else {
			fmt.Printf("%s is valid\n\neffective config (file merged over defaults):\n", paths.ConfigPath)
		}
		data, _ := config.Encode(cfg)
		os.Stdout.Write(data)
	}
	if !valid {
		return 1
	}
	return 0
}

// runDoctor wires the real system into doctor.Env.
func runDoctor(paths config.Paths, asJSON bool) int {
	home, err := os.UserHomeDir()
	if err != nil {
		return fail(err)
	}
	env := doctor.Env{
		Paths: paths, Home: home, UID: os.Getuid(), Now: time.Now(), Version: version.String(),
		ClaudeSettingsPath: claudeSettingsPath(home),
		Run:                func(name string, args ...string) ([]byte, error) { return exec.Command(name, args...).Output() },
		HelperInstalled:    func() bool { return helper.Installed(helper.ExecRunner) },
	}
	r := doctor.Run(env)
	if asJSON {
		printJSON(os.Stdout, r)
	} else {
		doctor.Render(os.Stdout, r)
	}
	return r.ExitCode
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
		Classify:    classify.Classify,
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
		Classify:   classify.Classify,
		Deadline:   claudeDeadline,
		Color:      os.Getenv("NO_COLOR") == "",
	}
	return statusline.Run(os.Stdin, os.Stdout, env)
}

// runDaemon sets up the JSON log file (rotated once at 10 MiB on start) and runs
// the poll loop, which loads the config itself.
func runDaemon(paths config.Paths) int {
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
	logger.Info("starting", "version", version.Version, "commit", version.Commit)
	if err := daemon.Run(paths, logger); err != nil {
		logger.Error("daemon exited with error", "err", err.Error())
		return fail(err)
	}
	return 0
}

func runStatus(paths config.Paths, asJSON bool, pid int) int {
	live, err := report.GatherLive()
	if err != nil {
		return failView("status", asJSON, err)
	}
	st, err := store.OpenReader(paths.DBPath)
	if err != nil {
		return failView("status", asJSON, err)
	}
	defer st.Close()
	cfg, cfgProblem, err := session.LoadConfig(st, paths.ConfigPath)
	if err != nil {
		return failView("status", asJSON, err)
	}
	s, err := report.BuildStatus(st, cfg, live, pid)
	if err != nil {
		return failView("status", asJSON, err)
	}
	report.MarkConfigInvalid(&s, cfgProblem)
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

// runChurn prints `stalewatch churn`. It needs only the live fseventsd instance
// (for the correlation numbers), so it skips GatherLive's process list and
// helper check.
func runChurn(paths config.Paths, asJSON bool, since time.Duration, top int) int {
	inst, err := fseventsd.CurrentInstance()
	if err != nil {
		return failView("churn", asJSON, err)
	}
	live := report.Live{Now: time.Now(), Instance: inst}
	st, err := store.OpenReader(paths.DBPath)
	if err != nil {
		return failView("churn", asJSON, err)
	}
	defer st.Close()
	r, err := report.BuildChurn(st, live, since, top)
	if err != nil {
		return failView("churn", asJSON, err)
	}
	if asJSON {
		printJSON(os.Stdout, r)
	} else {
		report.RenderChurn(os.Stdout, r)
	}
	return 0
}

// runServices handles `stalewatch services [--json]`, `services check` and
// `services bounce`. check exits 1 when the config or a declaration has a
// problem; bounce refuses to run from an invalid config (it would otherwise run
// no services at all, silently).
func runServices(paths config.Paths, args []string) int {
	if len(args) > 0 && args[0] == "check" {
		cfg, err := config.Check(paths.ConfigPath)
		if err != nil {
			fmt.Printf("config invalid: %v\n", err)
			return 1
		}
		home, _ := os.UserHomeDir()
		problems := services.Check(cfg.Services, home)
		fmt.Printf("%d services declared; config shape valid (checked when the config loaded)\n", len(cfg.Services))
		failed := false
		for _, p := range problems {
			fmt.Println("  " + p)
			if !strings.Contains(p, "note:") {
				failed = true
			}
		}
		if failed {
			return 1
		}
		return 0
	}
	cfg, problem := config.LoadWithFallback(paths.ConfigPath, "")
	if len(args) > 0 && args[0] == "bounce" {
		if problem != nil {
			return fail(problem)
		}
		if err := restart.BounceNow(cfg, paths, os.Stdout); err != nil {
			return fail(err)
		}
		return 0
	}
	fs := flag.NewFlagSet("services", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if problem != nil {
		fmt.Fprintf(os.Stderr, "stalewatch: warning: %v; listing the default (empty) services\n", problem)
	}
	st, err := store.OpenReader(paths.DBPath)
	if err != nil && !errors.Is(err, store.ErrNoDatabase) {
		return failView("services", *asJSON, err)
	}
	if st != nil {
		defer st.Close()
	}
	r, err := report.BuildServices(st, cfg, time.Now())
	if err != nil {
		return failView("services", *asJSON, err)
	}
	if *asJSON {
		printJSON(os.Stdout, r)
	} else {
		report.RenderServices(os.Stdout, r)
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
