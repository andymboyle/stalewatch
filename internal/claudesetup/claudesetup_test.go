package claudesetup

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const bin = "/Users/user/.local/bin/stalewatch"

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func decode(t *testing.T, data []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("output is not JSON: %v\n%s", err, data)
	}
	return m
}

// countOurs counts stalewatch hook handlers per event in a decoded document.
func countOurs(doc map[string]any) map[string]int {
	counts := map[string]int{}
	hooks, _ := doc["hooks"].(map[string]any)
	for event, groups := range hooks {
		for _, g := range groups.([]any) {
			for _, h := range g.(map[string]any)["hooks"].([]any) {
				if IsStalewatchCommand(h.(map[string]any)["command"].(string), "hook") {
					counts[event]++
				}
			}
		}
	}
	return counts
}

func TestIsStalewatchCommand(t *testing.T) {
	cases := []struct {
		cmd, sub string
		want     bool
	}{
		{"/Users/user/.local/bin/stalewatch hook", "hook", true},
		{"stalewatch hook", "hook", true},
		{`"/Applications/My Tools/x/stalewatch" hook`, "hook", true},
		{"/opt/homebrew/opt/stalewatch/bin/stalewatch statusline", "statusline", true},
		{"stalewatch statusline", "hook", false},
		{"/usr/bin/stalewatcher hook", "hook", false},
		{"echo stalewatch hook", "hook", false},
		{"stalewatch", "hook", false},
	}
	for _, c := range cases {
		if got := IsStalewatchCommand(c.cmd, c.sub); got != c.want {
			t.Errorf("IsStalewatchCommand(%q, %q) = %v", c.cmd, c.sub, got)
		}
	}
}

// TestPlanAdd covers adding to every starting shape.
func TestPlanAdd(t *testing.T) {
	cases := []struct {
		name        string
		data        []byte
		opts        Options
		wantChanged bool
		wantErr     string
		wantStatus  string // expected statusLine.command after ("" = absent)
	}{
		{"no file", nil, Options{Binary: bin}, true, "", bin + " statusline"},
		{"empty file", fixture(t, "empty.json"), Options{Binary: bin}, true, "", bin + " statusline"},
		{"other tool hooks", fixture(t, "other_tool.json"), Options{Binary: bin}, true, "", bin + " statusline"},
		{"already set up by hand", fixture(t, "already.json"), Options{Binary: "/opt/homebrew/opt/stalewatch/bin/stalewatch"}, false, "", ""},
		{"other status line refused", fixture(t, "other_statusline.json"), Options{Binary: bin}, false, "statusLine is already set", ""},
		{"other status line forced", fixture(t, "other_statusline.json"), Options{Binary: bin, Force: true}, true, "", bin + " statusline"},
		{"other status line, hooks only", fixture(t, "other_statusline.json"), Options{Binary: bin, NoStatusLine: true}, true, "", "~/.claude/statusline.sh"},
		{"malformed refused", fixture(t, "malformed.json"), Options{Binary: bin}, false, "not valid JSON", ""},
		{"hooks wrong type refused", []byte(`{"hooks": []}`), Options{Binary: bin}, false, "not a JSON object", ""},
		{"top level array refused", []byte(`[]`), Options{Binary: bin}, false, "not valid JSON", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			res, err := Plan(c.data, c.opts)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err = %v, want %q", err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if res.Changed != c.wantChanged {
				t.Fatalf("changed = %v, notes %v", res.Changed, res.Notes)
			}
			if !res.Changed {
				return
			}
			doc := decode(t, res.Output)
			if got := countOurs(doc); got["SessionStart"] != 1 || got["UserPromptSubmit"] != 1 {
				t.Errorf("stalewatch hooks per event = %v", got)
			}
			sl, _ := doc["statusLine"].(map[string]any)
			if got, _ := sl["command"].(string); got != c.wantStatus {
				t.Errorf("statusLine.command = %q, want %q", got, c.wantStatus)
			}
			// Re-applying is a no-op.
			again, err := Plan(res.Output, c.opts)
			if err != nil || again.Changed {
				t.Errorf("second apply changed=%v err=%v", again.Changed, err)
			}
		})
	}
}

// TestPlanAddPreservesEverythingElse: other keys, other tools' hooks and
// matchers survive unchanged in meaning and order, and numbers keep their
// written form.
func TestPlanAddPreservesEverythingElse(t *testing.T) {
	before := fixture(t, "other_tool.json")
	res, err := Plan(before, Options{Binary: bin})
	if err != nil {
		t.Fatal(err)
	}
	out := string(res.Output)
	if !strings.Contains(out, "1.5e2") {
		t.Error("number form changed")
	}
	order := []string{`"model"`, `"permissions"`, `"hooks"`, `"PreToolUse"`, `"SessionStart"`, `"UserPromptSubmit"`, `"cleanupPeriodDays"`, `"statusLine"`}
	last := -1
	for _, k := range order {
		i := strings.Index(out, k)
		if i <= last {
			t.Fatalf("key %s out of order in:\n%s", k, out)
		}
		last = i
	}
	a, b := decode(t, before), decode(t, res.Output)
	for _, k := range []string{"model", "permissions", "cleanupPeriodDays"} {
		if !reflect.DeepEqual(a[k], b[k]) {
			t.Errorf("%s changed", k)
		}
	}
	ah, bh := a["hooks"].(map[string]any), b["hooks"].(map[string]any)
	if !reflect.DeepEqual(ah["PreToolUse"], bh["PreToolUse"]) {
		t.Error("PreToolUse changed")
	}
	if got := bh["SessionStart"].([]any); len(got) != 2 || !reflect.DeepEqual(got[0], ah["SessionStart"].([]any)[0]) {
		t.Errorf("SessionStart groups = %v", got)
	}
}

// TestPlanRemove: removing after adding restores the original document; a
// handler sharing a group with another tool's handler is removed alone; another
// tool's status line is left.
func TestPlanRemove(t *testing.T) {
	for _, name := range []string{"other_tool.json", "empty.json"} {
		before := fixture(t, name)
		added, err := Plan(before, Options{Binary: bin})
		if err != nil {
			t.Fatal(err)
		}
		removed, err := Plan(added.Output, Options{Remove: true})
		if err != nil || !removed.Changed {
			t.Fatalf("%s: remove changed=%v err=%v", name, removed.Changed, err)
		}
		want := map[string]any{}
		if len(bytes.TrimSpace(before)) > 0 {
			want = decode(t, before)
		}
		if got := decode(t, removed.Output); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: remove did not restore the original:\n%s", name, removed.Output)
		}
	}

	res, err := Plan(fixture(t, "shared_group.json"), Options{Remove: true})
	if err != nil {
		t.Fatal(err)
	}
	doc := decode(t, res.Output)
	handlers := doc["hooks"].(map[string]any)["UserPromptSubmit"].([]any)[0].(map[string]any)["hooks"].([]any)
	if len(handlers) != 1 || handlers[0].(map[string]any)["command"] != "/usr/local/bin/prompt-logger" {
		t.Errorf("shared group after remove = %v", handlers)
	}

	res, err = Plan(fixture(t, "other_statusline.json"), Options{Remove: true})
	if err != nil || res.Changed {
		t.Errorf("other status line: changed=%v err=%v", res.Changed, err)
	}
	if _, err := Plan(fixture(t, "malformed.json"), Options{Remove: true}); err == nil {
		t.Error("malformed accepted on remove")
	}
}

// TestApply covers the file side: dry run writes nothing, apply writes a backup
// first, re-apply is a no-op, a refusal changes nothing.
func TestApply(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "settings.json")
	original := fixture(t, "other_tool.json")
	if err := os.WriteFile(path, original, 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 15, 17, 40, 0, 0, time.UTC)
	var out bytes.Buffer

	if err := Apply(path, Options{Binary: bin}, true, now, &out); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, original) {
		t.Fatal("dry run wrote the file")
	}
	if !strings.Contains(out.String(), "+ ") || !strings.Contains(out.String(), "dry run") {
		t.Errorf("dry run output:\n%s", out.String())
	}

	out.Reset()
	if err := Apply(path, Options{Binary: bin}, false, now, &out); err != nil {
		t.Fatal(err)
	}
	backup := path + ".stalewatch-backup-20261215-174000"
	if got, _ := os.ReadFile(backup); !bytes.Equal(got, original) {
		t.Error("backup missing or different")
	}
	if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode().Perm())
	}
	written, _ := os.ReadFile(path)

	out.Reset()
	if err := Apply(path, Options{Binary: bin}, false, now.Add(time.Minute), &out); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); !bytes.Equal(got, written) || !strings.Contains(out.String(), "nothing to change") {
		t.Errorf("re-apply changed the file:\n%s", out.String())
	}

	other := filepath.Join(dir, "other.json")
	if err := os.WriteFile(other, fixture(t, "other_statusline.json"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Apply(other, Options{Binary: bin}, false, now, &out)
	if !errors.Is(err, ErrStatusLineTaken) {
		t.Fatalf("err = %v", err)
	}
	if matches, _ := filepath.Glob(other + ".stalewatch-backup-*"); len(matches) != 0 {
		t.Error("refusal wrote a backup")
	}

	missing := filepath.Join(dir, "new", "settings.json")
	if err := Apply(missing, Options{Binary: bin}, false, now, &out); err != nil {
		t.Fatal(err)
	}
	in, err := Inspect(missing)
	if err != nil || len(in.Hooks) != 2 || in.StatusLine == "" {
		t.Errorf("Inspect after create = %+v, %v", in, err)
	}
}

func TestDiff(t *testing.T) {
	got := Diff("a\nb\nc\n", "a\nB\nc\nd\n")
	want := "  a\n- b\n+ B\n  c\n+ d\n"
	if got != want {
		t.Fatalf("Diff =\n%s\nwant\n%s", got, want)
	}
	if got := Diff("", "{}\n"); got != "+ {}\n" {
		t.Fatalf("Diff from empty = %q", got)
	}
}
