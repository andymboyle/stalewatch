package autorestart

import (
	"errors"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
)

func TestDecide(t *testing.T) {
	const gib = int64(1 << 30)
	on := config.AutoRestart{Enabled: true, MemoryBytes: 4 * gib, OnTableTooLarge: true, OnProbeFailures: true, MinIntervalSeconds: 6 * 3600}
	off := on
	off.Enabled = false
	noTable := on
	noTable.OnTableTooLarge = false
	noProbe := on
	noProbe.OnProbeFailures = false
	const now = int64(100_000)

	cases := []struct {
		name    string
		in      Input
		action  string
		trigger string
	}{
		{"disabled, memory over", Input{Cfg: off, HelperInstalled: true, FootprintBytes: 9 * gib}, ActionNone, ""},
		{"disabled, everything firing", Input{Cfg: off, HelperInstalled: true, FootprintBytes: 9 * gib, TableTooLargeThisInst: 3, ConsecutiveProbeFailures: 9, ProbeFailureThreshold: 3}, ActionNone, ""},
		{"enabled, nothing firing", Input{Cfg: on, HelperInstalled: true, FootprintBytes: 2 * gib, ProbeFailureThreshold: 3, ConsecutiveProbeFailures: 2}, ActionNone, ""},
		{"memory unknown this poll", Input{Cfg: on, HelperInstalled: true, FootprintBytes: -1}, ActionNone, ""},
		{"memory exactly at threshold", Input{Cfg: on, HelperInstalled: true, FootprintBytes: 4 * gib}, ActionRestart, TriggerMemory},
		{"memory just under threshold", Input{Cfg: on, HelperInstalled: true, FootprintBytes: 4*gib - 1}, ActionNone, ""},
		{"memory, helper missing", Input{Cfg: on, FootprintBytes: 5 * gib}, ActionNoHelper, TriggerMemory},
		{"memory, within min interval", Input{Cfg: on, HelperInstalled: true, FootprintBytes: 5 * gib, LastAttemptAt: now - 6*3600 + 1, Now: now}, ActionMinInterval, TriggerMemory},
		{"memory, exactly min interval later", Input{Cfg: on, HelperInstalled: true, FootprintBytes: 5 * gib, LastAttemptAt: now - 6*3600, Now: now}, ActionRestart, TriggerMemory},
		{"helper missing beats min interval", Input{Cfg: on, FootprintBytes: 5 * gib, LastAttemptAt: now - 10, Now: now}, ActionNoHelper, TriggerMemory},
		{"table too large", Input{Cfg: on, HelperInstalled: true, TableTooLargeThisInst: 1, FootprintBytes: -1}, ActionRestart, TriggerTableTooLarge},
		{"table too large, trigger off", Input{Cfg: noTable, HelperInstalled: true, TableTooLargeThisInst: 1, FootprintBytes: -1}, ActionNone, ""},
		{"table too large, helper missing", Input{Cfg: on, TableTooLargeThisInst: 2, FootprintBytes: -1}, ActionNoHelper, TriggerTableTooLarge},
		{"table too large, min interval", Input{Cfg: on, HelperInstalled: true, TableTooLargeThisInst: 2, FootprintBytes: -1, LastAttemptAt: now - 60, Now: now}, ActionMinInterval, TriggerTableTooLarge},
		{"probe failures at threshold", Input{Cfg: on, HelperInstalled: true, FootprintBytes: -1, ProbeFailureThreshold: 3, ConsecutiveProbeFailures: 3}, ActionRestart, TriggerProbeFailures},
		{"probe failures below threshold", Input{Cfg: on, HelperInstalled: true, FootprintBytes: -1, ProbeFailureThreshold: 3, ConsecutiveProbeFailures: 2}, ActionNone, ""},
		{"probe failures, trigger off (default)", Input{Cfg: noProbe, HelperInstalled: true, FootprintBytes: -1, ProbeFailureThreshold: 3, ConsecutiveProbeFailures: 7}, ActionNone, ""},
		{"probe failures, helper missing", Input{Cfg: on, FootprintBytes: -1, ProbeFailureThreshold: 3, ConsecutiveProbeFailures: 3}, ActionNoHelper, TriggerProbeFailures},
		{"memory wins over other triggers", Input{Cfg: on, HelperInstalled: true, FootprintBytes: 5 * gib, TableTooLargeThisInst: 1, ProbeFailureThreshold: 3, ConsecutiveProbeFailures: 3}, ActionRestart, TriggerMemory},
		{"table wins over probes", Input{Cfg: on, HelperInstalled: true, FootprintBytes: -1, TableTooLargeThisInst: 1, ProbeFailureThreshold: 3, ConsecutiveProbeFailures: 3}, ActionRestart, TriggerTableTooLarge},
		{"never attempted ignores min interval", Input{Cfg: on, HelperInstalled: true, FootprintBytes: 5 * gib, LastAttemptAt: 0, Now: 10}, ActionRestart, TriggerMemory},
	}
	for _, c := range cases {
		d := Decide(c.in)
		if d.Action != c.action || d.Trigger != c.trigger {
			t.Errorf("%s: got %+v, want action %s trigger %q", c.name, d, c.action, c.trigger)
		}
		if d.Trigger != "" && d.Reason == "" {
			t.Errorf("%s: trigger without reason", c.name)
		}
	}
}

func TestExecuteWaitsForNewInstance(t *testing.T) {
	old := fseventsd.Instance{PID: 312, StartedAt: time.Unix(1000, 0)}
	fresh := fseventsd.Instance{PID: 4242, StartedAt: time.Unix(2000, 0)}
	killed, calls := false, 0
	deps := Deps{
		Kill: func() error { killed = true; return nil },
		CurrentInstance: func() (fseventsd.Instance, error) {
			calls++
			switch calls {
			case 1:
				return old, nil
			case 2:
				return fseventsd.Instance{}, errors.New("pgrep: not running yet")
			default:
				return fresh, nil
			}
		},
		Sleep: func(time.Duration) {},
	}
	got, err := Execute(old, deps, 90*time.Second)
	if err != nil || !killed || got != fresh || calls != 3 {
		t.Fatalf("got %+v err %v killed %v calls %d", got, err, killed, calls)
	}
}

func TestExecuteKillFailureStops(t *testing.T) {
	deps := Deps{
		Kill: func() error { return errors.New("sudo: a password is required") },
		CurrentInstance: func() (fseventsd.Instance, error) {
			t.Fatal("must not poll after a failed kill")
			return fseventsd.Instance{}, nil
		},
		Sleep: func(time.Duration) {},
	}
	if _, err := Execute(fseventsd.Instance{PID: 1}, deps, time.Minute); err == nil {
		t.Fatal("expected error")
	}
}

func TestExecuteTimesOut(t *testing.T) {
	old := fseventsd.Instance{PID: 312, StartedAt: time.Unix(1000, 0)}
	slept := 0
	deps := Deps{
		Kill:            func() error { return nil },
		CurrentInstance: func() (fseventsd.Instance, error) { return old, nil },
		Sleep:           func(time.Duration) { slept++ },
	}
	if _, err := Execute(old, deps, 5*time.Second); err == nil || slept != 5 {
		t.Fatalf("err %v slept %d", err, slept)
	}
}
