package doctor

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/launchd"
	"github.com/andymboyle/stalewatch/internal/store"
)

var now = time.Unix(1_800_000_000, 0)

// fakeSystem answers the read-only commands doctor runs.
type fakeSystem struct {
	macOS     string
	loaded    bool
	loadedAt  string // launchctl print "path = " value
	fseventsd bool
}

func (f *fakeSystem) run(name string, args ...string) ([]byte, error) {
	switch filepath.Base(name) {
	case "sw_vers":
		return []byte(f.macOS + "\n"), nil
	case "launchctl":
		if !f.loaded {
			return nil, errors.New("exit status 113")
		}
		return []byte("gui/501/dev.stalewatch.daemon = {\n\tpath = " + f.loadedAt + "\n}\n"), nil
	case "pgrep":
		if !f.fseventsd {
			return nil, errors.New("exit status 1")
		}
		return []byte("312\n"), nil
	case "top":
		return []byte("PID  MEM  CMPRS\n312  5292K+ 0B\n"), nil
	}
	return nil, errors.New("unexpected command " + name)
}

type world struct {
	env Env
	sys *fakeSystem
}

func newWorld(t *testing.T) *world {
	home := t.TempDir()
	paths := config.Paths{
		DataDir:    filepath.Join(home, "data"),
		DBPath:     filepath.Join(home, "data", "stalewatch.db"),
		ConfigPath: filepath.Join(home, "config.json"),
		LogDir:     filepath.Join(home, "logs"),
		LogPath:    filepath.Join(home, "logs", "stalewatch.log"),
	}
	sys := &fakeSystem{macOS: "14.6", fseventsd: true, loadedAt: launchd.PlistPath(home)}
	w := &world{sys: sys, env: Env{
		Paths: paths, Home: home, UID: 501, Now: now, Version: "test",
		ClaudeSettingsPath: filepath.Join(home, ".claude", "settings.json"),
		Run:                sys.run,
		HelperInstalled:    func() bool { return false },
	}}
	return w
}

// install writes the plist (pointing at a real file), a valid config and a
// database with a fresh poll, a log query, a state record and a passing probe.
func (w *world) install(t *testing.T) {
	bin := filepath.Join(w.env.Home, "stalewatch")
	mustNil(t, os.WriteFile(bin, []byte("x"), 0o755))
	plist, err := launchd.RenderPlist(bin, w.env.Paths)
	mustNil(t, err)
	mustNil(t, os.MkdirAll(filepath.Dir(launchd.PlistPath(w.env.Home)), 0o755))
	mustNil(t, os.WriteFile(launchd.PlistPath(w.env.Home), plist, 0o644))
	mustNil(t, os.WriteFile(w.env.Paths.ConfigPath, []byte("{}"), 0o644))
	w.sys.loaded = true
	st, err := store.OpenWriter(w.env.Paths.DBPath)
	mustNil(t, err)
	defer st.Close()
	mustNil(t, st.SetMeta(store.MetaLastPollAt, strconv.FormatInt(now.Unix()-20, 10)))
	mustNil(t, st.SetMeta(store.MetaLastLogQueryAt, strconv.FormatInt(now.Unix()-60, 10)))
	_, err = st.InsertGlobalState(store.GlobalState{LoggedAtMs: (now.Unix() - 3600) * 1000, DaemonPID: 312, StringTableCount: 2030})
	mustNil(t, err)
	mustNil(t, st.InsertProbe(store.ProbeRow{ProbedAt: now.Unix() - 100, Kind: "fresh", OK: true, LatencyMs: 30, FseventsdPID: 312}))
	mustNil(t, st.SetMeta(store.MetaChurnStreamState, "open"))
	mustNil(t, st.SetMeta(store.MetaChurnStreamSince, strconv.FormatInt(now.Unix()-900, 10)))
	mustNil(t, st.InsertChurnInterval(store.ChurnInterval{StartedAt: now.Unix() - 400, EndedAt: now.Unix() - 100, Events: 42}, nil))
}

func mustNil(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func statuses(r Report) map[string]string {
	m := map[string]string{}
	for _, c := range r.Checks {
		m[c.Name] = c.Status
	}
	return m
}

func TestDoctor(t *testing.T) {
	cases := []struct {
		name     string
		setup    func(t *testing.T, w *world)
		want     map[string]string
		wantExit int
	}{
		{"nothing installed", func(t *testing.T, w *world) {}, map[string]string{
			"macOS": Pass, "daemon installed": Fail, "daemon loaded": Fail, "database": Fail, "daemon fresh": Fail,
			"fseventsd": Pass, "state log": Warn, "delivery probe": Warn, "auto-restart": Pass, "Claude Code": Pass, "config": Warn,
			"churn": Warn, "services": Pass,
		}, 1},
		{"healthy", func(t *testing.T, w *world) { w.install(t) }, map[string]string{
			"macOS": Pass, "daemon installed": Pass, "daemon loaded": Pass, "database": Pass, "daemon fresh": Pass,
			"fseventsd": Pass, "state log": Pass, "delivery probe": Pass, "auto-restart": Pass, "Claude Code": Pass, "config": Pass,
			"churn": Pass, "services": Pass,
		}, 0},
		{"churn stream down", func(t *testing.T, w *world) {
			w.install(t)
			st, err := store.OpenWriter(w.env.Paths.DBPath)
			mustNil(t, err)
			mustNil(t, st.SetMeta(store.MetaChurnStreamState, "down"))
			mustNil(t, st.SetMeta(store.MetaChurnStreamReason, "churn stream open failed"))
			st.Close()
		}, map[string]string{"churn": Fail}, 1},
		{"churn stream just opened, first interval not due", func(t *testing.T, w *world) {
			w.install(t)
			st, err := store.OpenWriter(w.env.Paths.DBPath)
			mustNil(t, err)
			mustNil(t, st.SetMeta(store.MetaChurnStreamSince, strconv.FormatInt(now.Unix()-30, 10)))
			st.Close()
		}, map[string]string{"churn": Pass}, 0},
		{"churn intervals late", func(t *testing.T, w *world) {
			w.install(t)
			st, err := store.OpenWriter(w.env.Paths.DBPath)
			mustNil(t, err)
			mustNil(t, st.SetMeta(store.MetaChurnStreamSince, strconv.FormatInt(now.Unix()-7200, 10)))
			_, err = st.DB.Exec(`DELETE FROM churn_intervals`)
			mustNil(t, err)
			mustNil(t, st.InsertChurnInterval(store.ChurnInterval{StartedAt: now.Unix() - 7200, EndedAt: now.Unix() - 6900, Events: 5}, nil))
			st.Close()
		}, map[string]string{"churn": Warn}, 0},
		{"services: one with a missing directory", func(t *testing.T, w *world) {
			w.install(t)
			mustNil(t, os.WriteFile(w.env.Paths.ConfigPath, []byte(`{"services": [{"name": "api", "dir": "/nonexistent/stalewatch-test", "restart": "true", "match": "api"}]}`), 0o644))
		}, map[string]string{"config": Pass, "services": Fail}, 1},
		{"services: valid", func(t *testing.T, w *world) {
			w.install(t)
			mustNil(t, os.WriteFile(w.env.Paths.ConfigPath, []byte(`{"services": [{"name": "api", "dir": "~", "restart": "true"}]}`), 0o644))
		}, map[string]string{"config": Pass, "services": Pass}, 0},
		{"untested macOS and loaded elsewhere", func(t *testing.T, w *world) {
			w.install(t)
			w.sys.macOS = "15.1"
			w.sys.loadedAt = "/Users/other/Library/LaunchAgents/dev.stalewatch.daemon.plist"
		}, map[string]string{"macOS": Warn, "daemon loaded": Warn}, 0},
		{"invalid config and auto-restart without helper", func(t *testing.T, w *world) {
			w.install(t)
			mustNil(t, os.WriteFile(w.env.Paths.ConfigPath, []byte(`{"auto_restart": {"enabled": true}, "typo": 1}`), 0o644))
		}, map[string]string{"config": Fail, "auto-restart": Pass}, 1},
		{"auto-restart without helper", func(t *testing.T, w *world) {
			w.install(t)
			mustNil(t, os.WriteFile(w.env.Paths.ConfigPath, []byte(`{"auto_restart": {"enabled": true}}`), 0o644))
		}, map[string]string{"config": Pass, "auto-restart": Warn}, 0},
		{"daemon stale and probe failing", func(t *testing.T, w *world) {
			w.install(t)
			st, err := store.OpenWriter(w.env.Paths.DBPath)
			mustNil(t, err)
			mustNil(t, st.SetMeta(store.MetaLastPollAt, strconv.FormatInt(now.Unix()-3600, 10)))
			mustNil(t, st.InsertProbe(store.ProbeRow{ProbedAt: now.Unix() - 10, Kind: "fresh", OK: false, LatencyMs: -1, Detail: "no event within 10s"}))
			mustNil(t, st.SetMeta(store.MetaConfigError, "config x: invalid: bad"))
			st.Close()
		}, map[string]string{"daemon fresh": Fail, "delivery probe": Fail, "daemon config": Warn}, 1},
		{"Claude Code partly set up", func(t *testing.T, w *world) {
			w.install(t)
			mustNil(t, os.MkdirAll(filepath.Dir(w.env.ClaudeSettingsPath), 0o755))
			mustNil(t, os.WriteFile(w.env.ClaudeSettingsPath, []byte(`{"statusLine": {"type": "command", "command": "stalewatch statusline"}}`), 0o644))
		}, map[string]string{"Claude Code": Warn}, 0},
		{"fseventsd missing", func(t *testing.T, w *world) { w.install(t); w.sys.fseventsd = false }, map[string]string{"fseventsd": Fail}, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			c.setup(t, w)
			r := Run(w.env)
			got := statuses(r)
			for name, want := range c.want {
				if got[name] != want {
					t.Errorf("%s = %s, want %s (all: %v)", name, got[name], want, got)
				}
			}
			if r.ExitCode != c.wantExit {
				t.Errorf("exit = %d, want %d", r.ExitCode, c.wantExit)
			}
			var out bytes.Buffer
			Render(&out, r, false)
			if !strings.Contains(out.String(), "exit "+strconv.Itoa(c.wantExit)) {
				t.Errorf("render:\n%s", out.String())
			}
		})
	}
}

// TestDoctorWritesNothing: running doctor on an empty home creates no files.
func TestDoctorWritesNothing(t *testing.T) {
	w := newWorld(t)
	Run(w.env)
	entries, _ := os.ReadDir(w.env.Home)
	if len(entries) != 0 {
		t.Errorf("doctor created %v", entries)
	}
}
