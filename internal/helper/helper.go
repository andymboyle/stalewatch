// Package helper manages the one privilege stalewatch can use: a sudoers drop-in
// that lets the user run exactly `/usr/bin/killall fseventsd` as root without a
// password. There is no root daemon and no setuid binary; the whole grant is one
// line the user can read in /etc/sudoers.d/stalewatch.
//
// Who uses it:
//   - `stalewatch install-helper` / `uninstall-helper` (Install / Uninstall) write
//     and remove the file through `sudo`, which prompts on the terminal itself.
//     stalewatch never reads, passes or stores a password and never uses `sudo -S`.
//   - `stalewatch status` and the daemon call Installed, which never prompts.
//   - `stalewatch restart` and the daemon's auto-restart call Kill, which runs
//     `sudo -n` (non-interactive: fails instead of prompting).
//
// Every command goes through a Runner so tests never run sudo, visudo or killall.
package helper

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// SudoersPath is where the drop-in lives. macOS's /etc/sudoers includes
// /private/etc/sudoers.d.
const SudoersPath = "/etc/sudoers.d/stalewatch"

// KillCommand is the one command the rule allows, exactly as sudo must see it.
var KillCommand = []string{"/usr/bin/killall", "fseventsd"}

// ErrNotTerminal: installing or removing the helper needs a human at a terminal.
var ErrNotTerminal = errors.New("this command must be run from an interactive terminal (stdin is not a TTY): sudo will prompt for your password")

// ErrAborted is returned when the user does not confirm.
var ErrAborted = errors.New("aborted: nothing was changed")

// Runner executes a command. interactive=true attaches the terminal (stdin,
// stdout, stderr) so sudo can prompt; otherwise stdin is /dev/null and output is
// captured. Real runs use ExecRunner; tests pass a fake that records calls.
type Runner func(interactive bool, name string, args ...string) ([]byte, error)

// ExecRunner runs commands for real. Non-interactive commands get a 10 s timeout
// and no stdin, so a misbehaving sudo can never hang or prompt.
func ExecRunner(interactive bool, name string, args ...string) ([]byte, error) {
	if interactive {
		cmd := exec.Command(name, args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		return nil, cmd.Run()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = nil
	return cmd.CombinedOutput()
}

var validUser = regexp.MustCompile(`^[a-z_][a-z0-9_.-]*$`)

// Rule returns the sudoers file content for a user.
func Rule(user string) (string, error) {
	if !validUser.MatchString(user) {
		return "", fmt.Errorf("refusing to write a sudoers rule for unusual user name %q", user)
	}
	return fmt.Sprintf(`# Installed by "stalewatch install-helper". Lets %s restart fseventsd without a
# password so the stalewatch daemon can do it unattended. It allows this one
# command and nothing else. Remove with "stalewatch uninstall-helper".
%s ALL=(root) NOPASSWD: %s
`, user, user, strings.Join(KillCommand, " ")), nil
}

// Installed reports whether the drop-in exists and sudo grants the kill command
// without a password. The sudo check runs only when the file exists and uses
// `sudo -n -l <command>`, which lists rather than runs the command and fails
// immediately instead of prompting. stat works on /etc/sudoers.d (0755) even
// though the file itself (0440 root) is unreadable.
func Installed(run Runner) bool {
	if _, err := os.Stat(SudoersPath); err != nil {
		return false
	}
	return sudoAllowsKill(run)
}

func sudoAllowsKill(run Runner) bool {
	args := append([]string{"-n", "-l"}, KillCommand...)
	_, err := run(false, "/usr/bin/sudo", args...)
	return err == nil
}

// Kill runs `sudo -n /usr/bin/killall fseventsd`. It never prompts: without the
// helper it fails with sudo's "a password is required".
func Kill(run Runner) error {
	args := append([]string{"-n"}, KillCommand...)
	out, err := run(false, "/usr/bin/sudo", args...)
	if err != nil {
		return fmt.Errorf("sudo -n %s: %w: %s", strings.Join(KillCommand, " "), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// IsTerminal reports whether f is a terminal. It asks the terminal driver
// (TIOCGETA) rather than checking for a character device, because /dev/null is a
// character device too and must count as "not a terminal".
func IsTerminal(f *os.File) bool {
	_, err := unix.IoctlGetTermios(int(f.Fd()), unix.TIOCGETA)
	return err == nil
}

// Install explains, validates and installs the drop-in. Steps: refuse without a
// TTY; print the rule and why; confirm; write a temp file; `visudo -cf` it; `sudo
// install -m 0440 -o root -g wheel` it (sudo prompts on the terminal); drop the
// cached sudo timestamp with `sudo -k` so the final check proves the NOPASSWD rule
// rather than a cached password; confirm with `sudo -n -l` (lists, never kills).
func Install(user string, isTTY bool, in io.Reader, out io.Writer, run Runner, tmpDir string) error {
	if !isTTY {
		return ErrNotTerminal
	}
	rule, err := Rule(user)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "This installs %s (mode 0440, owner root:wheel) containing:\n\n%s\n", SudoersPath, indent(rule))
	fmt.Fprintln(out, "Why: with it, the stalewatch daemon can run `sudo -n /usr/bin/killall fseventsd`")
	fmt.Fprintln(out, "without a password, and only that command. It is used by `stalewatch restart` and,")
	fmt.Fprintln(out, "if you set auto_restart.enabled in the config, by the daemon's unattended restart.")
	fmt.Fprintln(out, "sudo will ask for your password once to install the file.")
	if !confirm(in, out, "\nInstall it? [y/N] ") {
		return ErrAborted
	}

	f, err := os.CreateTemp(tmpDir, "stalewatch-sudoers-*")
	if err != nil {
		return fmt.Errorf("create temp sudoers file: %w", err)
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.WriteString(rule); err != nil {
		_ = f.Close()
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close %s: %w", tmp, err)
	}
	if outb, err := run(false, "/usr/sbin/visudo", "-cf", tmp); err != nil {
		return fmt.Errorf("visudo -cf rejected the generated rule: %w: %s", err, strings.TrimSpace(string(outb)))
	}
	fmt.Fprintln(out, "visudo: syntax OK")
	if _, err := run(true, "/usr/bin/sudo", "install", "-m", "0440", "-o", "root", "-g", "wheel", tmp, SudoersPath); err != nil {
		return fmt.Errorf("sudo install %s: %w", SudoersPath, err)
	}
	_, _ = run(false, "/usr/bin/sudo", "-k")
	if !sudoAllowsKill(run) {
		return fmt.Errorf("installed %s but `sudo -n -l %s` still asks for a password; check that /etc/sudoers includes /private/etc/sudoers.d", SudoersPath, strings.Join(KillCommand, " "))
	}
	fmt.Fprintf(out, "installed %s; verified with `sudo -n -l %s` (fseventsd was not touched)\n", SudoersPath, strings.Join(KillCommand, " "))
	return nil
}

// Uninstall removes the drop-in with `sudo rm -f` (sudo prompts on the terminal)
// and checks it is gone.
func Uninstall(isTTY bool, in io.Reader, out io.Writer, run Runner) error {
	if !isTTY {
		return ErrNotTerminal
	}
	fmt.Fprintf(out, "This removes %s; stalewatch restart will prompt for a password again and\nthe daemon's auto-restart will be unable to act.\n", SudoersPath)
	if !confirm(in, out, "Remove it? [y/N] ") {
		return ErrAborted
	}
	if _, err := run(true, "/usr/bin/sudo", "rm", "-f", SudoersPath); err != nil {
		return fmt.Errorf("sudo rm %s: %w", SudoersPath, err)
	}
	_, _ = run(false, "/usr/bin/sudo", "-k")
	if _, err := os.Stat(SudoersPath); err == nil {
		return fmt.Errorf("%s still exists after removal", SudoersPath)
	}
	fmt.Fprintf(out, "removed %s\n", SudoersPath)
	return nil
}

func confirm(in io.Reader, out io.Writer, prompt string) bool {
	fmt.Fprint(out, prompt)
	answer, _ := bufio.NewReader(in).ReadString('\n')
	return strings.ToLower(strings.TrimSpace(answer)) == "y"
}

func indent(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	for i := range lines {
		lines[i] = "    " + lines[i]
	}
	return strings.Join(lines, "\n") + "\n"
}
