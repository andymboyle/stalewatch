// Package autorestart decides whether the daemon should restart fseventsd on its
// own, and performs that restart through the sudoers helper.
//
// Decide is a pure function of the config and what the daemon observed this
// poll, so every combination (enabled, helper present, thresholds, min interval,
// each trigger) is table-tested. Execute does the side effects through injected
// functions, so no test ever runs sudo or killall. The daemon (the only database
// writer) records the outcome and sends the notification.
package autorestart

import (
	"fmt"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
)

// Actions returned by Decide.
const (
	ActionNone        = "none"         // no trigger fired, or auto-restart is disabled
	ActionRestart     = "restart"      // run the restart now
	ActionNoHelper    = "no_helper"    // a trigger fired but the sudoers helper is missing
	ActionMinInterval = "min_interval" // a trigger fired but the last attempt is too recent
)

// Trigger names, stored as the restart reason prefix and used in notifications.
const (
	TriggerMemory        = "memory"
	TriggerTableTooLarge = "table_too_large"
	TriggerProbeFailures = "probe_failures"
)

// Input is what the daemon knows this poll. FootprintBytes is -1 when no sample
// was taken this poll. LastAttemptAt is 0 when no automatic restart was ever
// attempted.
type Input struct {
	Cfg                      config.AutoRestart
	ProbeFailureThreshold    int
	HelperInstalled          bool
	FootprintBytes           int64
	TableTooLargeThisInst    int
	ConsecutiveProbeFailures int
	LastAttemptAt            int64
	Now                      int64
}

// Decision is Decide's answer. Trigger and Reason are set whenever a trigger
// fired, even when the action is not ActionRestart, so the daemon can say why it
// wanted to restart.
type Decision struct {
	Action  string
	Trigger string
	Reason  string
}

// Decide applies the rules in a fixed order: disabled -> none; first firing
// trigger (memory, then table too large, then probe failures); no trigger ->
// none; helper missing -> no_helper; last attempt within min interval ->
// min_interval; otherwise restart.
func Decide(in Input) Decision {
	if !in.Cfg.Enabled {
		return Decision{Action: ActionNone}
	}
	d := Decision{Action: ActionNone}
	switch {
	case in.FootprintBytes >= in.Cfg.MemoryBytes:
		d.Trigger = TriggerMemory
		d.Reason = fmt.Sprintf("fseventsd footprint %s >= %s", format.HumanBytes(in.FootprintBytes), format.HumanBytes(in.Cfg.MemoryBytes))
	case in.Cfg.OnTableTooLarge && in.TableTooLargeThisInst > 0:
		d.Trigger = TriggerTableTooLarge
		d.Reason = fmt.Sprintf("fseventsd logged \"event table has grown too large\" (%d times this instance)", in.TableTooLargeThisInst)
	case in.Cfg.OnProbeFailures && in.ProbeFailureThreshold > 0 && in.ConsecutiveProbeFailures >= in.ProbeFailureThreshold:
		d.Trigger = TriggerProbeFailures
		d.Reason = fmt.Sprintf("%d consecutive delivery probe failures", in.ConsecutiveProbeFailures)
	default:
		return d
	}
	switch {
	case !in.HelperInstalled:
		d.Action = ActionNoHelper
	case in.LastAttemptAt > 0 && in.Now-in.LastAttemptAt < int64(in.Cfg.MinIntervalSeconds):
		d.Action = ActionMinInterval
	default:
		d.Action = ActionRestart
	}
	return d
}

// Deps are Execute's side effects. Real runs pass helper.Kill bound to
// helper.ExecRunner, fseventsd.CurrentInstance and time.Sleep.
type Deps struct {
	Kill            func() error
	CurrentInstance func() (fseventsd.Instance, error)
	Sleep           func(time.Duration)
}

// Execute kills fseventsd via the helper and waits (polling once a second, up to
// waitFor) for launchd to start a new instance, which it returns.
func Execute(old fseventsd.Instance, deps Deps, waitFor time.Duration) (fseventsd.Instance, error) {
	if err := deps.Kill(); err != nil {
		return fseventsd.Instance{}, err
	}
	for waited := time.Duration(0); ; waited += time.Second {
		inst, err := deps.CurrentInstance()
		if err == nil && (inst.PID != old.PID || !inst.StartedAt.Equal(old.StartedAt)) {
			return inst, nil
		}
		if waited >= waitFor {
			return fseventsd.Instance{}, fmt.Errorf("no new fseventsd instance within %s after killall (old pid %d)", waitFor, old.PID)
		}
		deps.Sleep(time.Second)
	}
}
