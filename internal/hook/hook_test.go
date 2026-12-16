package hook

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/probe"
	"github.com/andymboyle/stalewatch/internal/session"
	"github.com/andymboyle/stalewatch/internal/store"
)

var t0 = time.Unix(1_800_000_000, 0)

const sessionPID = 30

// fixture is a temp database the test writes as the daemon would, plus a
// fabricated process table: fseventsd (pid fsevPID) and a claude.exe session
// (pid 30) with a shell (pid 40) under it, the hook's parent.
type fixture struct {
	t        *testing.T
	env      Env
	w        *store.Store
	now      time.Time
	fsevPID  int
	fsevAt   time.Time
	sessAt   time.Time
	logBytes func() string
	// runtime and expect are what the fake Env.Classify reports for the session.
	runtime classify.Family
	expect  classify.Expectation
}

func newFixture(t *testing.T) *fixture {
	dir := t.TempDir()
	paths := config.Paths{
		DataDir:    filepath.Join(dir, "data"),
		DBPath:     filepath.Join(dir, "data", "stalewatch.db"),
		ConfigPath: filepath.Join(dir, "config.json"),
		LogDir:     filepath.Join(dir, "logs"),
	}
	w, err := store.OpenWriter(paths.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	f := &fixture{t: t, w: w, now: t0.Add(2 * time.Hour), fsevPID: 400, fsevAt: t0, sessAt: t0.Add(time.Hour), runtime: classify.FamilyBun, expect: classify.Deaf}
	f.env = Env{
		Paths:     paths,
		StateDir:  filepath.Join(paths.DataDir, "hook-state"),
		LogPath:   filepath.Join(paths.LogDir, "hook.log"),
		Now:       func() time.Time { return f.now },
		ParentPID: 40,
		LoadTable: f.table,
		Classify: func(pid int, name string) classify.Verdict {
			return classify.Verdict{Family: f.runtime, Expectation: f.expect, Signal: "fake signal", Evidence: "fake evidence"}
		},
		Deadline: 5 * time.Second,
	}
	f.logBytes = func() string { b, _ := os.ReadFile(f.env.LogPath); return string(b) }
	f.restartTo(400, t0)
	return f
}

func (f *fixture) table() (session.ProcTable, error) {
	return session.ProcTable{
		f.fsevPID:  {PID: f.fsevPID, PPID: 1, Name: "fseventsd", StartedAt: f.fsevAt},
		sessionPID: {PID: sessionPID, PPID: 20, Name: "claude.exe", StartedAt: f.sessAt},
		40:         {PID: 40, PPID: sessionPID, Name: "sh", StartedAt: f.now},
	}, nil
}

// restartTo records a new live fseventsd instance and a fresh daemon poll.
func (f *fixture) restartTo(pid int, at time.Time) {
	f.fsevPID, f.fsevAt = pid, at
	if _, _, err := f.w.RecordInstance(pid, at.Unix(), at.Unix()); err != nil {
		f.t.Fatal(err)
	}
	f.poll()
}

func (f *fixture) poll() {
	if err := f.w.SetMeta(store.MetaLastPollAt, strconv.FormatInt(f.now.Unix()-10, 10)); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) memory(bytes int64) {
	inst, _, err := f.w.RecordInstance(f.fsevPID, f.fsevAt.Unix(), f.now.Unix())
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.w.InsertMemorySample(store.MemorySample{SampledAt: f.now.Unix() - 5, InstanceID: inst.ID, FootprintBytes: bytes}); err != nil {
		f.t.Fatal(err)
	}
}

// run invokes the hook and returns stdout plus the decoded additionalContext.
func (f *fixture) run(event, sessionID string) (string, string) {
	in := `{"session_id":"` + sessionID + `","hook_event_name":"` + event + `","cwd":"/tmp","transcript_path":"/x.jsonl","source":"startup","prompt":"hi"}`
	var out bytes.Buffer
	if code := Run(strings.NewReader(in), &out, f.env); code != 0 {
		f.t.Fatalf("exit %d", code)
	}
	if out.Len() == 0 {
		return "", ""
	}
	var decoded struct {
		HookSpecificOutput struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(out.Bytes(), &decoded); err != nil {
		f.t.Fatalf("stdout is not the documented JSON: %v: %s", err, out.String())
	}
	if decoded.HookSpecificOutput.HookEventName != event {
		f.t.Fatalf("hookEventName %q, want %q", decoded.HookSpecificOutput.HookEventName, event)
	}
	return out.String(), decoded.HookSpecificOutput.AdditionalContext
}

// TestOnceOnlyAcrossTwoInstances walks one session through two fseventsd
// restarts and checks each note is said exactly once per occurrence.
func TestOnceOnlyAcrossTwoInstances(t *testing.T) {
	f := newFixture(t)
	const sid = "11111111-2222-3333-4444-555555555555"
	steps := []struct {
		name    string
		before  func()
		event   string
		wantSub []string // substrings expected in additionalContext; nil = silent
	}{
		{"new session after fseventsd start is silent", nil, EventSessionStart, nil},
		{"second prompt still silent", nil, EventUserPromptSubmit, nil},
		{"fseventsd restarts: stale said", func() { f.restartTo(401, f.now.Add(-time.Minute)) }, EventUserPromptSubmit,
			[]string{"daemon) restarted", "pid 30", "silently deaf", "expected to receive no file events", "`stalewatch stale`", "restarts this tab"}},
		{"same instance: silent", nil, EventUserPromptSubmit, nil},
		{"memory alert on same instance: alert only", func() { f.memory(2 << 30) }, EventUserPromptSubmit,
			[]string{"stalewatch alert: fseventsd memory footprint is 2.0 GiB, over the 1.0 GiB alert threshold", "`stalewatch restart`"}},
		{"alert repeated: silent", nil, EventUserPromptSubmit, nil},
		{"second restart: stale said again", func() { f.now = f.now.Add(time.Hour); f.restartTo(402, f.now.Add(-time.Minute)) }, EventUserPromptSubmit,
			[]string{"daemon) restarted"}},
		{"resumed SessionStart, same instance: silent", nil, EventSessionStart, nil},
	}
	for _, s := range steps {
		if s.before != nil {
			s.before()
		}
		_, ctx := f.run(s.event, sid)
		if s.wantSub == nil {
			if ctx != "" {
				t.Fatalf("%s: want silence, got %q", s.name, ctx)
			}
			continue
		}
		for _, sub := range s.wantSub {
			if !strings.Contains(ctx, sub) {
				t.Fatalf("%s: missing %q in %q", s.name, sub, ctx)
			}
		}
		if s.name == "memory alert on same instance: alert only" && strings.Contains(ctx, "restarted at") {
			t.Fatalf("%s: stale note repeated: %q", s.name, ctx)
		}
	}
	// A different session on the same machine hears the current stale note.
	if _, ctx := f.run(EventUserPromptSubmit, "other-session"); !strings.Contains(ctx, "restarted") {
		t.Fatalf("other session: %q", ctx)
	}
}

func TestAlertKinds(t *testing.T) {
	cfg := config.Default()
	cases := []struct {
		name  string
		setup func(f *fixture)
		want  string
	}{
		{"string table", func(f *fixture) {
			_, err := f.w.InsertGlobalState(store.GlobalState{LoggedAtMs: f.now.UnixMilli() - 1000, DaemonPID: f.fsevPID, StringTableCount: cfg.StringTableAlertCount + 5})
			mustNil(f.t, err)
		}, "string_table_count 1000005, over the 1000000 alert threshold"},
		{"table too large", func(f *fixture) {
			_, err := f.w.InsertTableTooLarge(store.TableTooLarge{LoggedAtMs: f.now.UnixMilli() - 1000, DaemonPID: f.fsevPID, Message: "grown too large"})
			mustNil(f.t, err)
		}, "\"event table has grown too large\" 1 times"},
		{"probe failures", func(f *fixture) {
			for i := 0; i < cfg.ProbeFailureAlertCount; i++ {
				mustNil(f.t, f.w.InsertProbe(store.ProbeRow{ProbedAt: f.now.Unix() - int64(100-i), Kind: probe.KindFresh}))
			}
		}, "the last 3 stalewatch delivery probes failed"},
		{"daemon down", func(f *fixture) {
			mustNil(f.t, f.w.SetMeta(store.MetaLastPollAt, strconv.FormatInt(f.now.Unix()-3600, 10)))
		}, "daemon appears stopped (its last poll was 1h00m ago)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			c.setup(f)
			_, ctx := f.run(EventUserPromptSubmit, "s1")
			if !strings.Contains(ctx, c.want) {
				t.Fatalf("missing %q in %q", c.want, ctx)
			}
			if _, again := f.run(EventUserPromptSubmit, "s1"); again != "" {
				t.Fatalf("repeated: %q", again)
			}
			if !strings.Contains(f.logBytes(), `"said"`) {
				t.Errorf("emission not logged: %s", f.logBytes())
			}
		})
	}
}

// TestDaemonDownReportedAgainAfterRecovery checks the outage key is forgotten
// once the daemon is fresh, so a second outage is reported.
func TestDaemonDownReportedAgainAfterRecovery(t *testing.T) {
	f := newFixture(t)
	down := func() { mustNil(t, f.w.SetMeta(store.MetaLastPollAt, strconv.FormatInt(f.now.Unix()-3600, 10))) }
	down()
	if _, ctx := f.run(EventUserPromptSubmit, "s"); !strings.Contains(ctx, "appears stopped") {
		t.Fatalf("first outage: %q", ctx)
	}
	f.poll()
	if _, ctx := f.run(EventUserPromptSubmit, "s"); ctx != "" {
		t.Fatalf("recovered: %q", ctx)
	}
	down()
	if _, ctx := f.run(EventUserPromptSubmit, "s"); !strings.Contains(ctx, "appears stopped") {
		t.Fatalf("second outage: %q", ctx)
	}
}

// TestNeverFails covers the rule that outranks every feature: bad input or a
// missing database means exit 0, empty stdout and one log line.
func TestNeverFails(t *testing.T) {
	cases := []struct {
		name  string
		stdin string
		mod   func(f *fixture)
	}{
		{"malformed stdin", "{not json", nil},
		{"empty stdin", "", nil},
		{"unsafe session id", `{"session_id":"../../etc","hook_event_name":"UserPromptSubmit"}`, nil},
		{"missing database", `{"session_id":"s","hook_event_name":"UserPromptSubmit"}`, func(f *fixture) {
			f.env.Paths.DBPath = filepath.Join(f.t.TempDir(), "nope.db")
		}},
		{"process table error", `{"session_id":"s","hook_event_name":"SessionStart"}`, func(f *fixture) {
			f.env.LoadTable = func() (session.ProcTable, error) { return nil, os.ErrPermission }
		}},
		{"deadline", `{"session_id":"s","hook_event_name":"SessionStart"}`, func(f *fixture) {
			f.env.Deadline = time.Millisecond
			f.env.LoadTable = func() (session.ProcTable, error) { time.Sleep(200 * time.Millisecond); return f.table() }
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.sessAt = t0.Add(-time.Hour) // stale, so success would print something
			if c.mod != nil {
				c.mod(f)
			}
			var out bytes.Buffer
			if code := Run(strings.NewReader(c.stdin), &out, f.env); code != 0 || out.Len() != 0 {
				t.Fatalf("exit %d stdout %q", code, out.String())
			}
			if !strings.Contains(f.logBytes(), `"error"`) {
				t.Fatalf("error not logged: %q", f.logBytes())
			}
		})
	}
	// The missing-database case must not create a config file either.
	f := newFixture(t)
	f.env.Paths.DBPath = filepath.Join(t.TempDir(), "nope.db")
	Run(strings.NewReader(`{"session_id":"s","hook_event_name":"SessionStart"}`), &bytes.Buffer{}, f.env)
	if _, err := os.Stat(f.env.Paths.ConfigPath); err == nil {
		t.Error("config written although there is no database")
	}
}

func TestOtherEventsIgnored(t *testing.T) {
	f := newFixture(t)
	f.sessAt = t0.Add(-time.Hour)
	if out, _ := f.run("PreToolUse", "s"); out != "" {
		t.Fatalf("PreToolUse printed %q", out)
	}
}

func TestPruneStates(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := filepath.Join(dir, "old.json")
	young := filepath.Join(dir, "young.json")
	other := filepath.Join(dir, "keep.txt")
	for _, p := range []string{old, young, other} {
		mustNil(t, os.WriteFile(p, []byte("{}"), 0o644))
	}
	mustNil(t, os.Chtimes(old, now.Add(-15*24*time.Hour), now.Add(-15*24*time.Hour)))
	mustNil(t, os.Chtimes(other, now.Add(-15*24*time.Hour), now.Add(-15*24*time.Hour)))
	if n := PruneStates(dir, now); n != 1 {
		t.Fatalf("removed %d", n)
	}
	for p, want := range map[string]bool{old: false, young: true, other: true} {
		if _, err := os.Stat(p); (err == nil) != want {
			t.Errorf("%s exists=%v want %v", p, err == nil, want)
		}
	}
}

func TestExplainIgnoresState(t *testing.T) {
	f := newFixture(t)
	f.sessAt = t0.Add(-time.Hour)
	f.run(EventUserPromptSubmit, "s") // marks the stale note as said
	var out bytes.Buffer
	if code := Explain(&out, f.env); code != 0 || !strings.Contains(out.String(), "[stale:400@") {
		t.Fatalf("explain exit %d: %s", code, out.String())
	}
}

func mustNil(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestConfigInvalidSaidOncePerReason: an invalid config.json is reported once,
// the hook still works on the fallback config, and a new reason is said again.
func TestConfigInvalidSaidOncePerReason(t *testing.T) {
	f := newFixture(t)
	write := func(s string) { mustNil(t, os.WriteFile(f.env.Paths.ConfigPath, []byte(s), 0o644)) }
	write(`{"poll_interval_seconds": 1}`)
	if _, ctx := f.run(EventUserPromptSubmit, "s"); !strings.Contains(ctx, "config invalid:") || !strings.Contains(ctx, "poll_interval_seconds") {
		t.Fatalf("first: %q", ctx)
	}
	if _, ctx := f.run(EventUserPromptSubmit, "s"); ctx != "" {
		t.Fatalf("repeat: %q", ctx)
	}
	write(`{"no_such_key": 1}`)
	if _, ctx := f.run(EventUserPromptSubmit, "s"); !strings.Contains(ctx, "no_such_key") {
		t.Fatalf("new reason: %q", ctx)
	}
}

// TestStaleWordingFollowsRuntime: the stale note claims deafness only for a
// runtime classified deaf, hedges for unknown, and is not said for survives.
func TestStaleWordingFollowsRuntime(t *testing.T) {
	cases := []struct {
		name    string
		runtime classify.Family
		expect  classify.Expectation
		want    []string
		notWant []string
	}{
		{"deaf", classify.FamilyBun, classify.Deaf, []string{"are expected to receive no file events", "Its runtime is bun, whose file watchers went silently deaf", "until the user restarts this tab"}, []string{"is unknown"}},
		{"unknown", classify.FamilyOther, classify.Unknown, []string{"is unknown", "Its runtime is other, which has not been measured", "may be deaf"}, []string{"are expected to receive no file events"}},
		{"unidentified", "", "", []string{"could not be identified", "is unknown"}, []string{"are expected to receive no file events"}},
		{"survives", classify.FamilyGo, classify.Survives, nil, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.runtime, f.expect = c.runtime, c.expect
			f.restartTo(401, f.now.Add(-time.Minute))
			_, ctx := f.run(EventUserPromptSubmit, "sess-"+c.name)
			if c.want == nil {
				if ctx != "" {
					t.Fatalf("want silence, got %q", ctx)
				}
				return
			}
			for _, w := range c.want {
				if !strings.Contains(ctx, w) {
					t.Errorf("missing %q in %q", w, ctx)
				}
			}
			for _, w := range c.notWant {
				if strings.Contains(ctx, w) {
					t.Errorf("unexpected %q in %q", w, ctx)
				}
			}
			// The note is added to Claude's context; keep it short.
			if n := len(strings.Fields(ctx)); n > 120 {
				t.Errorf("stale note is %d words, want at most 120: %q", n, ctx)
			}
		})
	}
}
