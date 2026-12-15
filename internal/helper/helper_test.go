package helper

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// call is one command the fake runner was asked to run.
type call struct {
	interactive bool
	cmd         string
}

// fakeRunner records commands and fails those whose command line contains a
// configured substring. visudo is optionally run for real (it is unprivileged
// with -cf) so the generated rule is checked by the real parser.
type fakeRunner struct {
	calls      []call
	failOn     string
	realVisudo bool
}

func (f *fakeRunner) run(interactive bool, name string, args ...string) ([]byte, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	f.calls = append(f.calls, call{interactive, line})
	if f.realVisudo && name == "/usr/sbin/visudo" {
		return exec.Command(name, args...).CombinedOutput()
	}
	if f.failOn != "" && strings.Contains(line, f.failOn) {
		return []byte("sudo: a password is required"), errors.New("exit status 1")
	}
	return nil, nil
}

func TestRule(t *testing.T) {
	r, err := Rule("someuser")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r, "\nsomeuser ALL=(root) NOPASSWD: /usr/bin/killall fseventsd\n") {
		t.Errorf("rule = %q", r)
	}
	if strings.Count(r, "NOPASSWD") != 1 {
		t.Errorf("rule must grant exactly one command: %q", r)
	}
	for _, bad := range []string{"", "root ALL", "a b", "x\nALL ALL=(ALL) ALL", "Some$user"} {
		if _, err := Rule(bad); err == nil {
			t.Errorf("Rule(%q) accepted", bad)
		}
	}
}

func TestInstallRefusesWithoutTTY(t *testing.T) {
	f := &fakeRunner{}
	var out strings.Builder
	if err := Install("someuser", false, strings.NewReader("y\n"), &out, f.run, t.TempDir()); !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("err = %v", err)
	}
	if err := Uninstall(false, strings.NewReader("y\n"), &out, f.run); !errors.Is(err, ErrNotTerminal) {
		t.Fatalf("uninstall err = %v", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("ran commands without a TTY: %v", f.calls)
	}
}

func TestInstallAbortsWithoutYes(t *testing.T) {
	f := &fakeRunner{}
	var out strings.Builder
	if err := Install("someuser", true, strings.NewReader("n\n"), &out, f.run, t.TempDir()); !errors.Is(err, ErrAborted) {
		t.Fatalf("err = %v", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("ran commands after a no: %v", f.calls)
	}
	if !strings.Contains(out.String(), "NOPASSWD: /usr/bin/killall fseventsd") {
		t.Errorf("did not show the rule first:\n%s", out.String())
	}
}

// TestInstallSequence checks the exact command sequence up to the privilege
// boundary, with the real visudo validating the generated file.
func TestInstallSequence(t *testing.T) {
	f := &fakeRunner{realVisudo: true}
	var out strings.Builder
	if err := Install("someuser", true, strings.NewReader("y\n"), &out, f.run, t.TempDir()); err != nil {
		t.Fatalf("install: %v\n%s", err, out.String())
	}
	if len(f.calls) != 4 {
		t.Fatalf("calls = %+v", f.calls)
	}
	if !strings.HasPrefix(f.calls[0].cmd, "/usr/sbin/visudo -cf ") || f.calls[0].interactive {
		t.Errorf("call 0 = %+v", f.calls[0])
	}
	if !strings.HasPrefix(f.calls[1].cmd, "/usr/bin/sudo install -m 0440 -o root -g wheel ") || !strings.HasSuffix(f.calls[1].cmd, " "+SudoersPath) || !f.calls[1].interactive {
		t.Errorf("call 1 = %+v", f.calls[1])
	}
	if f.calls[2].cmd != "/usr/bin/sudo -k" {
		t.Errorf("call 2 = %+v", f.calls[2])
	}
	if f.calls[3].cmd != "/usr/bin/sudo -n -l /usr/bin/killall fseventsd" || f.calls[3].interactive {
		t.Errorf("call 3 = %+v", f.calls[3])
	}
	for _, c := range f.calls {
		if strings.Contains(c.cmd, " -S") || (strings.Contains(c.cmd, "killall") && !strings.Contains(c.cmd, " -l ")) {
			t.Errorf("forbidden command %q", c.cmd)
		}
	}
}

func TestInstallReportsFailedVerification(t *testing.T) {
	f := &fakeRunner{failOn: "-n -l"}
	var out strings.Builder
	err := Install("someuser", true, strings.NewReader("y\n"), &out, f.run, t.TempDir())
	if err == nil || !strings.Contains(err.Error(), "still asks for a password") {
		t.Fatalf("err = %v", err)
	}
}

func TestKillIsNonInteractive(t *testing.T) {
	f := &fakeRunner{}
	if err := Kill(f.run); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || f.calls[0].cmd != "/usr/bin/sudo -n /usr/bin/killall fseventsd" || f.calls[0].interactive {
		t.Errorf("calls = %+v", f.calls)
	}
	f = &fakeRunner{failOn: "killall"}
	if err := Kill(f.run); err == nil || !strings.Contains(err.Error(), "password is required") {
		t.Errorf("err = %v", err)
	}
}

func TestSudoAllowsKill(t *testing.T) {
	if !sudoAllowsKill((&fakeRunner{}).run) {
		t.Error("ok sudo -l should mean allowed")
	}
	if sudoAllowsKill((&fakeRunner{failOn: "sudo"}).run) {
		t.Error("failing sudo -l should mean not allowed")
	}
}

func TestIsTerminalRejectsDevNull(t *testing.T) {
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if IsTerminal(f) {
		t.Error("/dev/null must not count as a terminal")
	}
}
