package probe

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fakeWatcher "sees" an expected file when its next SeenAt call finds the file on
// disk, unless deaf. It stands in for an FSEvents stream.
type fakeWatcher struct {
	dir      string
	deaf     bool
	mu       sync.Mutex
	expected map[string]bool
	closed   bool
}

func newFake(dir string, deaf bool) *fakeWatcher {
	return &fakeWatcher{dir: dir, deaf: deaf, expected: map[string]bool{}}
}

func (f *fakeWatcher) Expect(name string) { f.mu.Lock(); f.expected[name] = true; f.mu.Unlock() }
func (f *fakeWatcher) Forget(name string) { f.mu.Lock(); delete(f.expected, name); f.mu.Unlock() }
func (f *fakeWatcher) Close()             { f.closed = true }
func (f *fakeWatcher) SeenAt(name string) (time.Time, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.deaf || !f.expected[name] {
		return time.Time{}, false
	}
	if _, err := os.Stat(filepath.Join(f.dir, name)); err != nil {
		return time.Time{}, false
	}
	return time.Now(), true
}

func TestRunCycleBothHealthy(t *testing.T) {
	dir := t.TempDir()
	var fresh *fakeWatcher
	open := func(d string) (Watcher, error) { fresh = newFake(d, false); return fresh, nil }
	canary := newFake(dir, false)
	c := RunCycle(dir, open, canary, time.Second, time.Millisecond)
	if !c.Fresh.OK || c.Fresh.LatencyMs < 0 || c.Canary == nil || !c.Canary.OK {
		t.Fatalf("cycle = %+v canary %+v", c.Fresh, c.Canary)
	}
	if !fresh.closed {
		t.Error("fresh watcher not closed")
	}
	if len(canary.expected) != 0 {
		t.Error("canary still expects the probe file")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("probe file left behind: %v", entries)
	}
	if CanaryDeaf(c) {
		t.Error("healthy cycle judged canary-deaf")
	}
}

func TestRunCycleDeafCanary(t *testing.T) {
	dir := t.TempDir()
	open := func(d string) (Watcher, error) { return newFake(d, false), nil }
	c := RunCycle(dir, open, newFake(dir, true), 30*time.Millisecond, time.Millisecond)
	if !c.Fresh.OK || c.Canary.OK || c.Canary.LatencyMs != -1 {
		t.Fatalf("fresh %+v canary %+v", c.Fresh, c.Canary)
	}
	if !CanaryDeaf(c) {
		t.Error("deaf canary not detected")
	}
}

func TestRunCycleBothDeafIsNotCanaryDeaf(t *testing.T) {
	dir := t.TempDir()
	open := func(d string) (Watcher, error) { return newFake(d, true), nil }
	c := RunCycle(dir, open, newFake(dir, true), 20*time.Millisecond, time.Millisecond)
	if c.Fresh.OK || c.Fresh.Detail == "" {
		t.Fatalf("fresh %+v", c.Fresh)
	}
	if CanaryDeaf(c) {
		t.Error("fseventsd-wide failure must not count as a deaf canary")
	}
}

func TestRunCycleWithoutCanary(t *testing.T) {
	dir := t.TempDir()
	open := func(d string) (Watcher, error) { return newFake(d, false), nil }
	c := RunCycle(dir, open, nil, time.Second, time.Millisecond)
	if !c.Fresh.OK || c.Canary != nil || CanaryDeaf(c) {
		t.Fatalf("cycle %+v", c)
	}
}

func TestConsecutiveFailures(t *testing.T) {
	cases := []struct {
		in   []bool
		want int
	}{
		{nil, 0},
		{[]bool{true, false, false}, 0},
		{[]bool{false, true, false}, 1},
		{[]bool{false, false, false}, 3},
		{[]bool{false, false, true, false}, 2},
	}
	for _, c := range cases {
		if got := ConsecutiveFailures(c.in); got != c.want {
			t.Errorf("ConsecutiveFailures(%v) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestCanaryAcrossRestart(t *testing.T) {
	const restart = 1000
	pre := CanaryStreamInfo{ID: 1, FseventsdStartedAt: 100}
	post := CanaryStreamInfo{ID: 2, FseventsdStartedAt: restart}
	cases := []struct {
		name     string
		canaries []CanaryStreamInfo
		probes   []CanaryProbeInfo
		want     string
	}{
		{"no canaries", nil, nil, CanaryNoRestart},
		{"only canary opened under current instance", []CanaryStreamInfo{post}, []CanaryProbeInfo{{2, 1100, true}}, CanaryNoRestart},
		{"pre-restart canary not yet probed", []CanaryStreamInfo{pre}, []CanaryProbeInfo{{1, 900, true}}, CanaryPending},
		{"kept receiving", []CanaryStreamInfo{pre}, []CanaryProbeInfo{{1, 900, true}, {1, 1100, true}}, CanaryKept},
		{"went deaf then reopened", []CanaryStreamInfo{pre, post}, []CanaryProbeInfo{{2, 1400, true}, {1, 1100, false}, {1, 900, true}}, CanaryDeafened},
		{"first post-restart probe decides", []CanaryStreamInfo{pre}, []CanaryProbeInfo{{1, 1300, true}, {1, 1100, false}}, CanaryDeafened},
		{"canary closed before restart is ignored", []CanaryStreamInfo{{ID: 1, FseventsdStartedAt: 100, ClosedAt: 500}}, nil, CanaryNoRestart},
	}
	for _, c := range cases {
		if got := CanaryAcrossRestart(c.canaries, c.probes, restart).Code; got != c.want {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
}

// TestRealFSEvents runs one cycle against the real fseventsd. It is skipped unless
// STALEWATCH_REAL_FSEVENTS=1 so the default suite stays deterministic.
func TestRealFSEvents(t *testing.T) {
	if os.Getenv("STALEWATCH_REAL_FSEVENTS") != "1" {
		t.Skip("set STALEWATCH_REAL_FSEVENTS=1 to probe the real fseventsd")
	}
	dir := t.TempDir()
	canary, err := OpenStream(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer canary.Close()
	for i := 0; i < 3; i++ {
		c := RunCycle(dir, OpenStream, canary, 10*time.Second, 10*time.Millisecond)
		t.Logf("cycle %d: fresh ok=%v %dms; canary ok=%v %dms", i, c.Fresh.OK, c.Fresh.LatencyMs, c.Canary.OK, c.Canary.LatencyMs)
		if !c.Fresh.OK || !c.Canary.OK {
			t.Fatalf("real probe failed: %+v %+v", c.Fresh, c.Canary)
		}
	}
}
