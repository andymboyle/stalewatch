package statusline

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/session"
	"github.com/andymboyle/stalewatch/internal/store"
)

func TestRender(t *testing.T) {
	mem := session.Alert{Kind: session.AlertMemory}
	probes := session.Alert{Kind: session.AlertProbeFailures}
	tooLarge := session.Alert{Kind: session.AlertTableTooLarge}
	cases := []struct {
		name string
		f    session.Facts
		want string
	}{
		{"ok", session.Facts{FootprintBytes: 5_300_000}, "fsev 5.1MB ok"},
		{"high", session.Facts{FootprintBytes: 1288490189, Alerts: []session.Alert{mem}}, "fsev 1.2GB high"},
		{"two high kinds collapse", session.Facts{FootprintBytes: 1288490189, Alerts: []session.Alert{mem, tooLarge}}, "fsev 1.2GB high"},
		{"stale", session.Facts{FootprintBytes: 5_300_000, Stale: true}, "fsev 5.1MB stale"},
		{"high and stale", session.Facts{FootprintBytes: 1288490189, Alerts: []session.Alert{mem}, Stale: true}, "fsev 1.2GB high stale"},
		{"probes failing", session.Facts{FootprintBytes: 12 << 20, Alerts: []session.Alert{probes}}, "fsev 12MB nodeliv"},
		{"everything", session.Facts{FootprintBytes: 1023 << 20, Alerts: []session.Alert{mem, probes}, Stale: true}, "fsev 1023MB high nodeliv stale"},
		{"unknown footprint", session.Facts{FootprintBytes: -1}, "fsev ? ok"},
		{"daemon down", session.Facts{DaemonDown: true, FootprintBytes: -1, Alerts: nil}, "fsev ? (daemon down)"},
		{"daemon down and stale", session.Facts{DaemonDown: true, Stale: true}, "fsev ? (daemon down) stale"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Render(c.f, false)
			if got != c.want {
				t.Fatalf("Render = %q, want %q", got, c.want)
			}
			if len(got) > 30 {
				t.Errorf("%q is %d chars, over 30", got, len(got))
			}
		})
	}
	if got := Render(session.Facts{FootprintBytes: 1, Stale: true}, true); got != "fsev 1B \x1b[33mstale\x1b[0m" {
		t.Errorf("colour: %q", got)
	}
}

func TestCompactBytes(t *testing.T) {
	for n, want := range map[int64]string{-1: "?", 0: "0B", 1023: "1023B", 1024: "1.0KB", 5 << 20: "5.0MB", 312 << 20: "312MB", 3 << 40: "3.0TB"} {
		if got := CompactBytes(n); got != want {
			t.Errorf("CompactBytes(%d) = %q, want %q", n, got, want)
		}
	}
}

// TestRunAgainstDatabase runs the full command against a temp database and a
// fabricated process table, including the failure paths.
func TestRunAgainstDatabase(t *testing.T) {
	dir := t.TempDir()
	paths := config.Paths{DBPath: filepath.Join(dir, "stalewatch.db"), ConfigPath: filepath.Join(dir, "config.json")}
	w, err := store.OpenWriter(paths.DBPath)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	t0 := time.Unix(1_800_000_000, 0)
	now := t0.Add(time.Hour)
	inst, _, _ := w.RecordInstance(400, t0.Unix(), t0.Unix())
	mustNil(t, w.InsertMemorySample(store.MemorySample{SampledAt: now.Unix() - 5, InstanceID: inst.ID, FootprintBytes: 5 << 20}))
	mustNil(t, w.SetMeta(store.MetaLastPollAt, strconv.FormatInt(now.Unix()-5, 10)))

	sessionAt := t0.Add(time.Minute)
	table := func() (session.ProcTable, error) {
		return session.ProcTable{
			400: {PID: 400, PPID: 1, Name: "fseventsd", StartedAt: t0},
			30:  {PID: 30, PPID: 1, Name: "claude.exe", StartedAt: sessionAt},
			40:  {PID: 40, PPID: 30, Name: "sh", StartedAt: now},
		}, nil
	}
	env := Env{Paths: paths, LogPath: filepath.Join(dir, "statusline.log"), Now: func() time.Time { return now }, ParentPID: 40, LoadTable: table, Deadline: 5 * time.Second,
		Classify: func(int, string) classify.Verdict {
			return classify.Verdict{Family: classify.FamilyBun, Expectation: classify.Deaf}
		}}
	run := func(stdin string, e Env) string {
		var out bytes.Buffer
		if code := Run(strings.NewReader(stdin), &out, e); code != 0 {
			t.Fatalf("exit %d", code)
		}
		return out.String()
	}

	if got := run(`{"session_id":"abc","cwd":"/tmp"}`, env); got != "fsev 5.0MB ok\n" {
		t.Errorf("fresh session: %q", got)
	}
	sessionAt = t0.Add(-time.Minute)
	if got := run("", env); got != "fsev 5.0MB stale\n" {
		t.Errorf("stale session, empty stdin: %q", got)
	}
	// No Claude Code ancestor: the stale flag is omitted, not guessed.
	noSession := env
	noSession.ParentPID = 400
	if got := run("garbage", noSession); got != "fsev 5.0MB ok\n" {
		t.Errorf("no session: %q", got)
	}
	missing := env
	missing.Paths.DBPath = filepath.Join(dir, "missing.db")
	if got := run("{}", missing); got != ErrorLine+"\n" {
		t.Errorf("missing db: %q", got)
	}
	slow := env
	slow.Deadline = time.Millisecond
	slow.LoadTable = func() (session.ProcTable, error) { time.Sleep(200 * time.Millisecond); return table() }
	if got := run("{}", slow); got != ErrorLine+"\n" {
		t.Errorf("deadline: %q", got)
	}
	if b, _ := os.ReadFile(env.LogPath); !strings.Contains(string(b), "deadline") {
		t.Errorf("errors not logged: %s", b)
	}
}

func mustNil(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// TestRenderConfigInvalid: a config problem is appended to every shape and long
// reasons are cut.
func TestRenderConfigInvalid(t *testing.T) {
	long := "config /x/config.json: invalid: poll_interval_seconds must be >= 5, got 1"
	cases := []struct {
		name string
		f    session.Facts
		want string
	}{
		{"ok", session.Facts{FootprintBytes: 5_300_000, ConfigError: "bad"}, "fsev 5.1MB ok config invalid: bad"},
		{"daemon down", session.Facts{DaemonDown: true, ConfigError: "bad"}, "fsev ? (daemon down) config invalid: bad"},
		{"long reason", session.Facts{FootprintBytes: 5_300_000, ConfigError: long}, "fsev 5.1MB ok config invalid: " + long[:maxReason] + "..."},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Render(c.f, false); got != c.want {
				t.Fatalf("Render = %q, want %q", got, c.want)
			}
		})
	}
}
