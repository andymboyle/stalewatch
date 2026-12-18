package report

import (
	"bytes"
	"strings"
	"testing"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/format"
)

// renderBoth runs render once plain and once coloured and fails when the
// coloured output, with its escape codes stripped, differs from the plain one
// (same text, same column alignment). It returns the coloured output.
func renderBoth(t *testing.T, render func(*bytes.Buffer, bool)) string {
	t.Helper()
	var plain, colored bytes.Buffer
	render(&plain, false)
	render(&colored, true)
	if strings.Contains(plain.String(), "\x1b[") {
		t.Fatalf("plain output has escape codes:\n%q", plain.String())
	}
	if got := format.StripANSI(colored.String()); got != plain.String() {
		t.Fatalf("stripped coloured output differs from plain:\n--- plain\n%s\n--- stripped\n%s", plain.String(), got)
	}
	return colored.String()
}

func mustContain(t *testing.T, out string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(out, w) {
			t.Errorf("output lacks %q:\n%q", w, out)
		}
	}
}

func TestStaleColour(t *testing.T) {
	st, live := evidenceFixture(t)
	r, err := BuildStale(st, live)
	if err != nil {
		t.Fatal(err)
	}
	out := renderBoth(t, func(b *bytes.Buffer, c bool) { RenderStale(b, r, c) })
	mustContain(t, out,
		"1 \x1b[31mconfirmed deaf\x1b[0m, 1 \x1b[33mexpected deaf\x1b[0m, 1 \x1b[32malive\x1b[0m, 1 \x1b[2mno watcher\x1b[0m, 0 \x1b[2munknown\x1b[0m, 0 \x1b[32mexpected fine\x1b[0m",
		"\n\x1b[31m[confirmed deaf]\x1b[0m [tty ttys005]",
		"\n\x1b[33m[expected deaf]\x1b[0m [tty ",
		"\n\x1b[32m[alive]\x1b[0m [tty ",
		"\n\x1b[2m[no watcher]\x1b[0m [tty ")
}

func TestStatusColour(t *testing.T) {
	st, live := evidenceFixture(t)
	s, err := BuildStatus(st, config.Default(), live, 0)
	if err != nil {
		t.Fatal(err)
	}
	out := renderBoth(t, func(b *bytes.Buffer, c bool) { RenderStatus(b, s, c) })
	mustContain(t, out,
		"\x1b[2mfseventsd\x1b[0m   pid ",
		"\x1b[2mverdict\x1b[0m     \x1b[33mpossibly_stale\x1b[0m (exit 1)",
		"            1 \x1b[31mconfirmed deaf\x1b[0m, 1 \x1b[33mexpected deaf\x1b[0m")
	// The fixture's memory is over the threshold: that alert value is red,
	// the string-table one stays plain.
	if s.Alerts.MemoryOverThreshold {
		mustContain(t, out, ": \x1b[31mtrue\x1b[0m, string_table>")
	}

	// status --pid: the "pid N" field is dimmed and the label in the
	// explanation is coloured.
	sc, err := BuildStatus(st, config.Default(), live, 101)
	if err != nil {
		t.Fatal(err)
	}
	out = renderBoth(t, func(b *bytes.Buffer, c bool) { RenderStatus(b, sc, c) })
	mustContain(t, out, "\x1b[2mpid 101\x1b[0m      ")
	if !strings.Contains(out, "\x1b[31mconfirmed deaf\x1b[0m: ") && !strings.Contains(out, "\x1b[33mexpected deaf\x1b[0m: ") {
		t.Errorf("explanation label not coloured:\n%q", out)
	}
}

func TestStatusVerdictColours(t *testing.T) {
	for verdict, want := range map[string]string{
		"ok":             "\x1b[32mok\x1b[0m",
		"possibly_stale": "\x1b[33mpossibly_stale\x1b[0m",
		"alert":          "\x1b[31malert\x1b[0m",
		"error":          "\x1b[31merror\x1b[0m",
	} {
		if got := paintStatusVerdict(true, verdict); got != want {
			t.Errorf("%s: %q, want %q", verdict, got, want)
		}
	}
}

func TestPaintLabelsWholeWordsOnly(t *testing.T) {
	got := paintLabels(true, "keepalived (pid 3) is alive, expected deaf")
	want := "keepalived (pid 3) is \x1b[32malive\x1b[0m, \x1b[33mexpected deaf\x1b[0m"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := paintLabels(false, "alive"); got != "alive" {
		t.Errorf("colour off: %q", got)
	}
}

func TestHistoryColour(t *testing.T) {
	h := HistoryReport{WindowHours: 1, Instances: []HistoryInstance{
		{PID: 10, StartedAt: "2026-01-01T00:00:00Z", FirstSeen: "2026-01-01T00:00:00Z", LastSeen: "2026-01-01T01:00:00Z"},
		{PID: 11, StartedAt: "2026-01-01T01:00:00Z", FirstSeen: "2026-01-01T01:00:00Z", LastSeen: "2026-01-01T02:00:00Z", IsRestart: true, RestartSource: "manual"},
	}}
	out := renderBoth(t, func(b *bytes.Buffer, c bool) { RenderHistory(b, h, c) })
	mustContain(t, out, "\x1b[33mRESTART\x1b[0m, source manual")
	if strings.Count(out, "\x1b[") != 2 {
		t.Errorf("only RESTART should be coloured:\n%q", out)
	}
}
