package launchd

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
)

func TestRenderPlist(t *testing.T) {
	data, err := RenderPlist("/Users/user/.local/bin/stalewatch", config.Paths{LogDir: "/Users/user/Library/Logs/stalewatch"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	for _, want := range []string{"<string>dev.stalewatch.daemon</string>", "<string>/Users/user/.local/bin/stalewatch</string>", "<string>daemon</string>",
		"<key>KeepAlive</key>", "<string>Standard</string>", "/Users/user/Library/Logs/stalewatch/launchd.err.log"} {
		if !strings.Contains(s, want) {
			t.Errorf("plist missing %q", want)
		}
	}
}

// TestBinaryLocation is the install-location rule: Homebrew Cellar binaries map
// to the stable opt path of the same prefix (Apple Silicon or Intel); anything
// else is copied into BinDir.
func TestBinaryLocation(t *testing.T) {
	cases := []struct {
		self, want string
		homebrew   bool
	}{
		{"/opt/homebrew/Cellar/stalewatch/0.1.0/bin/stalewatch", "/opt/homebrew/opt/stalewatch/bin/stalewatch", true},
		{"/usr/local/Cellar/stalewatch/0.2.0_1/bin/stalewatch", "/usr/local/opt/stalewatch/bin/stalewatch", true},
		{"/home/linuxbrew/.linuxbrew/Cellar/stalewatch/0.1.0/bin/stalewatch", "/home/linuxbrew/.linuxbrew/opt/stalewatch/bin/stalewatch", true},
		{"/Users/user/src/stalewatch/bin/stalewatch", "/Users/user/.local/bin/stalewatch", false},
		{"/Users/user/.local/bin/stalewatch", "/Users/user/.local/bin/stalewatch", false},
	}
	for _, c := range cases {
		got, hb := BinaryLocation(c.self, "/Users/user/.local/bin")
		if got != c.want || hb != c.homebrew {
			t.Errorf("BinaryLocation(%q) = %q, %v; want %q, %v", c.self, got, hb, c.want, c.homebrew)
		}
	}
}

// fakeLaunchctl records calls; print fails (job gone) so load does not wait.
type fakeLaunchctl struct{ calls []string }

func (f *fakeLaunchctl) run(name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, strings.Join(append([]string{filepath.Base(name)}, args...), " "))
	if len(args) > 0 && args[0] == "print" {
		return nil, errors.New("not found")
	}
	return nil, nil
}

func scratch(t *testing.T) (Options, config.Paths, *fakeLaunchctl) {
	home := t.TempDir()
	self := filepath.Join(t.TempDir(), "stalewatch")
	if err := os.WriteFile(self, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	fake := &fakeLaunchctl{}
	opts := Options{Home: home, Self: self, BinDir: filepath.Join(home, ".local", "bin"), UID: 501, Run: fake.run, Sleep: func(time.Duration) {}}
	paths := config.Paths{
		DataDir:    filepath.Join(home, "Library", "Application Support", "stalewatch"),
		ConfigPath: filepath.Join(home, ".config", "stalewatch", "config.json"),
		LogDir:     filepath.Join(home, "Library", "Logs", "stalewatch"),
	}
	return opts, paths, fake
}

func TestInstallThenUninstallPurge(t *testing.T) {
	opts, paths, fake := scratch(t)
	var out bytes.Buffer
	if err := Install(opts, paths, &out); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(opts.BinDir, "stalewatch"), paths.ConfigPath, PlistPath(opts.Home)} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("missing after install: %s", p)
		}
	}
	wantCalls := "launchctl bootout gui/501/dev.stalewatch.daemon|launchctl print gui/501/dev.stalewatch.daemon|launchctl bootstrap gui/501 " + PlistPath(opts.Home)
	if got := strings.Join(fake.calls, "|"); got != wantCalls {
		t.Errorf("launchctl calls = %s", got)
	}
	for _, want := range []string{"created with defaults", "Background Items Added", "stalewatch uninstall", "is not on your PATH"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("install output lacks %q:\n%s", want, out.String())
		}
	}

	if err := os.MkdirAll(paths.DataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	opts.ClaudeHooksPresent, opts.HelperPresent = true, true
	if err := Uninstall(opts, paths, true, &out); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(opts.BinDir, "stalewatch"), PlistPath(opts.Home), paths.DataDir, filepath.Dir(paths.ConfigPath), paths.LogDir} {
		if _, err := os.Stat(p); err == nil {
			t.Errorf("still present after purge: %s", p)
		}
	}
	for _, want := range []string{"setup claude-code --remove", "uninstall-helper"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("uninstall output lacks %q:\n%s", want, out.String())
		}
	}
}

// TestUninstallKeepsDataAndHomebrewBinary: without purge data stays; a Homebrew
// binary is never deleted; --skip-launchctl (Run nil) calls nothing.
func TestUninstallKeepsDataAndHomebrewBinary(t *testing.T) {
	opts, paths, _ := scratch(t)
	opts.Run = nil
	cellar := filepath.Join(opts.Home, "brew", "Cellar", "stalewatch", "0.1.0", "bin")
	if err := os.MkdirAll(cellar, 0o755); err != nil {
		t.Fatal(err)
	}
	opts.Self = filepath.Join(cellar, "stalewatch")
	if err := os.WriteFile(opts.Self, []byte("binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := Install(opts, paths, &out); err != nil {
		t.Fatal(err)
	}
	plist, _ := os.ReadFile(PlistPath(opts.Home))
	if !strings.Contains(string(plist), filepath.Join(opts.Home, "brew", "opt", "stalewatch", "bin", "stalewatch")) {
		t.Errorf("plist does not use the opt path:\n%s", plist)
	}
	if err := Uninstall(opts, paths, false, &out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(opts.Self); err != nil {
		t.Error("Homebrew binary removed")
	}
	if _, err := os.Stat(paths.ConfigPath); err != nil {
		t.Error("config removed without --purge")
	}
	if !strings.Contains(out.String(), "--purge") {
		t.Errorf("no purge hint:\n%s", out.String())
	}
}
