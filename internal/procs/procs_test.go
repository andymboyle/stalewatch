package procs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestParsePsList(t *testing.T) {
	data, err := os.ReadFile("testdata/ps.txt")
	if err != nil {
		t.Fatal(err)
	}
	list := ParsePsList(string(data))
	if len(list) != 3 {
		t.Fatalf("got %d processes, want 3 (zombie and garbage skipped): %+v", len(list), list)
	}
	if list[1].PID != 51234 || list[1].PPID != 900 || list[1].TTY != "ttys004" || list[1].Name != "node" {
		t.Errorf("node row = %+v", list[1])
	}
	if list[2].Name != "Code Helper (Plugin)" || list[2].StartedAt.Day() != 1 {
		t.Errorf("helper row = %+v", list[2])
	}
}

func TestMatches(t *testing.T) {
	patterns := []string{"node", "Code Helper", "claude"}
	yes := []string{"node", "NODE", "Code Helper (Plugin)", "claude"}
	no := []string{"nodemon-ish", "Code Helperx", "zsh", "claudette"}
	for _, n := range yes {
		if !Matches(n, patterns) {
			t.Errorf("%q should match", n)
		}
	}
	for _, n := range no {
		if Matches(n, patterns) {
			t.Errorf("%q should not match", n)
		}
	}
}

func TestParseArgsAndLsof(t *testing.T) {
	args, err := os.ReadFile("testdata/args.txt")
	if err != nil {
		t.Fatal(err)
	}
	a := ParseArgs(string(args))
	if a[51234].Cmdline != "node /Users/user/project/node_modules/.bin/vite --port 5173" {
		t.Errorf("args = %+v", a[51234])
	}
	lsof, err := os.ReadFile("testdata/lsof.txt")
	if err != nil {
		t.Fatal(err)
	}
	c := ParseLsofCwd(string(lsof))
	if c[51234] != "/Users/user/project" || c[51300] != "/" {
		t.Errorf("cwds = %v", c)
	}
}

func TestWorktreeRoot(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "project")
	linked := filepath.Join(root, "project.feature")
	for _, d := range []string{filepath.Join(main, ".git"), filepath.Join(main, "src", "deep"), filepath.Join(linked, "src")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Linked worktrees have a .git file, not a directory.
	if err := os.WriteFile(filepath.Join(linked, ".git"), []byte("gitdir: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := WorktreeRoot(filepath.Join(main, "src", "deep")); got != main {
		t.Errorf("main checkout: got %q", got)
	}
	if got := WorktreeRoot(filepath.Join(linked, "src")); got != linked {
		t.Errorf("linked worktree: got %q", got)
	}
	if got := WorktreeRoot(""); got != "" {
		t.Errorf("empty: got %q", got)
	}
}

func TestTruncate(t *testing.T) {
	if truncate("abcdef", 3) != "abc..." || truncate("ab", 3) != "ab" {
		t.Error("truncate")
	}
}
