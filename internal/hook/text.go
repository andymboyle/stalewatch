// text.go turns session.Facts into the notes the hook may add to Claude's
// context. Each note has a Key; the hook says a note at most once per session
// (see state.go), so the key decides what counts as "the same occurrence":
//
//	stale:<fseventsd pid@start>          once per fseventsd instance
//	alert:<kind>:<fseventsd pid@start>   once per alert kind per instance
//	daemon_down                          once per outage (cleared when fresh again)
//	config_invalid:<reason>              once per distinct config problem
//
// The wording follows the Claude Code docs' advice for additionalContext:
// factual statements about the environment rather than out-of-band commands,
// which Claude may otherwise treat as prompt injection.
package hook

import (
	"fmt"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/session"
	"github.com/andymboyle/stalewatch/internal/store"
)

// KeyDaemonDown is the state key of the daemon-down note.
const KeyDaemonDown = "daemon_down"

// Note is one thing the hook may say.
type Note struct {
	Key  string
	Text string
}

// Notes returns every note that applies to f, in a fixed order: daemon down,
// config invalid, stale session, then alerts. Pure; the once-only filter is applied by the caller.
func Notes(f session.Facts) []Note {
	var out []Note
	if f.DaemonDown {
		out = append(out, Note{Key: KeyDaemonDown, Text: daemonDownText(f)})
	}
	if f.ConfigError != "" {
		out = append(out, Note{Key: "config_invalid:" + f.ConfigError, Text: configInvalidText(f)})
	}
	if f.Stale {
		out = append(out, Note{Key: "stale:" + f.InstanceKey, Text: staleText(f)})
	}
	for _, a := range f.Alerts {
		out = append(out, Note{Key: "alert:" + a.Kind + ":" + f.InstanceKey, Text: alertText(f, a)})
	}
	return out
}

func stamp(t time.Time) string {
	return t.Local().Format("2006-01-02 15:04 MST")
}

// restartCause explains what started the live fseventsd, from the daemon's
// instances.restart_source.
func restartCause(f session.Facts) string {
	switch f.RestartSource {
	case store.SourceManual:
		return "restarted by the user with `stalewatch restart`"
	case store.SourceAuto:
		if f.RestartReason != "" {
			return "restarted automatically by stalewatch: " + f.RestartReason
		}
		return "restarted automatically by stalewatch"
	case store.SourceExternal:
		return "restart not caused by stalewatch: macOS, a crash or someone else"
	default:
		return "cause unknown: stalewatch was not recording at the time"
	}
}

// staleText claims deafness only when the session's runtime is classified
// deaf; for an unknown runtime it says the watchers may be deaf and why it
// cannot tell. (Evaluate never marks a "survives" session stale.)
func staleText(f session.Facts) string {
	head := fmt.Sprintf("stalewatch: the macOS file-event daemon (fseventsd) restarted at %s (%s). "+
		"This Claude Code session (pid %d) started at %s, before that restart. ",
		stamp(f.Fseventsd.StartedAt), restartCause(f), f.Session.PID, stamp(f.Session.StartedAt))
	if f.SessionRuntime.Expectation == classify.Deaf {
		return head + fmt.Sprintf("Its runtime (%s: %s) is one whose file watchers were observed to go silently deaf after such a restart, "+
			"so file watchers in this session and in any dev servers, watch-mode builds, test watchers or language servers it started earlier are expected to be deaf: "+
			"they keep running but receive no file events and report no error. Those processes need a restart if the task depends on them; "+
			"`stalewatch stale` lists affected processes by terminal and worktree. "+
			"This Claude Code tab itself needs a restart to pick up outside changes to settings, skills or CLAUDE.md, which the user should be told.",
			f.SessionRuntime.Family, f.SessionRuntime.Signal)
	}
	runtime := "could not be identified"
	if f.SessionRuntime.Family != "" {
		runtime = fmt.Sprintf("is %s (%s), which has not been measured", f.SessionRuntime.Family, f.SessionRuntime.Signal)
	}
	return head + fmt.Sprintf("Its runtime %s, so stalewatch cannot tell whether its own file watchers survived; node and bun watchers are known to go silently deaf after such a restart. "+
		"Dev servers, watch-mode builds, test watchers or language servers it started earlier may be deaf and need a restart if the task depends on them; "+
		"`stalewatch stale` lists them with the expected behaviour of each. "+
		"If outside changes to settings, skills or CLAUDE.md are not picked up, restarting this Claude Code tab fixes it, which the user should be told.",
		runtime)
}

// clearsButDeafens is the shared tail of every alert note.
const clearsButDeafens = "Restarting fseventsd clears this, but every running node and bun file watcher " +
	"(Claude Code sessions, dev servers, watch-mode tools) then goes silently deaf until that process is restarted. " +
	"When to run `stalewatch restart` is the user's decision; it is not something to run on the agent's own initiative."

func alertText(f session.Facts, a session.Alert) string {
	inst := fmt.Sprintf("fseventsd pid %d, running since %s", f.Fseventsd.PID, stamp(f.Fseventsd.StartedAt))
	var what string
	switch a.Kind {
	case session.AlertMemory:
		what = fmt.Sprintf("fseventsd memory footprint is %s, over the %s alert threshold (%s).", format.HumanBytes(a.Value), format.HumanBytes(a.Threshold), inst)
	case session.AlertStringTable:
		what = fmt.Sprintf("fseventsd reports string_table_count %d, over the %d alert threshold (%s).", a.Value, a.Threshold, inst)
	case session.AlertTableTooLarge:
		what = fmt.Sprintf("fseventsd logged \"event table has grown too large\" %d times (%s); it may be dropping or coalescing file events.", a.Value, inst)
	case session.AlertProbeFailures:
		what = fmt.Sprintf("the last %d stalewatch delivery probes failed (alert threshold %d): fseventsd is not delivering file events to new streams (%s).", a.Value, a.Threshold, inst)
	default:
		what = fmt.Sprintf("alert %s is active (%s).", a.Kind, inst)
	}
	return "stalewatch alert: " + what + " " + clearsButDeafens
}

func daemonDownText(f session.Facts) string {
	age := "it has never recorded a poll"
	if f.SecondsSincePoll >= 0 {
		age = "its last poll was " + format.HumanDuration(time.Duration(f.SecondsSincePoll)*time.Second) + " ago"
	}
	return "stalewatch: the stalewatch daemon appears stopped (" + age + "), so its fseventsd memory, alert and restart data is out of date and not reliable. " +
		"`stalewatch status` shows the details."
}

func configInvalidText(f session.Facts) string {
	return "stalewatch: config invalid: " + f.ConfigError + ". stalewatch keeps running on its previous settings (or the defaults) until the file is fixed; " +
		"`stalewatch config check` shows the problem. This is the user's file to fix."
}
