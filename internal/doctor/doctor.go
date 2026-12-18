// Package doctor implements `stalewatch doctor`: a read-only self-check that
// tells a new user what is and is not working, one line per check, each pass,
// warn or fail with the fix.
//
// Flow: Run executes the checks in a fixed order and returns a Report; Render
// prints it as text and main prints it as JSON for --json. Every outside
// dependency (system commands, the sudoers check, the clock) comes in through
// Env, so tests fabricate all of it. Doctor never writes anything: the
// database is opened read-only, the config file is validated with
// config.Check (which does not create it), and the only commands it runs are
// sw_vers, launchctl print, pgrep and top. Declared services are validated
// (services.Check), never run; the churn stream is judged from what the daemon
// stored.
//
// Exit code: 0 when nothing failed (warnings allowed), 1 when a check failed.
package doctor

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/claudesetup"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
	"github.com/andymboyle/stalewatch/internal/launchd"
	"github.com/andymboyle/stalewatch/internal/probe"
	"github.com/andymboyle/stalewatch/internal/services"
	"github.com/andymboyle/stalewatch/internal/store"
)

// Schema versions the --json shape.
const Schema = "stalewatch.doctor.v1"

// Check outcomes.
const (
	Pass = "pass"
	Warn = "warn"
	Fail = "fail"
)

// TestedMacOSMajor is the only macOS major version stalewatch has been tested on.
const TestedMacOSMajor = 14

// Env is everything doctor reads from the outside world.
type Env struct {
	Paths              config.Paths
	Home               string
	UID                int
	Now                time.Time
	Version            string
	ClaudeSettingsPath string
	// Run executes a read-only system command and returns its stdout.
	Run func(name string, args ...string) ([]byte, error)
	// HelperInstalled reports whether the sudoers helper is present and works
	// (helper.Installed in real runs; never prompts).
	HelperInstalled func() bool
}

// Check is one line of the report.
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// Report is the whole result and its JSON shape.
type Report struct {
	Schema   string  `json:"schema"`
	Version  string  `json:"version"`
	ExitCode int     `json:"exit_code"`
	Checks   []Check `json:"checks"`
}

// Run executes every check in order.
func Run(env Env) Report {
	r := Report{Schema: Schema, Version: env.Version}
	cfg, cfgCheck := checkConfig(env)

	r.Checks = append(r.Checks, checkMacOS(env))
	r.Checks = append(r.Checks, checkInstalled(env)...)

	st, dbCheck := openDatabase(env)
	r.Checks = append(r.Checks, dbCheck)
	if st != nil {
		defer func() { _ = st.Close() }()
		r.Checks = append(r.Checks, checkFresh(st, cfg, env))
	} else {
		r.Checks = append(r.Checks, Check{Name: "daemon fresh", Status: Fail, Detail: "no database to read the last poll from", Fix: "see the database line"})
	}
	r.Checks = append(r.Checks, checkFseventsd(env))
	if st != nil {
		r.Checks = append(r.Checks, checkStateLog(st, env), checkProbe(st, cfg, env))
	} else {
		r.Checks = append(r.Checks,
			Check{Name: "state log", Status: Warn, Detail: "skipped: no database"},
			Check{Name: "delivery probe", Status: Warn, Detail: "skipped: no database"})
	}
	if st != nil {
		r.Checks = append(r.Checks, checkChurn(st, cfg, env))
	} else {
		r.Checks = append(r.Checks, Check{Name: "churn", Status: Warn, Detail: "skipped: no database"})
	}
	r.Checks = append(r.Checks, checkServices(cfg, cfgCheck, env))
	r.Checks = append(r.Checks, checkHelper(cfg, env), checkClaude(env), cfgCheck)
	if st != nil {
		if c, ok := checkDaemonConfig(st, env.UID); ok {
			r.Checks = append(r.Checks, c)
		}
	}
	for _, c := range r.Checks {
		if c.Status == Fail {
			r.ExitCode = 1
		}
	}
	return r
}

// checkConfig validates config.json without creating it. The config returned is
// the one other checks judge with: the file when valid, else the defaults.
func checkConfig(env Env) (config.Config, Check) {
	c := Check{Name: "config"}
	cfg, err := config.Check(env.Paths.ConfigPath)
	switch {
	case err == nil:
		c.Status, c.Detail = Pass, env.Paths.ConfigPath+" is valid"
	case errors.Is(err, config.ErrNoConfigFile):
		c.Status, c.Detail, c.Fix = Warn, "no config file yet; the defaults apply", "stalewatch install creates it; stalewatch config check shows the defaults"
	default:
		c.Status, c.Detail, c.Fix = Fail, "config invalid: "+err.Error(), "fix the file, then check it with: stalewatch config check"
	}
	return cfg, c
}

// checkDaemonConfig reports whether the running daemon saw an invalid config.
// It returns ok=false when there is nothing to say.
func checkDaemonConfig(st *store.Store, uid int) (Check, bool) {
	v, err := st.GetMeta(store.MetaConfigError)
	if err != nil || v == "" {
		return Check{}, false
	}
	return Check{Name: "daemon config", Status: Warn, Detail: "the daemon is running on its previous settings because: " + v,
		Fix: "fix config.json, then restart the daemon: launchctl kickstart -k gui/" + strconv.Itoa(uid) + "/" + launchd.Label}, true
}

func checkMacOS(env Env) Check {
	c := Check{Name: "macOS"}
	out, err := env.Run("/usr/bin/sw_vers", "-productVersion")
	if err != nil {
		c.Status, c.Detail = Fail, "sw_vers failed: "+err.Error()
		return c
	}
	v := strings.TrimSpace(string(out))
	major, err := strconv.Atoi(strings.SplitN(v, ".", 2)[0])
	switch {
	case err != nil:
		c.Status, c.Detail = Warn, "could not parse macOS version "+strconv.Quote(v)
	case major == TestedMacOSMajor:
		c.Status, c.Detail = Pass, "macOS "+v+" (tested)"
	default:
		c.Status, c.Detail = Warn, "macOS "+v+" is untested (only macOS 14 is tested)"
		c.Fix = "results may be wrong; the compatibility harness in compat/ checks this machine (see README)"
	}
	return c
}

var programRe = regexp.MustCompile(`(?s)<key>ProgramArguments</key>\s*<array>\s*<string>([^<]*)</string>`)

// checkInstalled covers the LaunchAgent: plist present, binary it names present,
// job loaded from that plist.
func checkInstalled(env Env) []Check {
	plistPath := launchd.PlistPath(env.Home)
	installed := Check{Name: "daemon installed"}
	data, err := os.ReadFile(plistPath)
	if err != nil {
		installed.Status, installed.Detail, installed.Fix = Fail, "no LaunchAgent at "+plistPath, "stalewatch install"
	} else if m := programRe.FindSubmatch(data); m == nil {
		installed.Status, installed.Detail, installed.Fix = Fail, plistPath+" has no ProgramArguments", "stalewatch install (rewrites it)"
	} else if _, err := os.Stat(string(m[1])); err != nil {
		installed.Status, installed.Detail, installed.Fix = Fail, "LaunchAgent runs "+string(m[1])+", which does not exist", "stalewatch install (from the binary you want to keep)"
	} else {
		installed.Status, installed.Detail = Pass, plistPath+" runs "+string(m[1])
	}

	loaded := Check{Name: "daemon loaded"}
	target := "gui/" + strconv.Itoa(env.UID) + "/" + launchd.Label
	out, err := env.Run("/bin/launchctl", "print", target)
	if err != nil {
		loaded.Status, loaded.Detail, loaded.Fix = Fail, target+" is not loaded", "stalewatch install (or: launchctl bootstrap gui/"+strconv.Itoa(env.UID)+" "+plistPath+")"
		return []Check{installed, loaded}
	}
	loaded.Status, loaded.Detail = Pass, target+" is loaded"
	for _, line := range strings.Split(string(out), "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "path = "); ok && p != plistPath {
			loaded.Status = Warn
			loaded.Detail = target + " is loaded from " + p + ", not " + plistPath
			loaded.Fix = "another install of stalewatch owns the job; uninstall that one or run stalewatch install here"
		}
	}
	return []Check{installed, loaded}
}

func openDatabase(env Env) (*store.Store, Check) {
	c := Check{Name: "database"}
	st, err := store.OpenReader(env.Paths.DBPath)
	if errors.Is(err, store.ErrNoDatabase) {
		c.Status, c.Detail, c.Fix = Fail, "no database at "+env.Paths.DBPath+": the daemon has never run", "stalewatch install, then wait for the first poll"
		return nil, c
	}
	if err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return nil, c
	}
	problems, err := st.SchemaProblems()
	switch {
	case err != nil:
		c.Status, c.Detail = Fail, "database unreadable: "+err.Error()
		_ = st.Close()
		return nil, c
	case len(problems) > 0:
		c.Status, c.Detail = Warn, "schema is older than this binary: "+strings.Join(problems, ", ")
		c.Fix = "the daemon upgrades it when it restarts: launchctl kickstart -k gui/" + strconv.Itoa(env.UID) + "/" + launchd.Label
	default:
		c.Status, c.Detail = Pass, env.Paths.DBPath+" readable, schema current"
	}
	return st, c
}

func metaUnix(st *store.Store, key string) int64 {
	v, _ := st.GetMeta(key)
	n, _ := strconv.ParseInt(v, 10, 64)
	return n
}

func ago(now time.Time, unix int64) string {
	return format.HumanDuration(now.Sub(time.Unix(unix, 0))) + " ago"
}

func checkFresh(st *store.Store, cfg config.Config, env Env) Check {
	c := Check{Name: "daemon fresh"}
	last := metaUnix(st, store.MetaLastPollAt)
	switch {
	case last == 0:
		c.Status, c.Detail, c.Fix = Fail, "the daemon has never completed a poll", "check "+env.Paths.LogPath+" and "+env.Paths.LogDir+"/launchd.err.log"
	case env.Now.Unix()-last > int64(cfg.DaemonStaleAfterSeconds):
		c.Status, c.Detail, c.Fix = Fail, "last poll "+ago(env.Now, last)+" (stale after "+strconv.Itoa(cfg.DaemonStaleAfterSeconds)+" s)",
			"is it loaded? see the daemon loaded line and "+env.Paths.LogPath
	default:
		c.Status, c.Detail = Pass, "last poll "+ago(env.Now, last)
	}
	return c
}

func checkFseventsd(env Env) Check {
	c := Check{Name: "fseventsd"}
	out, err := env.Run("/usr/bin/pgrep", "-x", "fseventsd")
	fields := strings.Fields(string(out))
	if err != nil || len(fields) == 0 {
		c.Status, c.Detail = Fail, "fseventsd not found by pgrep"
		return c
	}
	pid, _ := strconv.Atoi(fields[0])
	top, err := env.Run("/usr/bin/top", "-l", "1", "-pid", strconv.Itoa(pid), "-stats", "pid,mem,cmprs")
	if err != nil {
		c.Status, c.Detail = Fail, fmt.Sprintf("pid %d found, but top failed: %v", pid, err)
		return c
	}
	m, err := fseventsd.ParseTop(string(top), pid)
	if err != nil {
		c.Status, c.Detail = Fail, fmt.Sprintf("pid %d found, but its memory could not be read from top: %v", pid, err)
		return c
	}
	c.Status, c.Detail = Pass, fmt.Sprintf("pid %d, memory footprint %s (read with top)", pid, format.HumanBytes(m.FootprintBytes))
	return c
}

// checkStateLog judges unified-log access from the daemon's own record: the
// last successful `log show` query and the newest state record it stored.
// Doctor does not run `log show` itself (it costs 1-2 s of CPU).
func checkStateLog(st *store.Store, env Env) Check {
	c := Check{Name: "state log"}
	lastQuery := metaUnix(st, store.MetaLastLogQueryAt)
	if lastQuery == 0 {
		c.Status, c.Detail, c.Fix = Warn, "the daemon has not completed a unified-log query yet", "wait a few minutes; errors appear in "+env.Paths.LogPath
		return c
	}
	g, err := st.LatestGlobalState()
	if err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return c
	}
	if g == nil {
		c.Status, c.Detail = Warn, "log readable (last query "+ago(env.Now, lastQuery)+"), but no fseventsd state record seen yet; they appear irregularly"
		return c
	}
	c.Status = Pass
	c.Detail = fmt.Sprintf("log readable (last query %s); last state record %s, string_table_count %d", ago(env.Now, lastQuery), ago(env.Now, g.LoggedAtMs/1000), g.StringTableCount)
	return c
}

func checkProbe(st *store.Store, cfg config.Config, env Env) Check {
	c := Check{Name: "delivery probe"}
	if cfg.ProbeIntervalSeconds == 0 {
		c.Status, c.Detail = Pass, "disabled (probe_interval_seconds is 0)"
		return c
	}
	rows, err := st.RecentProbes(probe.KindFresh, 1)
	if err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return c
	}
	if len(rows) == 0 {
		c.Status, c.Detail, c.Fix = Warn, "no probe has run yet", "the daemon probes every "+strconv.Itoa(cfg.ProbeIntervalSeconds)+" s"
		return c
	}
	p := rows[0]
	if !p.OK {
		c.Status, c.Detail = Fail, "last probe "+ago(env.Now, p.ProbedAt)+" got no file event: "+p.Detail
		c.Fix = "fseventsd is not delivering events to new streams; see stalewatch status, consider stalewatch restart"
		return c
	}
	c.Status, c.Detail = Pass, fmt.Sprintf("last probe %s delivered in %d ms", ago(env.Now, p.ProbedAt), p.LatencyMs)
	return c
}

// checkChurn judges the churn stream from what the daemon stored: whether it
// says the stream is open (meta churn_stream_*, rewritten every poll) and
// whether churn intervals are being stored on schedule.
func checkChurn(st *store.Store, cfg config.Config, env Env) Check {
	c := Check{Name: "churn"}
	if !cfg.Churn.Enabled {
		c.Status, c.Detail = Pass, "disabled (churn.enabled is false)"
		return c
	}
	state, _ := st.GetMeta(store.MetaChurnStreamState)
	since := metaUnix(st, store.MetaChurnStreamSince)
	reason, _ := st.GetMeta(store.MetaChurnStreamReason)
	interval := int64(cfg.Churn.IntervalSeconds)
	switch state {
	case "":
		c.Status, c.Detail, c.Fix = Warn, "the daemon has not reported a churn stream yet", "wait a minute; a daemon older than this binary does not report it (reinstall with stalewatch install)"
		return c
	case "disabled":
		c.Status, c.Detail, c.Fix = Warn, "enabled in config, but the running daemon has churn off", "restart the daemon: launchctl kickstart -k gui/"+strconv.Itoa(env.UID)+"/"+launchd.Label
		return c
	case "down":
		c.Status, c.Detail, c.Fix = Fail, "churn stream down for "+format.HumanDuration(env.Now.Sub(time.Unix(since, 0)))+": "+reason, "the daemon retries every poll; see "+env.Paths.LogPath
		return c
	}
	sum, err := st.ChurnSummarySince(since)
	if err != nil {
		c.Status, c.Detail = Fail, err.Error()
		return c
	}
	// Allow one interval plus a few polls of slack before calling it late.
	late := interval + 3*int64(cfg.PollIntervalSeconds)
	switch {
	case sum.Intervals == 0 && env.Now.Unix()-since <= late:
		c.Status, c.Detail = Pass, fmt.Sprintf("stream open for %s; first interval due within %s", format.HumanDuration(env.Now.Sub(time.Unix(since, 0))), format.HumanDuration(time.Duration(interval)*time.Second))
	case sum.Intervals == 0:
		c.Status, c.Detail, c.Fix = Warn, "stream open for "+format.HumanDuration(env.Now.Sub(time.Unix(since, 0)))+", but no churn interval stored yet", "see "+env.Paths.LogPath
	case env.Now.Unix()-sum.LastAt > late:
		c.Status, c.Detail, c.Fix = Warn, "stream open, but the last churn interval was stored "+ago(env.Now, sum.LastAt), "see "+env.Paths.LogPath
	default:
		c.Status, c.Detail = Pass, fmt.Sprintf("stream open for %s; %d intervals stored since it opened, last %s (%d events)", format.HumanDuration(env.Now.Sub(time.Unix(since, 0))), sum.Intervals, ago(env.Now, sum.LastAt), sum.Events)
	}
	return c
}

// checkServices validates the declared services without running anything
// (services.Check: each directory exists; a missing match pattern is a note).
func checkServices(cfg config.Config, cfgCheck Check, env Env) Check {
	c := Check{Name: "services"}
	if cfgCheck.Status == Fail {
		c.Status, c.Detail = Warn, "skipped: config invalid (see the config line)"
		return c
	}
	if len(cfg.Services) == 0 {
		c.Status, c.Detail = Pass, "none declared (optional: services in config.json, see stalewatch services check)"
		return c
	}
	var problems, notes []string
	for _, p := range services.Check(cfg.Services, env.Home) {
		if strings.Contains(p, "note:") {
			notes = append(notes, p)
		} else {
			problems = append(problems, p)
		}
	}
	if len(problems) > 0 {
		c.Status, c.Detail, c.Fix = Fail, strings.Join(problems, "; "), "fix the declarations, then run: stalewatch services check"
		return c
	}
	c.Status, c.Detail = Pass, fmt.Sprintf("%d declared, all valid", len(cfg.Services))
	if len(notes) > 0 {
		c.Detail += "; " + strings.Join(notes, "; ")
	}
	return c
}

func checkHelper(cfg config.Config, env Env) Check {
	c := Check{Name: "auto-restart"}
	present := env.HelperInstalled()
	switch {
	case cfg.AutoRestart.Enabled && present:
		c.Status, c.Detail = Pass, "enabled; sudoers helper installed"
	case cfg.AutoRestart.Enabled:
		c.Status, c.Detail, c.Fix = Warn, "enabled in config, but the sudoers helper is missing, so it cannot act", "stalewatch install-helper"
	case present:
		c.Status, c.Detail = Pass, "off (default); sudoers helper installed, so stalewatch restart needs no password"
	default:
		c.Status, c.Detail = Pass, "off (default); sudoers helper not installed (optional: stalewatch install-helper)"
	}
	return c
}

func checkClaude(env Env) Check {
	c := Check{Name: "Claude Code"}
	in, err := claudesetup.Inspect(env.ClaudeSettingsPath)
	if err != nil {
		c.Status, c.Detail = Warn, err.Error()
		return c
	}
	if !in.Any() {
		c.Status, c.Detail = Pass, "not set up (optional: stalewatch setup claude-code)"
		return c
	}
	var missing []string
	for _, e := range claudesetup.Events {
		if in.Hooks[e] == "" {
			missing = append(missing, e+" hook")
		}
	}
	if in.StatusLine == "" {
		missing = append(missing, "status line")
	}
	for _, cmd := range []string{in.Hooks["SessionStart"], in.Hooks["UserPromptSubmit"], in.StatusLine} {
		prog := strings.Trim(strings.Fields(cmd + " x")[0], `"'`)
		if cmd != "" && strings.HasPrefix(prog, "/") {
			if _, err := os.Stat(prog); err != nil {
				c.Status, c.Detail, c.Fix = Warn, "settings run "+prog+", which does not exist", "stalewatch setup claude-code --remove, then stalewatch setup claude-code"
				return c
			}
		}
	}
	if len(missing) > 0 {
		c.Status, c.Detail, c.Fix = Warn, "partly set up; missing "+strings.Join(missing, ", "), "stalewatch setup claude-code"
		return c
	}
	c.Status, c.Detail = Pass, "SessionStart and UserPromptSubmit hooks and status line set"
	return c
}

// Render prints the report as aligned text.
func Render(w io.Writer, r Report, color bool) {
	fmt.Fprintf(w, "stalewatch doctor (%s)\n\n", r.Version)
	for _, c := range r.Checks {
		// Pad the status to its column first, then colour it, so the escape
		// codes do not count toward the width.
		fmt.Fprintf(w, "%s  %-16s %s\n", paintStatus(color, c.Status, fmt.Sprintf("%-4s", c.Status)), c.Name, c.Detail)
		if c.Fix != "" && c.Status != Pass {
			fmt.Fprintf(w, "      %-16s fix: %s\n", "", c.Fix)
		}
	}
	fails, warns := 0, 0
	for _, c := range r.Checks {
		switch c.Status {
		case Fail:
			fails++
		case Warn:
			warns++
		}
	}
	fmt.Fprintf(w, "\n%d failed, %d warnings (exit %d)\n", fails, warns, r.ExitCode)
}

// paintStatus colours padded, the already-padded text of a check status:
// pass green, warn yellow, fail red.
func paintStatus(color bool, status, padded string) string {
	switch status {
	case Pass:
		return format.Green(color, padded)
	case Warn:
		return format.Yellow(color, padded)
	case Fail:
		return format.Red(color, padded)
	}
	return padded
}
