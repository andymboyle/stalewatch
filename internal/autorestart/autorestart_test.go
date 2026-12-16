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

func TestDecideDefer(t *testing.T) {
	const gib = int64(1 << 30)
	base := config.AutoRestart{Enabled: true, MemoryBytes: 4 * gib, OnTableTooLarge: true, MinIntervalSeconds: 6 * 3600,
		DeferWhenBusy: true, MaxDeferSeconds: 1800, ForceMemoryBytes: 8 * gib}
	noDefer := base
	noDefer.DeferWhenBusy = false
	noCeiling := base
	noCeiling.ForceMemoryBytes = 0
	busy := []Busy{{Kind: "process", Name: "vitest", PID: 42, Detail: "node vitest run"}}
	loadBusy := []Busy{{Kind: "load", Name: "load", Detail: "1-min load 30.0 > 21.0 (1.50 x 14 cores)"}}
	const now = int64(100_000)

	cases := []struct {
		name     string
		in       Input
		action   string
		forced   string
		deferred int64
	}{
		{"quiet: restart", Input{Cfg: base, HelperInstalled: true, FootprintBytes: 5 * gib, Now: now}, ActionRestart, "", 0},
		{"busy process: defer", Input{Cfg: base, HelperInstalled: true, FootprintBytes: 5 * gib, Busy: busy, Now: now}, ActionDefer, "", 0},
		{"busy load: defer", Input{Cfg: base, HelperInstalled: true, FootprintBytes: 5 * gib, Busy: loadBusy, Now: now}, ActionDefer, "", 0},
		{"busy, deferral off: restart", Input{Cfg: noDefer, HelperInstalled: true, FootprintBytes: 5 * gib, Busy: busy, Now: now}, ActionRestart, "", 0},
		{"busy, pending under cap: defer", Input{Cfg: base, HelperInstalled: true, FootprintBytes: 5 * gib, Busy: busy, PendingSince: now - 1799, Now: now}, ActionDefer, "", 1799},
		{"busy, pending exactly at cap: forced", Input{Cfg: base, HelperInstalled: true, FootprintBytes: 5 * gib, Busy: busy, PendingSince: now - 1800, Now: now}, ActionRestart, ForcedMaxDefer, 1800},
		{"busy, at hard ceiling: forced", Input{Cfg: base, HelperInstalled: true, FootprintBytes: 8 * gib, Busy: busy, Now: now}, ActionRestart, ForcedMemoryLimit, 0},
		{"busy, just under ceiling: defer", Input{Cfg: base, HelperInstalled: true, FootprintBytes: 8*gib - 1, Busy: busy, Now: now}, ActionDefer, "", 0},
		{"busy, ceiling off: defer", Input{Cfg: noCeiling, HelperInstalled: true, FootprintBytes: 50 * gib, Busy: busy, Now: now}, ActionDefer, "", 0},
		{"ceiling wins over max defer", Input{Cfg: base, HelperInstalled: true, FootprintBytes: 9 * gib, Busy: busy, PendingSince: now - 5000, Now: now}, ActionRestart, ForcedMemoryLimit, 5000},
		{"quiet after waiting: restart with deferral time", Input{Cfg: base, HelperInstalled: true, FootprintBytes: 5 * gib, PendingSince: now - 600, Now: now}, ActionRestart, "", 600},
		{"table trigger, busy: defer", Input{Cfg: base, HelperInstalled: true, FootprintBytes: -1, TableTooLargeThisInst: 1, Busy: busy, Now: now}, ActionDefer, "", 0},
		{"busy but no trigger: none", Input{Cfg: base, HelperInstalled: true, FootprintBytes: 1 * gib, Busy: busy, Now: now}, ActionNone, "", 0},
		{"busy, helper missing: no_helper wins", Input{Cfg: base, FootprintBytes: 5 * gib, Busy: busy, Now: now}, ActionNoHelper, "", 0},
		{"busy, min interval wins", Input{Cfg: base, HelperInstalled: true, FootprintBytes: 5 * gib, Busy: busy, LastAttemptAt: now - 60, Now: now}, ActionMinInterval, "", 0},
		{"disabled ignores busy", Input{Cfg: config.AutoRestart{}, HelperInstalled: true, FootprintBytes: 50 * gib, Busy: busy, Now: now}, ActionNone, "", 0},
	}
	for _, c := range cases {
		d := Decide(c.in)
		if d.Action != c.action || d.Forced != c.forced || d.DeferredSeconds != c.deferred {
			t.Errorf("%s: got %+v, want action %s forced %q deferred %d", c.name, d, c.action, c.forced, c.deferred)
		}
		if (d.Action == ActionDefer || d.Forced != "") && d.BusyReason == "" {
			t.Errorf("%s: deferral or force without busy reason", c.name)
		}
	}
}

func TestClassifyBusy(t *testing.T) {
	matchers, err := CompileBusy(config.Default().AutoRestart.BusyPatterns)
	if err != nil {
		t.Fatal(err)
	}
	cmdlines := map[int]string{
		1:  "node /work/app/node_modules/.bin/vitest run",
		2:  "node /work/app/node_modules/.bin/vitest --watch",
		3:  "node /work/app/node_modules/.bin/tsc --noEmit",
		4:  "node /work/app/node_modules/.bin/tsc --watch",
		5:  "node /work/app/node_modules/.bin/tsc -w -p .",
		6:  "/opt/homebrew/bin/go test ./...",
		7:  "/tmp/go-build123/b001/store.test -test.v",
		8:  "bun install",
		9:  "npm ci",
		10: "pnpm install --frozen-lockfile",
		11: "docker buildx build .",
		12: "cargo build --release",
		13: "cargo watch -x run",
		14: "node /work/app/node_modules/.bin/next dev",
		15: "node /work/app/node_modules/.bin/vite",
		16: "bun run dev",
		17: "/usr/local/bin/playwright test",
		18: "jest --watchAll",
		19: "stalewatch daemon go test", // self, skipped
	}
	got := Classify(Snapshot{Cmdlines: cmdlines, Load1: 5, Cores: 14}, matchers, 1.5, 19)
	var pids []int
	for _, b := range got {
		pids = append(pids, b.PID)
	}
	want := []int{1, 3, 6, 7, 8, 9, 10, 11, 12, 17}
	if len(pids) != len(want) {
		t.Fatalf("busy pids = %v, want %v (%+v)", pids, want, got)
	}
	for i := range want {
		if pids[i] != want[i] {
			t.Fatalf("busy pids = %v, want %v", pids, want)
		}
	}
	if s := Summary(got); s != "cargo, docker build, go test, go test binary, package install, playwright test, tsc, vitest" {
		t.Errorf("summary = %q", s)
	}

	load := Classify(Snapshot{Cmdlines: map[int]string{}, Load1: 21.5, Cores: 14}, matchers, 1.5, 0)
	if len(load) != 1 || load[0].Kind != "load" {
		t.Errorf("load busy = %+v", load)
	}
	if notLoad := Classify(Snapshot{Load1: 21.0, Cores: 14}, matchers, 1.5, 0); len(notLoad) != 0 {
		t.Errorf("load exactly at limit should not be busy: %+v", notLoad)
	}
	if off := Classify(Snapshot{Load1: 99, Cores: 14}, matchers, 0, 0); len(off) != 0 {
		t.Errorf("fraction 0 disables the load rule: %+v", off)
	}
}

func TestParseLoadavg(t *testing.T) {
	v, err := ParseLoadavg("{ 23.23 17.25 12.26 }\n")
	if err != nil || v != 23.23 {
		t.Fatalf("got %v %v", v, err)
	}
	if _, err := ParseLoadavg("garbage"); err == nil {
		t.Fatal("want error")
	}
}
