// Package probe checks that fseventsd actually delivers file events, which is the
// most direct signal that it is healthy.
//
// Two probes run in the daemon on the same cycle (default every 5 minutes):
//   - fresh:  open a brand-new FSEvents stream on a private directory, write a
//     uniquely named file, wait (default up to 10 s) for its event, close the
//     stream. Answers "can a new client get events right now?".
//   - canary: one stream opened when the daemon starts and kept open. Each cycle
//     also checks whether it saw the same probe file. Across an fseventsd restart
//     this shows directly whether streams that predate the restart keep working or
//     go deaf, which is the claim behind "possibly stale".
//
// Layout: fsevents_darwin.go holds the cgo stream (the only code that touches
// FSEvents). This file holds the cycle, which talks to streams only through the
// Watcher interface, and the pure decision functions; tests drive both with fake
// watchers so they never need real FSEvents.
package probe

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Probe kinds stored in the probes table.
const (
	KindFresh  = "fresh"
	KindCanary = "canary"
)

// Watcher is what a probe needs from an event stream. Expect registers interest in
// a basename before the file is written; SeenAt reports the first event for it.
type Watcher interface {
	Expect(name string)
	SeenAt(name string) (time.Time, bool)
	Forget(name string)
	Close()
}

// OpenFunc opens a Watcher on a directory. Real runs use OpenStream.
type OpenFunc func(dir string) (Watcher, error)

// Result is the outcome of one probe. LatencyMs is -1 when no event arrived.
type Result struct {
	Kind      string
	OK        bool
	LatencyMs int64
	Detail    string
}

// Cycle is one probe cycle. Canary is nil when no canary stream was open.
type Cycle struct {
	At     time.Time
	Fresh  Result
	Canary *Result
}

// RunCycle performs one probe cycle in dir: opens a fresh watcher, writes a unique
// file, waits up to timeout for both the fresh watcher and the canary (if any) to
// see it, then closes the fresh watcher and removes the file. pollEvery is how
// often the two watchers are checked while waiting (10 ms in real runs).
func RunCycle(dir string, open OpenFunc, canary Watcher, timeout, pollEvery time.Duration) Cycle {
	start := time.Now()
	c := Cycle{At: start, Fresh: Result{Kind: KindFresh, LatencyMs: -1}}
	if canary != nil {
		c.Canary = &Result{Kind: KindCanary, LatencyMs: -1}
	}
	fail := func(detail string) Cycle {
		c.Fresh.Detail = detail
		if c.Canary != nil {
			c.Canary.Detail = "not checked: " + detail
		}
		return c
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fail(fmt.Sprintf("create probe dir: %v", err))
	}
	fresh, err := open(dir)
	if err != nil {
		return fail(fmt.Sprintf("open fresh stream: %v", err))
	}
	defer fresh.Close()

	name := fmt.Sprintf("probe-%d-%d", os.Getpid(), start.UnixNano())
	path := filepath.Join(dir, name)
	fresh.Expect(name)
	if canary != nil {
		canary.Expect(name)
		defer canary.Forget(name)
	}
	written := time.Now()
	if err := os.WriteFile(path, []byte(name+"\n"), 0o644); err != nil {
		return fail(fmt.Sprintf("write probe file: %v", err))
	}
	defer func() { _ = os.Remove(path) }()

	deadline := written.Add(timeout)
	for {
		freshAt, freshSeen := fresh.SeenAt(name)
		canaryDone := canary == nil
		var canaryAt time.Time
		if canary != nil {
			canaryAt, canaryDone = canary.SeenAt(name)
		}
		if freshSeen && canaryDone {
			c.Fresh = Result{Kind: KindFresh, OK: true, LatencyMs: latencyMs(written, freshAt)}
			if canary != nil {
				c.Canary = &Result{Kind: KindCanary, OK: true, LatencyMs: latencyMs(written, canaryAt)}
			}
			return c
		}
		if time.Now().After(deadline) {
			c.Fresh = resultAfterTimeout(KindFresh, written, freshAt, freshSeen, timeout)
			if canary != nil {
				r := resultAfterTimeout(KindCanary, written, canaryAt, canaryDone, timeout)
				c.Canary = &r
			}
			return c
		}
		time.Sleep(pollEvery)
	}
}

func resultAfterTimeout(kind string, written, seenAt time.Time, seen bool, timeout time.Duration) Result {
	if seen {
		return Result{Kind: kind, OK: true, LatencyMs: latencyMs(written, seenAt)}
	}
	return Result{Kind: kind, LatencyMs: -1, Detail: fmt.Sprintf("no event within %s", timeout)}
}

// latencyMs is clamped at 0: an event can be stamped a hair before the write call
// returns.
func latencyMs(written, seen time.Time) int64 {
	ms := seen.Sub(written).Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

// CanaryDeaf reports the condition that makes the daemon re-open the canary: the
// fresh stream got the event (fseventsd delivers to new clients) but the canary,
// opened earlier, did not. When both fail fseventsd itself is sick and re-opening
// the canary would only hide that.
func CanaryDeaf(c Cycle) bool {
	return c.Fresh.OK && c.Canary != nil && !c.Canary.OK
}

// ConsecutiveFailures counts fresh-probe failures from the newest result back to
// the most recent success. okNewestFirst lists results newest first.
func ConsecutiveFailures(okNewestFirst []bool) int {
	n := 0
	for _, ok := range okNewestFirst {
		if ok {
			break
		}
		n++
	}
	return n
}

// Canary observations across the restart that created the current fseventsd
// instance. "Current" matters: status shows this next to the current canary, so
// the observation always names which canary and which restart it refers to.
const (
	CanaryNoRestart = "no_restart"     // no canary was open when the current fseventsd instance started
	CanaryKept      = "kept_receiving" // a pre-restart canary saw a probe after the restart
	CanaryDeafened  = "stopped"        // a pre-restart canary missed a probe after the restart
	CanaryPending   = "pending"        // a pre-restart canary exists but has not been probed since
)

// CanaryStreamInfo is the subset of a canary_streams row the observation needs.
type CanaryStreamInfo struct {
	ID                 int64
	OpenedAt           int64
	FseventsdStartedAt int64 // start time of the fseventsd instance the canary was opened under
	ClosedAt           int64 // 0 while open (or when its daemon died without closing it)
}

// CanaryProbeInfo is the subset of a canary probe row the observation needs.
type CanaryProbeInfo struct {
	CanaryID int64
	ProbedAt int64
	OK       bool
}

// CanaryObservation is what one canary showed across one restart. Code is one
// of the Canary* constants. For CanaryNoRestart the other fields are zero;
// otherwise CanaryID/OpenedAt/ClosedAt describe the pre-restart canary and
// FirstProbeAt is its first probe at or after the restart (0 when pending).
type CanaryObservation struct {
	Code         string `json:"code"`
	CanaryID     int64  `json:"canary_id"`
	OpenedAt     int64  `json:"canary_opened_at_unix"`
	ClosedAt     int64  `json:"canary_closed_at_unix"`
	FirstProbeAt int64  `json:"first_probe_after_restart_unix"`
}

// CanaryAcrossRestart decides what the canary observed across the restart that
// created the current fseventsd instance (started at instStart). It looks at the
// newest canary opened under an earlier instance and still open at instStart, and
// that canary's first probe at or after instStart. Probes are in any order.
func CanaryAcrossRestart(canaries []CanaryStreamInfo, probes []CanaryProbeInfo, instStart int64) CanaryObservation {
	var pre *CanaryStreamInfo
	for i := range canaries {
		openAtRestart := canaries[i].ClosedAt == 0 || canaries[i].ClosedAt >= instStart
		if canaries[i].FseventsdStartedAt < instStart && openAtRestart && (pre == nil || canaries[i].ID > pre.ID) {
			pre = &canaries[i]
		}
	}
	if pre == nil {
		return CanaryObservation{Code: CanaryNoRestart}
	}
	obs := CanaryObservation{CanaryID: pre.ID, OpenedAt: pre.OpenedAt, ClosedAt: pre.ClosedAt}
	var first *CanaryProbeInfo
	for i := range probes {
		p := probes[i]
		if p.CanaryID != pre.ID || p.ProbedAt < instStart {
			continue
		}
		if first == nil || p.ProbedAt < first.ProbedAt {
			first = &probes[i]
		}
	}
	switch {
	case first == nil:
		obs.Code = CanaryPending
	case first.OK:
		obs.Code, obs.FirstProbeAt = CanaryKept, first.ProbedAt
	default:
		obs.Code, obs.FirstProbeAt = CanaryDeafened, first.ProbedAt
	}
	return obs
}
