// Package launchd installs stalewatch's daemon as a per-user LaunchAgent.
//
// Where the binary lives (one rule, see BinaryLocation):
//   - Installed by Homebrew (the running binary resolves into
//     <prefix>/Cellar/stalewatch/<version>/...): used in place. The LaunchAgent
//     points at <prefix>/opt/stalewatch/bin/stalewatch, the symlink Homebrew
//     keeps pointing at the current version, so `brew upgrade` never leaves the
//     agent on a deleted path. Nothing is copied.
//   - Anything else (built from source, downloaded tarball): copied to
//     BinDir/stalewatch (default ~/.local/bin), the copy launchd runs, so
//     rebuilding in the source tree never swaps the binary under the daemon.
//     An optional --link-dir adds a symlink in a directory on PATH.
//
// Neither depends on /opt/homebrew or /usr/local existing, so the same code
// works on Apple Silicon and Intel.
//
// Install then makes sure the config file exists, writes
// ~/Library/LaunchAgents/dev.stalewatch.daemon.plist and loads it with
// `launchctl bootstrap gui/<uid>`. Uninstall reverses each step and, with
// purge, also deletes data, config and logs. Nothing here needs root. launchctl
// goes through Options.Run so tests (and --skip-launchctl) never touch the
// user's real launchd domain.
package launchd

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"text/template"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
)

// Label is the launchd job label.
const Label = "dev.stalewatch.daemon"

// Runner runs a command and returns its combined output. ExecRunner in real runs.
type Runner func(name string, args ...string) ([]byte, error)

// ExecRunner runs a command for real.
func ExecRunner(name string, args ...string) ([]byte, error) {
	return exec.Command(name, args...).CombinedOutput()
}

// Options is everything Install and Uninstall need from the outside world.
type Options struct {
	Home    string // the user's home directory; the plist goes under it
	Self    string // the running binary, symlinks resolved (os.Executable + EvalSymlinks)
	BinDir  string // where a non-Homebrew binary is copied, e.g. ~/.local/bin
	LinkDir string // optional directory on PATH that gets a symlink to the copy; "" to skip
	PathEnv string // $PATH, only used to print a hint when the binary is not on it
	UID     int
	// Run executes launchctl. nil skips every launchctl call (--skip-launchctl):
	// files are written or removed but no job is loaded or unloaded.
	Run   Runner
	Sleep func(time.Duration)
	// HelperPresent and ClaudeHooksPresent drive uninstall's reminders.
	HelperPresent      bool
	ClaudeHooksPresent bool
}

// BinaryLocation applies the install-location rule to the resolved running
// binary. It returns the path the LaunchAgent should run and whether that is a
// Homebrew install (used in place, never copied or deleted).
func BinaryLocation(self, binDir string) (string, bool) {
	if i := strings.Index(self, "/Cellar/stalewatch/"); i > 0 {
		return filepath.Join(self[:i], "opt", "stalewatch", "bin", "stalewatch"), true
	}
	return filepath.Join(binDir, "stalewatch"), false
}

// plistTemplate: KeepAlive restarts the daemon if it exits; Nice and LowPriorityIO
// keep it out of the way of interactive work; ThrottleInterval stops a crash loop
// from spinning. ProcessType is Standard on purpose: under Background, child
// `log show` calls took 55-90 s of wall time and ~9 s of CPU instead of ~1.2 s and
// ~1.1 s, because the background CPU clamp makes logd's reader spin.
var plistTemplate = template.Must(template.New("plist").Parse(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>{{.Label}}</string>
  <key>ProgramArguments</key>
  <array>
    <string>{{.Binary}}</string>
    <string>daemon</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <true/>
  <key>ProcessType</key>
  <string>Standard</string>
  <key>Nice</key>
  <integer>10</integer>
  <key>LowPriorityIO</key>
  <true/>
  <key>ThrottleInterval</key>
  <integer>30</integer>
  <key>StandardOutPath</key>
  <string>{{.StdoutPath}}</string>
  <key>StandardErrorPath</key>
  <string>{{.StderrPath}}</string>
</dict>
</plist>
`))

// PlistPath returns <home>/Library/LaunchAgents/dev.stalewatch.daemon.plist.
func PlistPath(home string) string {
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist")
}

// RenderPlist returns the plist XML for a binary path.
func RenderPlist(binary string, paths config.Paths) ([]byte, error) {
	var buf bytes.Buffer
	err := plistTemplate.Execute(&buf, map[string]string{
		"Label":      Label,
		"Binary":     binary,
		"StdoutPath": filepath.Join(paths.LogDir, "launchd.out.log"),
		"StderrPath": filepath.Join(paths.LogDir, "launchd.err.log"),
	})
	return buf.Bytes(), err
}

// Install performs every install step and reports progress to out.
func Install(opts Options, paths config.Paths, out io.Writer) error {
	target, homebrew := BinaryLocation(opts.Self, opts.BinDir)
	if homebrew {
		fmt.Fprintf(out, "binary            %s (Homebrew install, used in place; survives brew upgrade)\n", target)
	} else {
		if err := os.MkdirAll(opts.BinDir, 0o755); err != nil {
			return fmt.Errorf("create %s: %w", opts.BinDir, err)
		}
		if err := copyBinary(opts.Self, target); err != nil {
			return err
		}
		fmt.Fprintf(out, "binary            %s (copied from %s)\n", target, opts.Self)
		if err := linkBinary(opts.LinkDir, target, out); err != nil {
			return err
		}
	}

	if _, statErr := os.Stat(paths.ConfigPath); errors.Is(statErr, os.ErrNotExist) {
		if _, err := config.Load(paths.ConfigPath); err != nil {
			return err
		}
		fmt.Fprintf(out, "config            %s (created with defaults)\n", paths.ConfigPath)
	} else if _, err := config.Load(paths.ConfigPath); err != nil {
		fmt.Fprintf(out, "config            %s kept as is, but it is invalid: %v\n", paths.ConfigPath, err)
	} else {
		fmt.Fprintf(out, "config            %s (existing, kept)\n", paths.ConfigPath)
	}

	if err := os.MkdirAll(paths.LogDir, 0o755); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	plistPath := PlistPath(opts.Home)
	data, err := RenderPlist(target, paths)
	if err != nil {
		return fmt.Errorf("render plist: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(plistPath, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", plistPath, err)
	}
	fmt.Fprintf(out, "LaunchAgent       %s\n", plistPath)

	domain := "gui/" + strconv.Itoa(opts.UID)
	if opts.Run == nil {
		fmt.Fprintf(out, "launchctl         skipped (--skip-launchctl); load it with: launchctl bootstrap %s %s\n", domain, plistPath)
	} else {
		if err := load(opts, domain, plistPath); err != nil {
			return err
		}
		fmt.Fprintf(out, "loaded            %s/%s\n", domain, Label)
	}

	if !homebrew && !onPath(opts.PathEnv, filepath.Dir(target)) && opts.LinkDir == "" {
		fmt.Fprintf(out, "\n%s is not on your PATH. Add it (for zsh: echo 'export PATH=\"%s:$PATH\"' >> ~/.zshrc)\nor re-run install with --link-dir <a directory on PATH>.\n", filepath.Dir(target), filepath.Dir(target))
	}
	running := "The daemon now runs"
	if opts.Run == nil {
		running = "Once loaded, the daemon runs"
	}
	fmt.Fprintf(out, `
%s in the background as you (not root) and starts at login.
It reads fseventsd's pid, memory and unified-log state records, and the
command lines, working directories and terminals of your watcher processes.
Everything stays in:
  %s (database)
  %s (logs)

macOS may show a "Background Items Added" notification naming stalewatch (or
the binary's signer). That is macOS reporting the new LaunchAgent; it is
expected. You can see or disable it in System Settings > General > Login Items.

Next:
  stalewatch doctor                 check that everything works (give it a minute)
  stalewatch status                 fseventsd health and stale processes
  stalewatch setup claude-code      optional: Claude Code hook and status line
  stalewatch install-helper         optional: passwordless restart (one sudoers line)

To remove: stalewatch uninstall (add --purge to delete data, config and logs).
`, running, paths.DataDir, paths.LogDir)
	return nil
}

// load boots out any previous copy of the job, waits until launchd has really
// removed it, then bootstraps the plist. bootout returns before the job is
// fully removed and an immediate bootstrap then fails with "5: Input/output
// error", so wait until `launchctl print` no longer finds the job (at most 15 s).
// A failing bootout means it was not loaded, which is fine.
func load(opts Options, domain, plistPath string) error {
	_, _ = opts.Run("/bin/launchctl", "bootout", domain+"/"+Label)
	for i := 0; i < 30; i++ {
		if _, err := opts.Run("/bin/launchctl", "print", domain+"/"+Label); err != nil {
			break
		}
		opts.Sleep(500 * time.Millisecond)
	}
	if outb, err := opts.Run("/bin/launchctl", "bootstrap", domain, plistPath); err != nil {
		return fmt.Errorf("launchctl bootstrap %s %s: %w: %s", domain, plistPath, err, bytes.TrimSpace(outb))
	}
	return nil
}

// linkBinary creates the optional PATH symlink; an existing symlink to the same
// target is fine, anything else at that path is left alone and reported.
func linkBinary(linkDir, target string, out io.Writer) error {
	if linkDir == "" {
		return nil
	}
	link := filepath.Join(linkDir, "stalewatch")
	existing, err := os.Readlink(link)
	switch {
	case err == nil && existing == target:
		fmt.Fprintf(out, "PATH symlink      %s (already present)\n", link)
	case err == nil:
		return fmt.Errorf("%s is a symlink to %s, not %s; remove it or drop --link-dir", link, existing, target)
	case errors.Is(err, os.ErrNotExist):
		if err := os.Symlink(target, link); err != nil {
			return fmt.Errorf("symlink %s: %w", link, err)
		}
		fmt.Fprintf(out, "PATH symlink      %s -> %s\n", link, target)
	default:
		return fmt.Errorf("%s exists and is not a symlink; refusing to overwrite it", link)
	}
	return nil
}

func onPath(pathEnv, dir string) bool {
	for _, p := range filepath.SplitList(pathEnv) {
		if filepath.Clean(p) == filepath.Clean(dir) {
			return true
		}
	}
	return false
}

// Uninstall unloads the agent and removes the plist, the binary copy (never a
// Homebrew binary: `brew uninstall stalewatch` owns that) and the symlink. With
// purge it also deletes the data directory (database, hook state, probe
// directory), the config directory and the logs; without it, it says what was
// kept.
func Uninstall(opts Options, paths config.Paths, purge bool, out io.Writer) error {
	if opts.ClaudeHooksPresent {
		fmt.Fprintln(out, "note: ~/.claude/settings.json still runs stalewatch. Remove it with `stalewatch setup claude-code --remove`")
		fmt.Fprintln(out, "      (run that before this command, or edit the file by hand once the binary is gone).")
	}
	if opts.HelperPresent {
		fmt.Fprintln(out, "note: the sudoers helper /etc/sudoers.d/stalewatch is still installed. Remove it with")
		fmt.Fprintln(out, "      `stalewatch uninstall-helper`, or by hand: sudo rm /etc/sudoers.d/stalewatch")
	}
	domain := "gui/" + strconv.Itoa(opts.UID)
	if opts.Run == nil {
		fmt.Fprintf(out, "launchctl         skipped (--skip-launchctl); unload with: launchctl bootout %s/%s\n", domain, Label)
	} else if outb, err := opts.Run("/bin/launchctl", "bootout", domain+"/"+Label); err != nil {
		fmt.Fprintf(out, "launchctl bootout: %v: %s (continuing; it may not have been loaded)\n", err, bytes.TrimSpace(outb))
	} else {
		fmt.Fprintf(out, "unloaded          %s/%s\n", domain, Label)
	}
	removeIfExists(PlistPath(opts.Home), out)
	target, homebrew := BinaryLocation(opts.Self, opts.BinDir)
	if homebrew {
		fmt.Fprintf(out, "kept              %s (Homebrew binary; remove with brew uninstall stalewatch)\n", target)
	} else {
		if opts.LinkDir != "" {
			link := filepath.Join(opts.LinkDir, "stalewatch")
			if existing, err := os.Readlink(link); err == nil && existing == target {
				removeIfExists(link, out)
			}
		}
		removeIfExists(target, out)
	}
	if !purge {
		fmt.Fprintf(out, "kept              %s, %s, %s\n", paths.DataDir, filepath.Dir(paths.ConfigPath), paths.LogDir)
		fmt.Fprintln(out, "                  (re-run with --purge to delete the database, config, logs and hook state)")
		return nil
	}
	for _, dir := range []string{paths.DataDir, filepath.Dir(paths.ConfigPath), paths.LogDir} {
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := os.RemoveAll(dir); err != nil {
			return fmt.Errorf("remove %s: %w", dir, err)
		}
		fmt.Fprintf(out, "removed           %s\n", dir)
	}
	return nil
}

func removeIfExists(path string, out io.Writer) {
	if err := os.Remove(path); err == nil {
		fmt.Fprintf(out, "removed           %s\n", path)
	} else if !errors.Is(err, os.ErrNotExist) {
		fmt.Fprintf(out, "could not remove %s: %v\n", path, err)
	}
}

// copyBinary writes src to dst via a temp file + rename so a running daemon's
// executable is replaced atomically rather than modified in place.
func copyBinary(src, dst string) error {
	if src == dst {
		return nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return fmt.Errorf("read %s: %w", src, err)
	}
	tmp := dst + ".tmp"
	if err := os.WriteFile(tmp, data, 0o755); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("rename %s: %w", tmp, err)
	}
	return nil
}
