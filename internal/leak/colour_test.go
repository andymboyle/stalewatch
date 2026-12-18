package leak

import (
	"bytes"
	"strings"
	"testing"

	"github.com/andymboyle/stalewatch/internal/format"
)

// TestVerdictColour: only the capitalised verdict word is coloured, and the
// coloured report stripped of escapes equals the plain report.
func TestVerdictColour(t *testing.T) {
	for v, want := range map[string]string{
		VerdictSupports:    "\x1b[32mSUPPORTS\x1b[0m the hypothesis",
		VerdictContradicts: "\x1b[31mCONTRADICTS\x1b[0m the hypothesis",
		VerdictNotEnough:   "\x1b[33mNOT ENOUGH DATA YET\x1b[0m",
	} {
		if got := verdictLabel(v, true); got != want {
			t.Errorf("%s: %q, want %q", v, got, want)
		}
	}

	in := Input{}
	addInstance(&in, 1, 100, t0, []hourSpec{{1200, 12000}, {37200, 372000}, {13200, 132000}}, 5<<20, 0)
	window(&in, 3)
	r := Analyze(in, DefaultThresholds())
	var plain, colored bytes.Buffer
	Render(&plain, r, false)
	Render(&colored, r, true)
	if strings.Contains(plain.String(), "\x1b[") {
		t.Fatalf("plain output has escape codes")
	}
	if format.StripANSI(colored.String()) != plain.String() {
		t.Fatalf("stripped coloured output differs from plain")
	}
	if !strings.Contains(colored.String(), "verdict     \x1b[33mNOT ENOUGH DATA YET\x1b[0m") {
		t.Errorf("verdict line not coloured:\n%q", colored.String())
	}
}
