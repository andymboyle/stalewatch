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
//	leak               internal/leak     tests one leak hypothesis (new paths vs watchers)
//	services           internal/report,  declared services: list, check, bounce
//	                   internal/services
//	run                internal/supervise  run a command, restart it when fseventsd restarts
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
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
	"github.com/andymboyle/stalewatch/internal/helper"
	"github.com/andymboyle/stalewatch/internal/hook"
	"github.com/andymboyle/stalewatch/internal/launchd"
	"github.com/andymboyle/stalewatch/internal/leak"
	"github.com/andymboyle/stalewatch/internal/report"
	"github.com/andymboyle/stalewatch/internal/restart"
	"github.com/andymboyle/stalewatch/internal/services"
	"github.com/andymboyle/stalewatch/internal/session"
	"github.com/andymboyle/stalewatch/internal/statusline"
	"github.com/andymboyle/stalewatch/internal/store"
	"github.com/andymboyle/stalewatch/internal/supervise"
	"github.com/andymboyle/stalewatch/internal/version"
)

// usage is the top-level help. Every command and flag is listed here; each
// command's own --help (newFlagSet) prints the same synopsis plus its flags.
const usage = `stalewatch - fseventsd registry and restart coordinator for macOS

Usage: stalewatch <command> [flags]
       stalewatch <command> --help      the command's flags

Views (read-only; --json prints machine-readable output):
  status [--json] [--pid N]              fseventsd health and a verdict; --pid N: is process N affected?
                                         exit 0 ok, 1 possibly stale or alert, 2 error
  stale [--json]                         tracked processes started before the current fseventsd, each
                                         expected deaf, survives or unknown from its runtime
  clients [--json]                       latest FSEvents client dump from the unified log
  history [--json] [--hours N]           restarts, memory and string-table series (default 48 hours)
  churn [--json] [--since D] [--top N]   directories creating the most new paths (default 24h, top 10)
  leak [--json] [--since D]              does fseventsd grow with new paths or with watchers? supports,
                                         contradicts or not enough data yet (default 7d; see leak --help)
  services [--json]                      declared services and their last bounce outcome
  doctor [--json]                        self-check, one line per check with its fix; exit 1 on a failure

Actions:
  restart [--bounce] [--dry-run]         confirm, sudo killall fseventsd, list what to restart;
                                         --bounce then runs the declared services
  services check                         validate the service declarations; runs nothing
  services bounce                        run the declared services now; never restarts fseventsd
  run [--settle D] [--grace D] [--poll D] -- <command> [args...]
                                         run a command in the foreground and restart it whenever
                                         fseventsd restarts; needs no daemon or config

Setup:
  install [--bin-dir D] [--link-dir D] [--skip-launchctl]
                                         install and load the LaunchAgent (creates the config)
  uninstall [--purge] [--bin-dir D] [--link-dir D] [--skip-launchctl]
                                         unload and remove it; --purge also deletes data, config, logs
  install-helper                         add /etc/sudoers.d/stalewatch: only killall fseventsd, no password
  uninstall-helper                       remove it
  setup claude-code [--remove] [--dry-run] [--force] [--no-statusline]
                                         add (or remove) the hook and status line in ~/.claude/settings.json
  config check [--json]                  validate config.json and print the effective config
  version                                version, commit and build date

Run by launchd or Claude Code:
  daemon                                 the poll loop, in the foreground
  hook [--explain]                       SessionStart/UserPromptSubmit hook: JSON on stdin, prints context
                                         only when something is new; --explain prints it now
  statusline                             one short status line, e.g. "fsev 5.1MB ok"

Environment:
  STALEWATCH_SESSION_PID=<pid>           hook, statusline: treat pid as the Claude Code session (testing)
  NO_COLOR=<any>                         no colour anywhere, status line included
  CLICOLOR_FORCE=1                       colour even when stdout is not a terminal (TERM=dumb too);
                                         --json and hook never use colour
`

// newFlagSet returns a flag set whose --help prints "Usage: stalewatch
// <synopsis>", a one-line summary and the flags, in the same style for every
// command. Errors and help go to stderr.
func newFlagSet(name, synopsis, summary string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		out := fs.Output()
		fmt.Fprintf(out, "Usage: stalewatch %s\n\n%s\n", synopsis, summary)
		hasFlags := false
		fs.VisitAll(func(*flag.Flag) { hasFlags = true })
		if hasFlags {
			fmt.Fprintln(out, "\nFlags:")
			fs.PrintDefaults()
		}
	}
	return fs
}

// parseArgs parses args into fs and refuses positional arguments. ok is false
// when the caller should return code: 0 after --help (already printed), 2 for a
// bad flag or argument.
func parseArgs(fs *flag.FlagSet, args []string) (code int, ok bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, false
		}
		return 2, false
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(fs.Output(), "stalewatch: unexpected argument %q\n", fs.Arg(0))
		fs.Usage()
		return 2, false
	}
	return 0, true
}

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
		return runStatusline(paths, args)
	}

	switch cmd {
	case "daemon":
		fs := newFlagSet("daemon", "daemon", "Run the poll loop in the foreground (launchd runs this; see install).")
		if code, ok := parseArgs(fs, args); !ok {
			return code
		}
		return runDaemon(paths)
	case "status":
		fs := newFlagSet("status", "status [--json] [--pid N]",
			"fseventsd health and a verdict. Exit 0 ok, 1 possibly stale or an alert, 2 error.")
		asJSON := fs.Bool("json", false, "print JSON")
		pid := fs.Int("pid", 0, "also judge whether process `N` is possibly affected")
		if code, ok := parseArgs(fs, args); !ok {
			return code
		}
		return runStatus(paths, *asJSON, *pid)
	case "stale", "clients":
		summary := "Tracked processes that started before the current fseventsd, grouped by terminal and git\nworktree, each expected deaf, survives or unknown from its runtime."
		if cmd == "clients" {
			summary = "The latest FSEvents client dump fseventsd logged: who watches what, how many events are queued."
		}
		fs := newFlagSet(cmd, cmd+" [--json]", summary)
		asJSON := fs.Bool("json", false, "print JSON")
		if code, ok := parseArgs(fs, args); !ok {
			return code
		}
		return runView(cmd, paths, *asJSON, 0)
	case "history":
		fs := newFlagSet("history", "history [--json] [--hours N]",
			"Observed fseventsd restarts with their cause, and the memory and string_table_count series.")
		asJSON := fs.Bool("json", false, "print JSON")
		hours := fs.Int("hours", 48, "window for the memory series, in hours (`N`)")
		if code, ok := parseArgs(fs, args); !ok {
			return code
		}
		return runView(cmd, paths, *asJSON, *hours)
	case "doctor":
		fs := newFlagSet("doctor", "doctor [--json]",
			"Read-only self-check, one line per check with its fix. Exit 0 when nothing failed, 1 otherwise.")
		asJSON := fs.Bool("json", false, "print JSON")
		if code, ok := parseArgs(fs, args); !ok {
			return code
		}
		return runDoctor(paths, *asJSON)
	case "churn":
		fs := newFlagSet("churn", "churn [--json] [--since D] [--top N]",
			"Directories creating the most new paths (churn attribution), from the daemon's churn stream.")
		asJSON := fs.Bool("json", false, "print JSON")
		since := fs.Duration("since", 24*time.Hour, "window to report (`D`), a duration such as 1h or 24h")
		top := fs.Int("top", 10, "number of directories to show (`N`)")
		if code, ok := parseArgs(fs, args); !ok {
			return code
		}
		return runChurn(paths, *asJSON, *since, *top)
	case "leak":
		// Read-only test of the leak hypothesis; all logic is in internal/leak.
		fs := newFlagSet("leak", "leak [--json] [--since D]", leak.HelpSummary)
		asJSON := fs.Bool("json", false, "print JSON")
		sinceFlag := fs.String("since", "7d", "window to analyse (`D`): days such as 7d, or a duration such as 48h")
		if code, ok := parseArgs(fs, args); !ok {
			return code
		}
		since, err := leak.ParseSince(*sinceFlag)
		if err != nil {
			return failView("leak", *asJSON, err)
		}
		st, err := store.OpenReader(paths.DBPath)
		if err != nil {
			return failView("leak", *asJSON, err)
		}
		defer func() { _ = st.Close() }()
		r, err := leak.Build(st, time.Now(), since)
		if err != nil {
			return failView("leak", *asJSON, err)
		}
		if *asJSON {
			printJSON(os.Stdout, r)
		} else {
			leak.Render(os.Stdout, r, stdoutColor())
		}
		return 0
	case "services":
		return runServices(paths, args)
	case "run":
		return supervise.Command(args)
	case "restart":
		fs := newFlagSet("restart", "restart [--bounce] [--dry-run]",
			"Confirm, run sudo killall fseventsd, wait for the new instance and list what to restart.")
		bounce := fs.Bool("bounce", false, "run the declared services after the restart")
		dryRun := fs.Bool("dry-run", false, "show what would be affected, busy and bounced; restart nothing")
		if code, ok := parseArgs(fs, args); !ok {
			return code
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
		fs := newFlagSet("install-helper", "install-helper",
			"Install /etc/sudoers.d/stalewatch, allowing only /usr/bin/killall fseventsd without a password\n(asks for confirmation and your password once). See SECURITY.md.")
		if code, ok := parseArgs(fs, args); !ok {
			return code
		}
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
		fs := newFlagSet("uninstall-helper", "uninstall-helper", "Remove /etc/sudoers.d/stalewatch (asks for confirmation).")
		if code, ok := parseArgs(fs, args); !ok {
			return code
		}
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
		fs := newFlagSet("version", "version", "Print version, commit and build date.")
		if code, ok := parseArgs(fs, args); !ok {
			return code
		}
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
	synopsis, summary := "install [--bin-dir D] [--link-dir D] [--skip-launchctl]",
		"Copy the binary, create the config and install and load the LaunchAgent. Needs no root."
	if cmd == "uninstall" {
		synopsis, summary = "uninstall [--purge] [--bin-dir D] [--link-dir D] [--skip-launchctl]",
			"Unload and remove the LaunchAgent and the binary copy; data is kept unless --purge."
	}
	fs := newFlagSet(cmd, synopsis, summary)
	binDir := fs.String("bin-dir", filepath.Join(home, ".local", "bin"), "directory (`D`) for the binary copy (ignored for a Homebrew install)")
	linkDir := fs.String("link-dir", "", "optional directory (`D`) on PATH for a symlink to the copy")
	skip := fs.Bool("skip-launchctl", false, "write or remove the files without loading or unloading the LaunchAgent")
	var purge *bool
	if cmd == "uninstall" {
		purge = fs.Bool("purge", false, "also delete the database, config, logs and hook state")
	}
	if code, ok := parseArgs(fs, args); !ok {
		return code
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
	fs := newFlagSet("setup claude-code", "setup claude-code [--remove] [--dry-run] [--force] [--no-statusline]",
		"Add (or remove) stalewatch's hook and status line in ~/.claude/settings.json, keeping everything else.")
	remove := fs.Bool("remove", false, "remove stalewatch's hook and status line")
	dryRun := fs.Bool("dry-run", false, "print the change as a diff and write nothing")
	force := fs.Bool("force", false, "replace an existing status line that is not stalewatch's")
	noStatus := fs.Bool("no-statusline", false, "add only the hooks")
	if len(args) == 0 || args[0] != "claude-code" {
		fs.Usage()
		return 2
	}
	if code, ok := parseArgs(fs, args[1:]); !ok {
		return code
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
	fs := newFlagSet("config check", "config check [--json]",
		"Validate config.json (unknown keys are errors) and print the effective config. Exit 1 when invalid.")
	asJSON := fs.Bool("json", false, "print JSON")
	if len(args) == 0 || args[0] != "check" {
		fs.Usage()
		return 2
	}
	if code, ok := parseArgs(fs, args[1:]); !ok {
		return code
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
		_, _ = os.Stdout.Write(data)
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
		doctor.Render(os.Stdout, r, stdoutColor())
	}
	return r.ExitCode
}

// stdoutColor decides colour for a human-readable view printed to stdout: on
// for a terminal, overridden by NO_COLOR, CLICOLOR_FORCE and TERM=dumb (rules
// in format.ColorEnabled). JSON output never asks. The status line does not
// use this: Claude Code runs it without a terminal, so it colours unless
// NO_COLOR is set (runStatusline).
func stdoutColor() bool {
	return format.ColorEnabled(helper.IsTerminal(os.Stdout), os.LookupEnv)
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
	fs := newFlagSet("hook", "hook [--explain]",
		"Claude Code hook (SessionStart, UserPromptSubmit): reads the hook JSON on stdin and prints context\nonly when something is new for this session. Always exits 0.")
	fs.SetOutput(io.Discard)
	explain := fs.Bool("explain", false, "print what the hook would say now for this shell's session, ignoring once-only state")
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(os.Stderr)
		fs.Usage()
		return 0
	} else if err != nil {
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

// runStatusline prints the status line. Like hook it never fails: unknown flags
// are ignored; only --help prints usage (to stderr).
func runStatusline(paths config.Paths, args []string) int {
	fs := newFlagSet("statusline", "statusline",
		"Claude Code status line: one short line such as \"fsev 5.1MB ok\". Always exits 0.")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); errors.Is(err, flag.ErrHelp) {
		fs.SetOutput(os.Stderr)
		fs.Usage()
		return 0
	}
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
	// A close error at exit has nowhere left to go: the logger writes to f.
	defer func() { _ = f.Close() }()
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
	defer func() { _ = st.Close() }()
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
		report.RenderStatus(os.Stdout, s, stdoutColor())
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
	defer func() { _ = st.Close() }()
	switch cmd {
	case "stale":
		r, err := report.BuildStale(st, live)
		if err != nil {
			return failView(cmd, asJSON, err)
		}
		if asJSON {
			printJSON(os.Stdout, r)
		} else {
			report.RenderStale(os.Stdout, r, stdoutColor())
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
			report.RenderHistory(os.Stdout, r, stdoutColor())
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
	defer func() { _ = st.Close() }()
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
		fs := newFlagSet("services check", "services check",
			"Validate the service declarations in config.json without running anything. Exit 1 on a problem.")
		if code, ok := parseArgs(fs, args[1:]); !ok {
			return code
		}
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
	if len(args) > 0 && args[0] == "bounce" {
		fs := newFlagSet("services bounce", "services bounce",
			"Run the declared services' restart (and verify) commands now, judged against the current\nfseventsd instance. Never restarts fseventsd.")
		if code, ok := parseArgs(fs, args[1:]); !ok {
			return code
		}
		cfg, problem := config.LoadWithFallback(paths.ConfigPath, "")
		if problem != nil {
			return fail(problem)
		}
		if err := restart.BounceNow(cfg, paths, os.Stdout); err != nil {
			return fail(err)
		}
		return 0
	}
	fs := newFlagSet("services", "services [--json] | services check | services bounce",
		"Declared services (commands run after a restart to bring deaf watchers back) and their last bounce outcome.")
	asJSON := fs.Bool("json", false, "print JSON")
	if code, ok := parseArgs(fs, args); !ok {
		return code
	}
	cfg, problem := config.LoadWithFallback(paths.ConfigPath, "")
	if problem != nil {
		fmt.Fprintf(os.Stderr, "stalewatch: warning: %v; listing the default (empty) services\n", problem)
	}
	st, err := store.OpenReader(paths.DBPath)
	if err != nil && !errors.Is(err, store.ErrNoDatabase) {
		return failView("services", *asJSON, err)
	}
	if st != nil {
		defer func() { _ = st.Close() }()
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
