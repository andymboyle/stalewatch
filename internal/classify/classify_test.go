package classify

import (
	"os"
	"testing"
)

func TestFromBinary(t *testing.T) {
	cases := []struct {
		name     string
		procName string
		bin      Binary
		family   Family
		expect   Expectation
	}{
		{"homebrew node", "node", Binary{Path: "/opt/homebrew/Cellar/node/24.3.0/bin/node", Readable: true}, FamilyNode, Deaf},
		{"bun interpreter", "bun", Binary{Path: "/opt/homebrew/Cellar/bun/1.4.4/bin/bun", Readable: true}, FamilyBun, Deaf},
		{"claude native build", "claude", Binary{Path: "/opt/homebrew/lib/node_modules/@anthropic-ai/claude-code/bin/claude.exe", Readable: true, Bun: true}, FamilyBun, Deaf},
		{"claude binary replaced by update", "claude", Binary{Path: "/opt/homebrew/bin/claude"}, FamilyBun, Deaf},
		{"claude via npm runs under node", "claude", Binary{Path: "/usr/local/bin/node", Readable: true}, FamilyNode, Deaf},
		{"node SEA", "mytool", Binary{Path: "/usr/local/bin/mytool", Readable: true, NodeSEA: true}, FamilyNode, Deaf},
		{"go binary", "air", Binary{Path: "/home/u/go/bin/air", Readable: true, Go: true}, FamilyGo, Survives},
		{"framework python", "Python", Binary{Path: "/opt/homebrew/Frameworks/Python.framework/Versions/3.15/Resources/Python.app/Contents/MacOS/Python", Readable: true}, FamilyPython, Deaf},
		{"python3.12", "python3.12", Binary{Path: "/usr/bin/python3.12", Readable: true}, FamilyPython, Deaf},
		{"deno", "deno", Binary{Path: "/usr/local/bin/deno", Readable: true}, FamilyDeno, Unknown},
		{"electron helper", "Code Helper (Plugin)", Binary{Path: "/Applications/Code.app/Contents/Frameworks/Code Helper (Plugin).app/Contents/MacOS/Code Helper (Plugin)", Readable: true}, FamilyOther, Unknown},
		{"name only node", "node", Binary{}, FamilyNode, Deaf},
		{"name only unknown", "Finder", Binary{}, FamilyOther, Unknown},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v := FromBinary(c.procName, c.bin)
			if v.Family != c.family || v.Expectation != c.expect {
				t.Fatalf("got %s/%s (%s), want %s/%s", v.Family, v.Expectation, v.Signal, c.family, c.expect)
			}
			if v.Signal == "" || v.Evidence == "" {
				t.Fatalf("empty basis: %+v", v)
			}
		})
	}
}

func TestEveryFamilyHasOneRule(t *testing.T) {
	seen := map[Family]int{}
	for _, r := range Rules {
		seen[r.Family]++
		if r.Evidence == "" {
			t.Errorf("rule %s has no evidence", r.Family)
		}
	}
	for _, f := range []Family{FamilyNode, FamilyBun, FamilyDeno, FamilyPython, FamilyGo, FamilyOther} {
		if seen[f] != 1 {
			t.Errorf("family %s has %d rules, want 1", f, seen[f])
		}
	}
}

func TestParseProcargs(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want string
		ok   bool
	}{
		{"normal", append([]byte{2, 0, 0, 0}, []byte("/opt/homebrew/bin/node\x00\x00\x00node\x00x.js\x00")...), "/opt/homebrew/bin/node", true},
		{"too short", []byte{1, 0}, "", false},
		{"no path", []byte{1, 0, 0, 0, 0, 0}, "", false},
	}
	for _, c := range cases {
		got, err := ParseProcargs(c.raw)
		if (err == nil) != c.ok || got != c.want {
			t.Errorf("%s: got %q, %v", c.name, got, err)
		}
	}
}

// TestInspectGoBinary reads the test binary itself, a Go Mach-O file: no exec.
func TestInspectGoBinary(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	b := Inspect(exe)
	if !b.Readable || !b.Go || b.Bun || b.NodeSEA {
		t.Fatalf("got %+v", b)
	}
	if v := FromBinary("classify.test", b); v.Family != FamilyGo {
		t.Fatalf("got %+v", v)
	}
}
