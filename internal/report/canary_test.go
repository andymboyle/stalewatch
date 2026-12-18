package report

import (
	"strings"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/probe"
	"github.com/andymboyle/stalewatch/internal/store"
)

// TestCanaryAcrossText: the cross-restart sentence always names the restart
// time and, when a canary spanned it, that canary's own id and open time, so it
// cannot be mistaken for a description of the current canary.
func TestCanaryAcrossText(t *testing.T) {
	restartAt := time.Unix(10_000, 0)
	prev := 80936
	observed := StatusRestart{At: restartAt.Format(time.RFC3339), PreviousPID: &prev, ObservedByStalewatch: true, Source: "external"}
	unobserved := StatusRestart{At: restartAt.Format(time.RFC3339), Source: "before_stalewatch"}
	restartText := "fseventsd restart at " + format.LocalTime(10_000) + " (pid 80936 -> 65672)"
	opened := format.LocalTime(9_000)
	cases := []struct {
		name    string
		obs     probe.CanaryObservation
		restart StatusRestart
		want    string
	}{
		{"never saw a restart", probe.CanaryObservation{Code: probe.CanaryNoRestart}, unobserved,
			"no fseventsd restart observed yet; the current instance predates stalewatch's records"},
		{"restart with no canary open", probe.CanaryObservation{Code: probe.CanaryNoRestart}, observed,
			restartText + ": no canary stream was open across it"},
		{"kept", probe.CanaryObservation{Code: probe.CanaryKept, CanaryID: 6, OpenedAt: 9_000, FirstProbeAt: 10_030}, observed,
			restartText + ": stream #6 (opened " + opened + ") kept receiving events (first probe after it at " + format.LocalTime(10_030) + ")"},
		{"stopped", probe.CanaryObservation{Code: probe.CanaryDeafened, CanaryID: 6, OpenedAt: 9_000, FirstProbeAt: 10_030}, observed,
			restartText + ": stream #6 (opened " + opened + ") stopped receiving events (first probe after it at " + format.LocalTime(10_030) + ")"},
		{"pending, still open", probe.CanaryObservation{Code: probe.CanaryPending, CanaryID: 6, OpenedAt: 9_000}, observed,
			restartText + ": stream #6 (opened " + opened + ") not probed since the restart yet"},
		{"closed before any probe", probe.CanaryObservation{Code: probe.CanaryPending, CanaryID: 6, OpenedAt: 9_000, ClosedAt: 10_010}, observed,
			restartText + ": stream #6 (opened " + opened + ") was closed at " + format.LocalTime(10_010) + " before any probe after the restart; no observation"},
	}
	for _, c := range cases {
		if got := canaryAcrossText(c.obs, c.restart, 65672); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}

// TestRenderCanaryLines: right after a daemon restart the newest canary row is
// closed; status must say no canary is open now (not "stream #N closed" next to
// a verdict about a different stream), and print the observation on its own line.
func TestRenderCanaryLines(t *testing.T) {
	cases := []struct {
		name   string
		stream *store.CanaryStream
		want   string
	}{
		{"none yet", nil, "canary      now: none opened yet (the daemon opens one at its first probe cycle)\n"},
		{"closed by daemon restart", &store.CanaryStream{ID: 7, OpenedAt: 9_000, ClosedAt: 11_000, FseventsdPID: 65672, Reason: "daemon_start"},
			"canary      now: none open (stream #7 closed " + format.LocalTime(11_000) + "); the daemon opens a new one at its next probe cycle\n"},
		{"open", &store.CanaryStream{ID: 8, OpenedAt: 11_030, FseventsdPID: 65672, Reason: "daemon_start"},
			"canary      now: stream #8 open since " + format.LocalTime(11_030) + " under fseventsd pid 65672 (daemon_start)\n"},
	}
	for _, c := range cases {
		s := Status{Probes: StatusProbes{CanaryStream: c.stream, CanaryAcrossRestartText: "OBSERVATION"}}
		var buf strings.Builder
		renderNewSections(&buf, s, false)
		out := buf.String()
		if !strings.Contains(out, c.want) {
			t.Errorf("%s: missing %q in:\n%s", c.name, c.want, out)
		}
		if !strings.Contains(out, c.want+"            across: OBSERVATION\n") {
			t.Errorf("%s: observation not on its own line after the canary line:\n%s", c.name, out)
		}
	}
}
