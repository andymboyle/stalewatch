package supervise

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/fseventsd"
)

// harness drives Run with a fake fseventsd lookup, a fake clock and manual
// ticks, around a real child process. tick() returns only once Run has fully
// handled the tick (Options.afterTick), so the fake fseventsd and clock never
// change while Run is reading them.
type harness struct {
	t       *testing.T
	mu      sync.Mutex
	inst    fseventsd.Instance
	now     time.Time
	ticks   chan time.Time
	handled chan struct{}
	signals chan os.Signal
	log     *syncBuffer
	result  chan runResult
}

type runResult struct {
	code int
	err  error
}

// syncBuffer is a bytes.Buffer safe to write from Run's goroutine and read
// from the test.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func instance(pid int) fseventsd.Instance {
	return fseventsd.Instance{PID: pid, StartedAt: time.Unix(int64(1_000_000+pid), 0)}
}

// start runs Run on a goroutine with argv as the child.
func start(t *testing.T, argv []string, grace time.Duration) *harness {
	h := &harness{t: t, inst: instance(100), now: time.Unix(5000, 0), ticks: make(chan time.Time), handled: make(chan struct{}),
		signals: make(chan os.Signal, 4), log: &syncBuffer{}, result: make(chan runResult, 1)}
	opts := Options{
		Argv:   argv,
		Settle: 2 * time.Second,
		Grace:  grace,
		Lookup: func() (fseventsd.Instance, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.inst, nil
		},
		Now: func() time.Time {
			h.mu.Lock()
			defer h.mu.Unlock()
			return h.now
		},
		Ticks:     h.ticks,
		Signals:   h.signals,
		Log:       h.log,
		afterTick: func() { h.handled <- struct{}{} },
	}
	go func() {
		code, err := Run(opts)
		h.result <- runResult{code, err}
	}()
	return h
}

// tick sets the fake fseventsd and clock (seconds after the start), then ticks.
func (h *harness) tick(pid int, at int) {
	h.mu.Lock()
	h.inst = instance(pid)
	h.now = time.Unix(5000+int64(at), 0)
	h.mu.Unlock()
	select {
	case h.ticks <- h.now:
	case <-time.After(10 * time.Second):
		h.t.Fatal("Run did not take a tick within 10 s")
	}
	select {
	case <-h.handled:
	case <-time.After(10 * time.Second):
		h.t.Fatal("Run did not finish a tick within 10 s")
	}
}

func (h *harness) wait() runResult {
	select {
	case r := <-h.result:
		return r
	case <-time.After(10 * time.Second):
		h.t.Fatal("Run did not return within 10 s")
		return runResult{}
	}
}

// lines returns the non-empty lines of path ("" lines when it does not exist yet).
func lines(path string) []string {
	data, _ := os.ReadFile(path)
	var out []string
	for _, l := range strings.Split(string(data), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// waitLines waits until path has n lines and returns them.
func waitLines(t *testing.T, path string, n int) []string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := lines(path); len(got) >= n {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s: want %d lines, have %v", path, n, lines(path))
	return nil
}

// waitDead waits until pid no longer exists.
func waitDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if syscall.Kill(pid, 0) != nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("pid %d still alive", pid)
}

// TestRestartsOncePerFseventsdChange: no restart without a change, none before
// the settle delay, two changes inside the settle window coalesce to one
// restart, a later change restarts again, and SIGTERM ends it all with the
// child's exit code (128+15).
func TestRestartsOncePerFseventsdChange(t *testing.T) {
	starts := filepath.Join(t.TempDir(), "starts")
	h := start(t, []string{"/bin/sh", "-c", `echo $$ >> "$0"; exec sleep 60`, starts}, 2*time.Second)
	waitLines(t, starts, 1)

	h.tick(100, 0)  // baseline instance
	h.tick(100, 5)  // unchanged
	h.tick(200, 10) // change 1: settle starts
	h.tick(200, 11) // 1 s into the settle delay: no restart
	h.tick(300, 11) // change 2 inside the window: coalesced, settle restarts at 11
	h.tick(300, 12) // 1 s after the last change: no restart yet
	if got := lines(starts); len(got) != 1 {
		t.Fatalf("restarted before the settle delay: %v", got)
	}
	h.tick(300, 13) // 2 s after the last change: one restart
	got := waitLines(t, starts, 2)
	h.tick(300, 30)
	h.tick(300, 60)
	time.Sleep(200 * time.Millisecond)
	if got := lines(starts); len(got) != 2 {
		t.Fatalf("starts = %v, want exactly 2 after two coalesced changes", got)
	}
	first, _ := strconv.Atoi(got[0])
	waitDead(t, first)

	h.tick(400, 70) // a later, separate change
	h.tick(400, 72) // settled: second restart
	got = waitLines(t, starts, 3)
	time.Sleep(200 * time.Millisecond)
	if n := len(lines(starts)); n != 3 {
		t.Fatalf("starts = %d, want 3", n)
	}

	h.signals <- syscall.SIGTERM
	r := h.wait()
	if r.err != nil || r.code != 128+int(syscall.SIGTERM) {
		t.Fatalf("Run = %d, %v; want 143", r.code, r.err)
	}
	last, _ := strconv.Atoi(got[2])
	waitDead(t, last)

	log := h.log.String()
	if n := strings.Count(log, "stalewatch: fseventsd restarted"); n != 2 {
		t.Errorf("want 2 restart lines, got %d:\n%s", n, log)
	}
	if !strings.Contains(log, "pid 100 -> 300, 2 restarts coalesced") || !strings.Contains(log, "pid 300 -> 400)") {
		t.Errorf("restart lines:\n%s", log)
	}
}

// TestExitCodePropagated: a child that exits by itself is not respawned and
// its exit code is the wrapper's.
func TestExitCodePropagated(t *testing.T) {
	h := start(t, []string{"/bin/sh", "-c", "exit 7"}, time.Second)
	if r := h.wait(); r.err != nil || r.code != 7 {
		t.Fatalf("Run = %d, %v; want 7", r.code, r.err)
	}
}

// TestSignalForwarded: a signal to the wrapper reaches the child, which
// handles it and chooses its own exit code.
func TestSignalForwarded(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	h := start(t, []string{"/bin/sh", "-c", `trap 'exit 42' HUP; echo up > "$0"; while :; do sleep 0.05; done`, ready}, time.Second)
	waitLines(t, ready, 1)
	h.signals <- syscall.SIGHUP
	if r := h.wait(); r.err != nil || r.code != 42 {
		t.Fatalf("Run = %d, %v; want 42 from the child's HUP trap", r.code, r.err)
	}
}

// TestWholeGroupDies: a grandchild that ignores SIGTERM still dies, by SIGKILL
// after the grace period, both on an fseventsd restart and when the wrapper
// exits.
func TestWholeGroupDies(t *testing.T) {
	gc := filepath.Join(t.TempDir(), "grandchildren")
	script := `(trap '' TERM; exec sleep 300) & echo $! >> "$0"; sleep 300`
	h := start(t, []string{"/bin/sh", "-c", script, gc}, 300*time.Millisecond)
	first := waitLines(t, gc, 1)

	h.tick(100, 0)
	h.tick(200, 10)
	h.tick(200, 12) // restart
	second := waitLines(t, gc, 2)
	pid, _ := strconv.Atoi(first[0])
	waitDead(t, pid)

	h.signals <- syscall.SIGTERM
	if r := h.wait(); r.err != nil || r.code != 128+int(syscall.SIGTERM) {
		t.Fatalf("Run = %d, %v", r.code, r.err)
	}
	pid, _ = strconv.Atoi(second[1])
	waitDead(t, pid)
}

// TestCommandNotFound: a command that cannot start is an error with exit 127.
func TestCommandNotFound(t *testing.T) {
	h := start(t, []string{"stalewatch-no-such-command"}, time.Second)
	if r := h.wait(); r.err == nil || r.code != 127 {
		t.Fatalf("Run = %d, %v; want 127 and an error", r.code, r.err)
	}
}
