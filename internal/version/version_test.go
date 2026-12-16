package version

import "testing"

// TestStringUsesBuildValues checks String reflects whatever -ldflags -X set.
func TestStringUsesBuildValues(t *testing.T) {
	saved := [3]string{Version, Commit, Date}
	t.Cleanup(func() { Version, Commit, Date = saved[0], saved[1], saved[2] })

	Version, Commit, Date = "0.1.0", "abc1234", "2026-12-15T10:00:00Z"
	if got, want := String(), "stalewatch 0.1.0 (commit abc1234, built 2026-12-15T10:00:00Z)"; got != want {
		t.Fatalf("String() = %q, want %q", got, want)
	}
}
