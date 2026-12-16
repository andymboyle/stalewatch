package main

import (
	"strings"
	"testing"
)

func TestLeakHelpAndErrors(t *testing.T) {
	code, _, errOut := runCaptured(t, t.TempDir(), "leak", "--help")
	if code != 0 || !strings.Contains(errOut, "Usage: stalewatch leak [--json] [--since D]") || !strings.Contains(errOut, "correlation is not proof") {
		t.Fatalf("--help: code %d, stderr %q", code, errOut)
	}
	code, out, _ := runCaptured(t, t.TempDir(), "leak", "--json", "--since", "soon")
	if code != 2 || !strings.Contains(out, `"schema": "stalewatch.error.v1"`) || !strings.Contains(out, "invalid --since") {
		t.Fatalf("bad --since: code %d, out %q", code, out)
	}
	code, out, _ = runCaptured(t, t.TempDir(), "leak", "--json")
	if code != 2 || !strings.Contains(out, "no stalewatch database yet") {
		t.Fatalf("no database: code %d, out %q", code, out)
	}
}
