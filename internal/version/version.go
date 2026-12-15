// Package version holds the build identity printed by `stalewatch version` and
// `stalewatch doctor`.
//
// The three values are set at build time by the Makefile and the release config
// with -ldflags "-X github.com/andymboyle/stalewatch/internal/version.Version=..."
// (likewise Commit and Date). A plain `go build` leaves the defaults below, which
// say so honestly instead of guessing. They are package variables only because
// -X can set nothing else; nothing writes them at run time.
package version

import "fmt"

var (
	// Version is the release tag without a leading "v", e.g. "0.1.0".
	Version = "dev"
	// Commit is the short git commit the binary was built from.
	Commit = "unknown"
	// Date is the build time in RFC 3339 UTC.
	Date = "unknown"
)

// String is the one-line form: "stalewatch 0.1.0 (commit abc1234, built 2026-12-15T10:00:00Z)".
func String() string {
	return fmt.Sprintf("stalewatch %s (commit %s, built %s)", Version, Commit, Date)
}
