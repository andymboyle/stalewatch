package doctor

import (
	"bytes"
	"strings"
	"testing"

	"github.com/andymboyle/stalewatch/internal/format"
)

// TestRenderColour: pass green, warn yellow, fail red, padded before the
// escape codes so the stripped coloured output equals the plain output.
func TestRenderColour(t *testing.T) {
	w := newWorld(t)
	w.install(t)
	w.sys.fseventsd = false
	r := Run(w.env)
	var plain, colored bytes.Buffer
	Render(&plain, r, false)
	Render(&colored, r, true)
	if strings.Contains(plain.String(), "\x1b[") {
		t.Fatalf("plain output has escape codes:\n%q", plain.String())
	}
	if got := format.StripANSI(colored.String()); got != plain.String() {
		t.Fatalf("stripped coloured output differs from plain:\n--- plain\n%s\n--- stripped\n%s", plain.String(), got)
	}
	out := colored.String()
	for _, want := range []string{"\n\x1b[31mfail\x1b[0m  fseventsd ", "\n\x1b[32mpass\x1b[0m  "} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%q", want, out)
		}
	}
	if got := paintStatus(true, Warn, "warn"); got != "\x1b[33mwarn\x1b[0m" {
		t.Errorf("warn: %q", got)
	}
}
