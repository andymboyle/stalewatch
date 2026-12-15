// Package launchd installs stalewatch's daemon as a per-user LaunchAgent.
//
// Install copies the running binary to BinDir/stalewatch (the copy launchd runs, so
// rebuilding in the source tree never swaps the binary under the daemon),
// optionally symlinks it into a directory on PATH, writes
// ~/Library/LaunchAgents/dev.stalewatch.daemon.plist and loads it with
// `launchctl bootstrap gui/<uid>`. Uninstall reverses each step. Nothing here needs
// root.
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
	"text/template"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
)

// Label is the launchd job label.
const Label = "dev.stalewatch.daemon"

// Options control where the binary goes.
type Options struct {
	BinDir  string // where the binary copy lives, e.g. ~/.local/bin
	LinkDir string // optional directory on PATH that gets a symlink to the copy; "" to skip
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

// PlistPath returns ~/Library/LaunchAgents/dev.stalewatch.daemon.plist.
func PlistPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, "Library", "LaunchAgents", Label+".plist"), nil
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
	self, err := os.Executable()
	if err != nil {
		return fmt.Errorf("locate running binary: %w", err)
	}
	if err := os.MkdirAll(opts.BinDir, 0o755); err != nil {
		return fmt.Errorf("create %s: %w", opts.BinDir, err)
	}
	target := filepath.Join(opts.BinDir, "stalewatch")
	if err := copyBinary(self, target); err != nil {
		return err
	}
	fmt.Fprintf(out, "installed binary  %s\n", target)

	if opts.LinkDir != "" {
		link := filepath.Join(opts.LinkDir, "stalewatch")
		existing, err := os.Readlink(link)
		switch {
		case err == nil && existing == target:
			fmt.Fprintf(out, "PATH symlink      %s (already present)\n", link)
		case err == nil:
			return fmt.Errorf("%s is a symlink to %s, not %s; remove it or pass --link-dir ''", link, existing, target)
		case errors.Is(err, os.ErrNotExist):
			if err := os.Symlink(target, link); err != nil {
				return fmt.Errorf("symlink %s: %w", link, err)
			}
			fmt.Fprintf(out, "PATH symlink      %s -> %s\n", link, target)
		default:
			return fmt.Errorf("%s exists and is not a symlink; refusing to overwrite it", link)
		}
	}

	if err := os.MkdirAll(paths.LogDir, 0o755); err != nil {
		return fmt.Errorf("create log dir: %w", err)
	}
	plistPath, err := PlistPath()
	if err != nil {
		return err
	}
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

	domain := "gui/" + strconv.Itoa(os.Getuid())
	// bootout first so re-installing picks up a new binary; failure means it was
	// not loaded, which is fine. bootout returns before the job is fully removed and
	// an immediate bootstrap then fails with "5: Input/output error", so wait until
	// `launchctl print` no longer finds the job (at most 15 s).
	_ = exec.Command("/bin/launchctl", "bootout", domain+"/"+Label).Run()
	for i := 0; i < 30; i++ {
		if exec.Command("/bin/launchctl", "print", domain+"/"+Label).Run() != nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if outb, err := exec.Command("/bin/launchctl", "bootstrap", domain, plistPath).CombinedOutput(); err != nil {
		return fmt.Errorf("launchctl bootstrap %s %s: %w: %s", domain, plistPath, err, outb)
	}
	fmt.Fprintf(out, "loaded            %s/%s\n", domain, Label)
	return nil
}

// Uninstall unloads the agent and removes the plist, binary copy and symlink. The
// database, config and logs are left in place.
func Uninstall(opts Options, out io.Writer) error {
	domain := "gui/" + strconv.Itoa(os.Getuid())
	if outb, err := exec.Command("/bin/launchctl", "bootout", domain+"/"+Label).CombinedOutput(); err != nil {
		fmt.Fprintf(out, "launchctl bootout: %v: %s (continuing; it may not have been loaded)\n", err, bytes.TrimSpace(outb))
	} else {
		fmt.Fprintf(out, "unloaded          %s/%s\n", domain, Label)
	}
	plistPath, err := PlistPath()
	if err != nil {
		return err
	}
	removeIfExists(plistPath, out)
	target := filepath.Join(opts.BinDir, "stalewatch")
	if opts.LinkDir != "" {
		link := filepath.Join(opts.LinkDir, "stalewatch")
		if existing, err := os.Readlink(link); err == nil && existing == target {
			removeIfExists(link, out)
		}
	}
	removeIfExists(target, out)
	fmt.Fprintln(out, "kept database, config and logs")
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
