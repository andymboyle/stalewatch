package main

// Tests call run() in-process with HOME set to a temp dir, so config.DefaultPaths
// points every file (config, database, logs) there and the live install is never
// touched. Only commands that are read-only or refuse early are exercised:
// restart is run with a non-terminal stdin, so it refuses before reading
// fseventsd or running sudo.

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andymboyle/stalewatch/internal/version"
)

// runCaptured runs one command with HOME set to home (a temp dir) and stdin on
// /dev/null, and returns its exit code, stdout and stderr.
func runCaptured(t *testing.T, home, cmd string, args ...string) (int, string, string) {
	t.Helper()
	t.Setenv("HOME", home)

	devnull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devnull.Close()
	outR, outW, _ := os.Pipe()
	errR, errW, _ := os.Pipe()
	savedIn, savedOut, savedErr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = devnull, outW, errW
	defer func() { os.Stdin, os.Stdout, os.Stderr = savedIn, savedOut, savedErr }()

	outC := make(chan string)
	errC := make(chan string)
	go func() { b, _ := io.ReadAll(outR); outC <- string(b) }()
	go func() { b, _ := io.ReadAll(errR); errC <- string(b) }()
	code := run(cmd, args)
	outW.Close()
	errW.Close()
	return code, <-outC, <-errC
}

func TestVersion(t *testing.T) {
	code, out, _ := runCaptured(t, t.TempDir(), "version")
	if code != 0 || strings.TrimSpace(out) != version.String() {
		t.Fatalf("code %d, out %q", code, out)
	}
}

func TestUnknownCommandShowsUsage(t *testing.T) {
	code, _, errOut := runCaptured(t, t.TempDir(), "frobnicate")
	if code != 2 || !strings.Contains(errOut, `unknown command "frobnicate"`) || !strings.Contains(errOut, "Usage: stalewatch") {
		t.Fatalf("code %d, stderr %q", code, errOut)
	}
}

func TestCommandHelpAndBadArguments(t *testing.T) {
	code, _, errOut := runCaptured(t, t.TempDir(), "history", "--help")
	if code != 0 || !strings.Contains(errOut, "Usage: stalewatch history [--json] [--hours N]") {
		t.Fatalf("--help: code %d, stderr %q", code, errOut)
	}
	code, _, errOut = runCaptured(t, t.TempDir(), "status", "extra")
	if code != 2 || !strings.Contains(errOut, `unexpected argument "extra"`) {
		t.Fatalf("positional: code %d, stderr %q", code, errOut)
	}
	code, _, _ = runCaptured(t, t.TempDir(), "churn", "--top", "many")
	if code != 2 {
		t.Fatalf("bad flag value: code %d", code)
	}
}

func TestConfigCheckWithoutConfigFile(t *testing.T) {
	code, out, _ := runCaptured(t, t.TempDir(), "config", "check", "--json")
	if code != 0 {
		t.Fatalf("code %d, out %q", code, out)
	}
	var res struct {
		Schema string `json:"schema"`
		Path   string `json:"path"`
		Valid  bool   `json:"valid"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	home, _ := os.UserHomeDir()
	if res.Schema != "stalewatch.config_check.v1" || !res.Valid || !strings.HasPrefix(res.Path, home) {
		t.Fatalf("got %+v (home %s)", res, home)
	}
}

func TestConfigCheckInvalidFile(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".config", "stalewatch", "config.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"no_such_key": 1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	code, out, _ := runCaptured(t, home, "config", "check")
	if code != 1 || !strings.HasPrefix(out, "config invalid:") {
		t.Fatalf("code %d, out %q", code, out)
	}
}

func TestRestartRefusesWithoutTerminal(t *testing.T) {
	code, out, errOut := runCaptured(t, t.TempDir(), "restart")
	if code != 2 || !strings.Contains(errOut, "interactive terminal") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, out, errOut)
	}
	if out != "" {
		t.Fatalf("restart printed before refusing: %q", out)
	}
}

func TestHistoryWithoutDatabaseFailsAsJSON(t *testing.T) {
	code, out, _ := runCaptured(t, t.TempDir(), "history", "--json")
	var res struct {
		Schema   string `json:"schema"`
		Command  string `json:"command"`
		ExitCode int    `json:"exit_code"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if code != 2 || res.Schema != "stalewatch.error.v1" || res.Command != "history" || res.ExitCode != 2 {
		t.Fatalf("code %d, got %+v", code, res)
	}
}

// TestColourControl: doctor (which runs without a database) prints no escape
// codes by default in tests (stdout is a pipe), colours with CLICOLOR_FORCE=1,
// stays plain when NO_COLOR is also set (NO_COLOR wins), and --json never
// carries colour.
func TestColourControl(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	_ = os.Unsetenv("NO_COLOR")
	t.Setenv("CLICOLOR_FORCE", "")
	_ = os.Unsetenv("CLICOLOR_FORCE")
	_, out, _ := runCaptured(t, t.TempDir(), "doctor")
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("default output has escape codes:\n%q", out)
	}

	t.Setenv("CLICOLOR_FORCE", "1")
	_, out, _ = runCaptured(t, t.TempDir(), "doctor")
	if !strings.Contains(out, "\x1b[31mfail\x1b[0m  ") {
		t.Fatalf("forced output lacks a red fail:\n%q", out)
	}
	_, out, _ = runCaptured(t, t.TempDir(), "doctor", "--json")
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("--json has escape codes:\n%q", out)
	}

	t.Setenv("NO_COLOR", "1")
	_, out, _ = runCaptured(t, t.TempDir(), "doctor")
	if strings.Contains(out, "\x1b[") {
		t.Fatalf("NO_COLOR did not win over CLICOLOR_FORCE:\n%q", out)
	}
}
