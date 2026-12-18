package report

import (
	"encoding/json"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
	"github.com/andymboyle/stalewatch/internal/probe"
	"github.com/andymboyle/stalewatch/internal/procs"
	"github.com/andymboyle/stalewatch/internal/store"
)

// fixture builds a database and matching live snapshot:
//
//	fseventsd pid 4242 started at T (restart observed; previous pid 312)
//	pid 100 zsh   ttys001, untracked, parent of 101   (started T-2h)
//	pid 101 node  ttys001, tracked, started T-1h      -> possibly stale
//	pid 200 claude ttys002, tracked, started T+10m    -> fine
//	pid 201 zsh   ttys002, untracked child of 200     (started T+11m)
//	pid 300 vite  tracked in db but no longer running -> ignored
//	pid 400 Finder ??, tracked via client state, started T-5d, listed in a client
//	              dump logged by pid 4242 at T+5m        -> re-registered, fine
func fixture(t *testing.T) (*store.Store, Live) {
	t.Helper()
	st, err := store.OpenWriter(filepath.Join(t.TempDir(), "stalewatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	T := time.Date(2026, 12, 15, 10, 59, 37, 0, time.Local)
	now := T.Add(2 * time.Hour)

	if _, _, err := st.RecordInstance(312, T.Add(-72*time.Hour).Unix(), T.Add(-72*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	inst, restart, err := st.RecordInstance(4242, T.Unix(), T.Add(20*time.Second).Unix())
	if err != nil || !restart {
		t.Fatalf("instance: %v %v", restart, err)
	}
	if err := st.InsertMemorySample(store.MemorySample{SampledAt: now.Add(-50 * time.Minute).Unix(), InstanceID: inst.ID, FootprintBytes: 100 << 20}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertMemorySample(store.MemorySample{SampledAt: now.Add(-10 * time.Second).Unix(), InstanceID: inst.ID, FootprintBytes: 2 << 30, CompressedBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.InsertGlobalState(store.GlobalState{LoggedAtMs: now.Add(-time.Minute).UnixMilli(), DaemonPID: 4242, NumClients: 250, StringTableCount: 5000}); err != nil {
		t.Fatal(err)
	}
	if err := st.SetMeta(store.MetaLastPollAt, strconv.FormatInt(now.Add(-5*time.Second).Unix(), 10)); err != nil {
		t.Fatal(err)
	}
	rows := []store.Process{
		{PID: 101, StartedAt: T.Add(-time.Hour).Unix(), PPID: 100, Name: "node", Cmdline: "node server.js", Worktree: "/w/project", TTY: "ttys001", Reason: "name"},
		{PID: 200, StartedAt: T.Add(10 * time.Minute).Unix(), PPID: 1, Name: "claude", Cmdline: "claude", Worktree: "/w/other", TTY: "ttys002", Reason: "name"},
		{PID: 300, StartedAt: T.Add(-3 * time.Hour).Unix(), PPID: 1, Name: "vite", Cmdline: "vite", TTY: "ttys003", Reason: "name"},
		{PID: 400, StartedAt: T.Add(-120 * time.Hour).Unix(), PPID: 1, Name: "Finder", TTY: "??", Reason: "client_state"},
	}
	if _, err := st.InsertClientDump(store.ClientDump{LoggedAtMs: T.Add(5 * time.Minute).UnixMilli(), DaemonPID: 4242}, []store.ClientRow{{PID: 400, Name: "Finder"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveProcessScan(rows, nil, now.Unix()); err != nil {
		t.Fatal(err)
	}
	live := Live{
		Now:      now,
		Instance: fseventsd.Instance{PID: 4242, StartedAt: T},
		Procs: []procs.Process{
			{PID: 100, PPID: 1, StartedAt: T.Add(-2 * time.Hour), TTY: "ttys001", Name: "zsh"},
			{PID: 101, PPID: 100, StartedAt: T.Add(-time.Hour), TTY: "ttys001", Name: "node"},
			{PID: 200, PPID: 1, StartedAt: T.Add(10 * time.Minute), TTY: "ttys002", Name: "claude"},
			{PID: 201, PPID: 200, StartedAt: T.Add(11 * time.Minute), TTY: "ttys002", Name: "zsh"},
			{PID: 400, PPID: 1, StartedAt: T.Add(-120 * time.Hour), TTY: "??", Name: "Finder"},
		},
	}
	return st, live
}

func TestStaleListsOnlyLiveProcessesOlderThanInstance(t *testing.T) {
	st, live := fixture(t)
	r, err := BuildStale(st, live)
	if err != nil {
		t.Fatal(err)
	}
	if r.Count != 1 || len(r.Groups) != 1 || r.Groups[0].TTY != "ttys001" || r.Groups[0].Worktree != "/w/project" || r.Groups[0].Processes[0].PID != 101 {
		t.Fatalf("stale report = %+v", r)
	}
}

func TestStatusJSONShape(t *testing.T) {
	st, live := fixture(t)
	s, err := BuildStatus(st, config.Default(), live, 0)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := []string{"alerts", "auto_restart", "churn", "config_error", "daemon", "exit_code", "fseventsd", "generated_at", "last_restart", "memory", "possibly_stale_count", "probes", "reasons", "schema",
		"stale_count", "stale_expected_deaf_count", "stale_expected_survives_count", "stale_expected_unknown_count", "stale_verdict_counts", "state_record", "table_too_large", "tracked_live_count", "verdict"}
	if len(keys) != len(want) {
		t.Fatalf("keys = %v, want %v", keys, want)
	}
	for i := range want {
		if keys[i] != want[i] {
			t.Fatalf("keys = %v, want %v", keys, want)
		}
	}
	if m["schema"] != StatusSchema || m["exit_code"].(float64) != 1 || m["verdict"] != "possibly_stale" {
		t.Errorf("schema/exit/verdict = %v %v %v", m["schema"], m["exit_code"], m["verdict"])
	}
	if s.PossiblyStaleCount != 1 || s.TrackedLiveCount != 3 {
		t.Errorf("counts stale=%d live=%d", s.PossiblyStaleCount, s.TrackedLiveCount)
	}
	if !s.Alerts.MemoryOverThreshold || s.Alerts.StringTableOverThreshold {
		t.Errorf("alerts = %+v", s.Alerts)
	}
	if s.LastRestart.PreviousPID == nil || *s.LastRestart.PreviousPID != 312 || s.LastRestart.Source != store.SourceExternal {
		t.Errorf("last restart = %+v", s.LastRestart)
	}
	if s.Memory.GrowthBytesPerHourLast1 == nil || *s.Memory.GrowthBytesPerHourLast1 <= 0 {
		t.Errorf("growth = %v", s.Memory.GrowthBytesPerHourLast1)
	}
	if !s.Daemon.Fresh {
		t.Error("daemon should be fresh")
	}
}

func TestStatusCaller(t *testing.T) {
	st, live := fixture(t)
	cases := []struct {
		pid      int
		basis    string
		affected bool
	}{
		{101, "self", true},        // tracked and older than fseventsd
		{200, "self", false},       // tracked, newer
		{100, "descendants", true}, // shell whose dev server is stale
		{201, "ancestor", false},   // tool shell under a fresh Claude session
	}
	for _, c := range cases {
		s, err := BuildStatus(st, config.Default(), live, c.pid)
		if err != nil {
			t.Fatal(err)
		}
		if s.Caller.Basis != c.basis || s.Caller.PossiblyAffected != c.affected {
			t.Errorf("pid %d: basis=%s affected=%v, want %s %v", c.pid, s.Caller.Basis, s.Caller.PossiblyAffected, c.basis, c.affected)
		}
	}
	// Exit code with --pid follows the caller, but the memory alert still makes it 1.
	s, _ := BuildStatus(st, config.Default(), live, 200)
	if s.ExitCode != 1 || s.Verdict != "alert" {
		t.Errorf("pid 200 exit=%d verdict=%s", s.ExitCode, s.Verdict)
	}
	cfg := config.Default()
	cfg.MemoryAlertBytes = 8 << 30
	s, _ = BuildStatus(st, cfg, live, 200)
	if s.ExitCode != 0 || s.Verdict != "ok" {
		t.Errorf("pid 200 with high threshold exit=%d verdict=%s reasons=%v", s.ExitCode, s.Verdict, s.Reasons)
	}
	if _, err := BuildStatus(st, cfg, live, 99999); err == nil {
		t.Error("unknown pid must be an error")
	}
}

// TestStatusProbesTooLargeAndCanary covers the delivery-probe, table-too-large and
// auto-restart sections: their values, the alert verdict they cause, and the
// rendered text.
func TestStatusProbesTooLargeAndCanary(t *testing.T) {
	st, live := fixture(t)
	cfg := config.Default()
	cfg.MemoryAlertBytes = 8 << 30 // isolate the new alert conditions
	T := live.Instance.StartedAt
	now := live.Now

	// Baseline for pid 200 (fresh, tracked): nothing new recorded -> ok.
	s, err := BuildStatus(st, cfg, live, 200)
	if err != nil {
		t.Fatal(err)
	}
	if s.Verdict != "ok" || s.Probes.Fresh != nil || s.Probes.SecondsSinceFreshSuccess != -1 || s.TableTooLarge.LatestAt != "" {
		t.Fatalf("baseline = %+v %+v %+v", s.Verdict, s.Probes, s.TableTooLarge)
	}
	if s.Probes.CanaryAcrossRestart != probe.CanaryNoRestart || s.AutoRestart.Enabled || s.AutoRestart.HelperInstalled {
		t.Errorf("baseline canary/auto = %s %+v", s.Probes.CanaryAcrossRestart, s.AutoRestart)
	}

	// A canary opened under the previous instance (pid 312) that went deaf after
	// the restart, then a re-opened one; fresh probes: ok, then two failures.
	pre, _ := st.InsertCanaryStream(store.CanaryStream{OpenedAt: T.Add(-time.Hour).Unix(), FseventsdPID: 312, FseventsdStartedAt: T.Add(-72 * time.Hour).Unix(), Reason: "daemon_start"})
	post, _ := st.InsertCanaryStream(store.CanaryStream{OpenedAt: T.Add(time.Minute).Unix(), FseventsdPID: 4242, FseventsdStartedAt: T.Unix(), Reason: "reopened_deaf"})
	probes := []store.ProbeRow{
		{ProbedAt: T.Add(-30 * time.Minute).Unix(), Kind: "canary", OK: true, LatencyMs: 4, FseventsdPID: 312, CanaryID: pre},
		{ProbedAt: T.Add(time.Minute).Unix(), Kind: "fresh", OK: true, LatencyMs: 5, FseventsdPID: 4242},
		{ProbedAt: T.Add(time.Minute).Unix(), Kind: "canary", OK: false, LatencyMs: -1, FseventsdPID: 4242, CanaryID: pre, Detail: "no event within 10s"},
		{ProbedAt: now.Add(-10 * time.Minute).Unix(), Kind: "canary", OK: true, LatencyMs: 6, FseventsdPID: 4242, CanaryID: post},
		{ProbedAt: now.Add(-10 * time.Minute).Unix(), Kind: "fresh", OK: false, LatencyMs: -1, FseventsdPID: 4242, Detail: "no event within 10s"},
		{ProbedAt: now.Add(-5 * time.Minute).Unix(), Kind: "fresh", OK: false, LatencyMs: -1, FseventsdPID: 4242, Detail: "no event within 10s"},
	}
	for _, p := range probes {
		if err := st.InsertProbe(p); err != nil {
			t.Fatal(err)
		}
	}
	s, _ = BuildStatus(st, cfg, live, 200)
	if s.Probes.ConsecutiveFreshFailures != 2 || s.Verdict != "ok" {
		t.Errorf("two failures must not alert yet: %d %s %v", s.Probes.ConsecutiveFreshFailures, s.Verdict, s.Reasons)
	}
	if s.Probes.CanaryAcrossRestart != probe.CanaryDeafened || s.Probes.CanaryStream == nil || s.Probes.CanaryStream.ID != post {
		t.Errorf("canary = %s %+v", s.Probes.CanaryAcrossRestart, s.Probes.CanaryStream)
	}
	if s.Probes.Fresh == nil || s.Probes.Fresh.OK || s.Probes.Canary == nil || !s.Probes.Canary.OK || s.Probes.SecondsSinceFreshSuccess <= 0 {
		t.Errorf("latest probes = %+v %+v since=%d", s.Probes.Fresh, s.Probes.Canary, s.Probes.SecondsSinceFreshSuccess)
	}

	// A third failure reaches the default threshold of 3 -> alert, exit 1.
	if err := st.InsertProbe(store.ProbeRow{ProbedAt: now.Add(-time.Minute).Unix(), Kind: "fresh", LatencyMs: -1, FseventsdPID: 4242, Detail: "no event within 10s"}); err != nil {
		t.Fatal(err)
	}
	s, _ = BuildStatus(st, cfg, live, 200)
	if s.Probes.ConsecutiveFreshFailures != 3 || s.Verdict != "alert" || s.ExitCode != 1 {
		t.Errorf("three failures: %d %s %d", s.Probes.ConsecutiveFreshFailures, s.Verdict, s.ExitCode)
	}

	// A warning from the previous instance does not count; one from the current does.
	if _, err := st.InsertTableTooLarge(store.TableTooLarge{LoggedAtMs: T.Add(-time.Hour).UnixMilli(), DaemonPID: 312, Message: "event table has grown too large"}); err != nil {
		t.Fatal(err)
	}
	s, _ = BuildStatus(st, cfg, live, 200)
	if s.TableTooLarge.CurrentInstanceCount != 0 || s.TableTooLarge.LatestDaemonPID != 312 {
		t.Errorf("previous-instance warning: %+v", s.TableTooLarge)
	}
	if _, err := st.InsertTableTooLarge(store.TableTooLarge{LoggedAtMs: now.Add(-time.Minute).UnixMilli(), DaemonPID: 4242, Message: "event table has grown too large"}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertProbe(store.ProbeRow{ProbedAt: now.Unix(), Kind: "fresh", OK: true, LatencyMs: 7, FseventsdPID: 4242}); err != nil {
		t.Fatal(err)
	}
	s, _ = BuildStatus(st, cfg, live, 200)
	if s.TableTooLarge.CurrentInstanceCount != 1 || s.Probes.ConsecutiveFreshFailures != 0 || s.Verdict != "alert" {
		t.Errorf("current warning: %+v failures=%d verdict=%s", s.TableTooLarge, s.Probes.ConsecutiveFreshFailures, s.Verdict)
	}

	var buf strings.Builder
	RenderStatus(&buf, s, false)
	out := buf.String()
	for _, want := range []string{
		"too large   1 \"event table has grown too large\" warnings this instance (latest ",
		"probes      fresh ok 7ms 0s ago (last success 0s ago); canary ok 6ms 10m",
		"canary      now: stream #2 open since ",
		"            across: fseventsd restart at ",
		": stream #1 (opened ",
		") stopped receiving events (first probe after it at ",
		"auto        helper installed: no; auto-restart: disabled",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("rendered status lacks %q:\n%s", want, out)
		}
	}
}

// TestMarkConfigInvalid: an invalid config raises an ok verdict to alert and is
// listed as a reason; an existing non-zero verdict is kept.
func TestMarkConfigInvalid(t *testing.T) {
	s := Status{Verdict: "ok", Reasons: []string{}}
	MarkConfigInvalid(&s, "bad key")
	if s.ExitCode != 1 || s.Verdict != "alert" || s.ConfigError != "bad key" || len(s.Reasons) != 1 || s.Reasons[0] != "config invalid: bad key" {
		t.Fatalf("status = %+v", s)
	}
	s = Status{Verdict: "possibly_stale", ExitCode: 1}
	MarkConfigInvalid(&s, "x")
	if s.Verdict != "possibly_stale" {
		t.Fatalf("verdict changed to %s", s.Verdict)
	}
	s = Status{Verdict: "ok"}
	MarkConfigInvalid(&s, "")
	if s.ExitCode != 0 || s.ConfigError != "" {
		t.Fatalf("empty reason changed status: %+v", s)
	}
}
