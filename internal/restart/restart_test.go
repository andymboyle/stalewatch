package restart

// These tests never reach the kill path: Run is only called without a terminal
// (it refuses before reading fseventsd or running sudo), and the helpers under
// test print or write files in a temp dir. Nothing here touches the live
// database or config.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andymboyle/stalewatch/internal/autorestart"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/daemon"
)

// tempPaths points every path at a fresh temp dir.
func tempPaths(t *testing.T) config.Paths {
	dir := t.TempDir()
	return config.Paths{
		DataDir:           filepath.Join(dir, "data"),
		ConfigPath:        filepath.Join(dir, "config.json"),
		DBPath:            filepath.Join(dir, "data", "stalewatch.db"),
		RestartMarkerPath: filepath.Join(dir, "data", "restart-requests.jsonl"),
	}
}

func TestRunRefusesWithoutTerminal(t *testing.T) {
	stdin, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	var out bytes.Buffer
	err = Run(config.Default(), tempPaths(t), stdin, &out, Options{})
	if !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("got %v, want ErrNotTerminal", err)
	}
	if out.Len() != 0 {
		t.Fatalf("printed before refusing: %q", out.String())
	}
}

func TestDecisionText(t *testing.T) {
	cfg := config.Default().AutoRestart
	noDefer := cfg
	noDefer.DeferWhenBusy = false
	cases := []struct {
		name string
		d    autorestart.Decision
		cfg  config.AutoRestart
		want string
	}{
		{"deferred", autorestart.Decision{Action: autorestart.ActionDefer}, cfg, "be DEFERRED while busy"},
		{"forced", autorestart.Decision{Action: autorestart.ActionRestart, Forced: autorestart.ForcedMemoryLimit}, cfg, "go ahead although busy (force_memory)"},
		{"quiet", autorestart.Decision{Action: autorestart.ActionRestart}, cfg, "go ahead (nothing busy)"},
		{"defer off", autorestart.Decision{Action: autorestart.ActionRestart}, noDefer, "go ahead (defer_when_busy is off)"},
	}
	for _, c := range cases {
		if got := decisionText(c.d, c.cfg); !strings.HasPrefix(got, c.want) {
			t.Errorf("%s: got %q, want prefix %q", c.name, got, c.want)
		}
	}
}

func TestServicePlanAndBounceWithNoServices(t *testing.T) {
	cfg := config.Default()
	cfg.Services = nil
	var out bytes.Buffer
	if err := printServicePlan(cfg, &out, 0); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "No services declared") {
		t.Fatalf("plan: %q", out.String())
	}
	out.Reset()
	paths := tempPaths(t)
	if err := bounceServices(cfg, paths, &out, 0, "manual"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing to bounce") {
		t.Fatalf("bounce: %q", out.String())
	}
	if _, err := os.Stat(paths.DataDir); !os.IsNotExist(err) {
		t.Fatalf("bounce with no services created %s", paths.DataDir)
	}
}

// TestAppendMarker checks markers are appended as one JSON object per line,
// the format the daemon reads on its next poll.
func TestAppendMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "restart-requests.jsonl")
	first := daemon.RestartMarker{RequestedAt: 100, OldPID: 1, NewPID: 2, NewStartedAt: 99, Reason: "stalewatch restart"}
	second := daemon.RestartMarker{RequestedAt: 200, OldPID: 2, NewPID: 3, NewStartedAt: 199, Reason: "stalewatch restart"}
	for _, m := range []daemon.RestartMarker{first, second} {
		if err := appendMarker(path, m); err != nil {
			t.Fatal(err)
		}
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var got []daemon.RestartMarker
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m daemon.RestartMarker
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			t.Fatalf("line %q: %v", sc.Text(), err)
		}
		got = append(got, m)
	}
	if len(got) != 2 || got[0] != first || got[1] != second {
		t.Fatalf("got %+v", got)
	}
}
