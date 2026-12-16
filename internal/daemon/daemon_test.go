package daemon

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
	"github.com/andymboyle/stalewatch/internal/probe"
	"github.com/andymboyle/stalewatch/internal/store"
)

func TestRaiseAlertNotifiesOncePerInstance(t *testing.T) {
	st, err := store.OpenWriter(filepath.Join(t.TempDir(), "stalewatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	var sent []string
	notify := func(title, body string) error { sent = append(sent, title); return nil }
	now := time.Unix(1000, 0)
	raiseAlert(st, logger, notify, 1, AlertMemory, now, "a", "b")
	raiseAlert(st, logger, notify, 1, AlertMemory, now, "a", "b")
	raiseAlert(st, logger, notify, 1, AlertRestart, now, "r", "b")
	raiseAlert(st, logger, notify, 2, AlertMemory, now, "a2", "b")
	if len(sent) != 3 || sent[0] != "a" || sent[1] != "r" || sent[2] != "a2" {
		t.Errorf("sent = %v", sent)
	}
}

// switchWatcher is a fake FSEvents stream: it sees an expected file once the file
// exists on disk, unless deaf is set.
type switchWatcher struct {
	dir      string
	deaf     *bool
	expected map[string]bool
	closed   bool
}

func (w *switchWatcher) Expect(name string) { w.expected[name] = true }
func (w *switchWatcher) Forget(name string) { delete(w.expected, name) }
func (w *switchWatcher) Close()             { w.closed = true }
func (w *switchWatcher) SeenAt(name string) (time.Time, bool) {
	if *w.deaf || !w.expected[name] {
		return time.Time{}, false
	}
	if _, err := os.Stat(filepath.Join(w.dir, name)); err != nil {
		return time.Time{}, false
	}
	return time.Now(), true
}

// TestProbeCycleReopensDeafCanary runs the daemon's probe step with fake streams:
// a healthy cycle, then the canary goes deaf while new streams still work, which
// must be recorded and must re-open the canary under the current instance.
func TestProbeCycleReopensDeafCanary(t *testing.T) {
	dir := t.TempDir()
	st, err := store.OpenWriter(filepath.Join(dir, "stalewatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	cfg := config.Default()
	cfg.ProbeTimeoutSeconds = 1
	paths := config.Paths{ProbeDir: filepath.Join(dir, "probe")}

	canaryDeaf := false
	never := false
	var opened []*switchWatcher
	state := &pollState{openStream: func(d string) (probe.Watcher, error) {
		deaf := &never
		if len(opened) == 0 {
			deaf = &canaryDeaf // the first stream opened is the canary
		}
		w := &switchWatcher{dir: d, deaf: deaf, expected: map[string]bool{}}
		opened = append(opened, w)
		return w, nil
	}}
	inst := store.Instance{ID: 1, PID: 4242, StartedAt: 1000}

	if n := runProbes(st, cfg, paths, logger, state, inst, false, time.Unix(2000, 0)); n != 0 {
		t.Fatalf("failures after healthy cycle = %d", n)
	}
	firstCanary := state.canaryID
	canaryDeaf = true
	runProbes(st, cfg, paths, logger, state, inst, true, time.Unix(2030, 0)) // restart forces a probe
	if state.canaryID == firstCanary || state.canary == nil {
		t.Fatalf("canary not re-opened: id %d", state.canaryID)
	}
	streams, _ := st.CanaryStreams()
	if len(streams) != 2 || streams[0].ClosedAt == 0 || streams[1].Reason != CanaryReasonDeaf || streams[1].FseventsdPID != 4242 {
		t.Fatalf("canary streams = %+v", streams)
	}
	canaryRows, _ := st.RecentProbes(probe.KindCanary, 10)
	if len(canaryRows) != 2 || canaryRows[0].OK || canaryRows[0].CanaryID != firstCanary || !canaryRows[1].OK {
		t.Fatalf("canary rows = %+v", canaryRows)
	}
	// Not due again 30 s later: no new rows.
	runProbes(st, cfg, paths, logger, state, inst, false, time.Unix(2060, 0))
	if rows, _ := st.RecentProbes(probe.KindFresh, 10); len(rows) != 2 {
		t.Errorf("probe ran before its interval: %d fresh rows", len(rows))
	}
}

// TestConfigFallbackAndCheck: an invalid config.json leaves the daemon on its
// last valid config, records config_error and notifies once per distinct error;
// fixing the file clears it.
func TestConfigFallbackAndCheck(t *testing.T) {
	dir := t.TempDir()
	paths := config.Paths{ConfigPath: filepath.Join(dir, "config.json")}
	st, err := store.OpenWriter(filepath.Join(dir, "stalewatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	var sent []string
	notify := func(title, body string) error { sent = append(sent, body); return nil }
	write := func(s string) {
		if err := os.WriteFile(paths.ConfigPath, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// First start with a valid custom file: it is used and stored as the fallback.
	write(`{"poll_interval_seconds": 45, "memory_sample_interval_seconds": 90}`)
	cfg, err := resolveConfig(st, paths, logger)
	if err != nil || cfg.PollIntervalSeconds != 45 {
		t.Fatalf("valid start: poll=%d err=%v", cfg.PollIntervalSeconds, err)
	}

	// The file breaks; a restart runs on the stored config, not the defaults.
	write(`{"poll_interval_seconds": 1}`)
	cfg, err = resolveConfig(st, paths, logger)
	if err != nil || cfg.PollIntervalSeconds != 45 {
		t.Fatalf("invalid start: poll=%d err=%v", cfg.PollIntervalSeconds, err)
	}

	now := time.Unix(1000, 0)
	checkConfig(st, paths, logger, notify, now)
	checkConfig(st, paths, logger, notify, now)
	if got, _ := st.GetMeta(store.MetaConfigError); got == "" || len(sent) != 1 {
		t.Fatalf("after invalid: config_error=%q sent=%v", got, sent)
	}
	write(`{"bogus_key": true}`)
	checkConfig(st, paths, logger, notify, now)
	if len(sent) != 2 {
		t.Fatalf("a different error should notify again: sent=%v", sent)
	}
	write(`{}`)
	checkConfig(st, paths, logger, notify, now)
	if got, _ := st.GetMeta(store.MetaConfigError); got != "" || len(sent) != 2 {
		t.Fatalf("after fix: config_error=%q sent=%v", got, sent)
	}
}

// TestProbeCycleReplacesCanaryFromEarlierInstance: a canary opened under an
// earlier fseventsd instance is probed once under the new instance (that row is
// the cross-restart observation and keeps the old canary id) and then replaced
// by a canary opened under the new instance, even though it still heard the
// event. Later cycles keep the new canary.
func TestProbeCycleReplacesCanaryFromEarlierInstance(t *testing.T) {
	dir := t.TempDir()
	st, err := store.OpenWriter(filepath.Join(dir, "stalewatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	cfg := config.Default()
	cfg.ProbeTimeoutSeconds = 1
	paths := config.Paths{ProbeDir: filepath.Join(dir, "probe")}
	never := false
	state := &pollState{openStream: func(d string) (probe.Watcher, error) {
		return &switchWatcher{dir: d, deaf: &never, expected: map[string]bool{}}, nil
	}}
	before := store.Instance{ID: 1, PID: 80936, StartedAt: 1000}
	after := store.Instance{ID: 2, PID: 65672, StartedAt: 2040}

	runProbes(st, cfg, paths, logger, state, before, false, time.Unix(2000, 0))
	first := state.canaryID
	runProbes(st, cfg, paths, logger, state, after, true, time.Unix(2060, 0))
	second := state.canaryID
	if second == first || state.canaryInstStartedAt != after.StartedAt {
		t.Fatalf("canary not replaced after restart: id %d -> %d, inst %d", first, second, state.canaryInstStartedAt)
	}
	streams, _ := st.CanaryStreams()
	if len(streams) != 2 || streams[0].ClosedAt == 0 || streams[1].Reason != CanaryReasonRestart || streams[1].FseventsdPID != after.PID {
		t.Fatalf("canary streams = %+v", streams)
	}
	rows, _ := st.RecentProbes(probe.KindCanary, 10)
	if len(rows) != 2 || rows[0].CanaryID != first || !rows[0].OK || rows[0].FseventsdPID != after.PID {
		t.Fatalf("the post-restart probe must be the old canary's: %+v", rows)
	}
	runProbes(st, cfg, paths, logger, state, after, false, time.Unix(2060+int64(cfg.ProbeIntervalSeconds), 0))
	if state.canaryID != second {
		t.Fatalf("canary replaced again without a restart: %d -> %d", second, state.canaryID)
	}
}

// TestPollLoopStampsPollsWithClockNotTickTime reproduces the "seen before it
// started" history bug: a tick buffered while a slow poll ran carries an old
// time, and a new fseventsd that started during that poll was recorded with
// first_seen = that old time, before its started_at. pollLoop must stamp each
// poll with the clock when the poll starts.
func TestPollLoopStampsPollsWithClockNotTickTime(t *testing.T) {
	staleTick := time.Date(2026, 12, 15, 17, 46, 12, 0, time.Local)
	pollStart := time.Date(2026, 12, 15, 17, 51, 7, 0, time.Local)
	fseventsdStarted := time.Date(2026, 12, 15, 17, 49, 47, 0, time.Local)

	ticks := make(chan time.Time, 1)
	stop := make(chan os.Signal, 1)
	ticks <- staleTick

	st, err := store.OpenWriter(filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var stamped []time.Time
	sig := pollLoop(ticks, stop, nil, func() time.Time { return pollStart }, func(now time.Time) {
		stamped = append(stamped, now)
		// What pollOnce does with its stamp: record the live instance.
		if _, _, err := st.RecordInstance(65672, fseventsdStarted.Unix(), now.Unix()); err != nil {
			t.Fatal(err)
		}
		stop <- os.Interrupt
	}, func(logResult) {})
	if sig != os.Interrupt {
		t.Fatalf("returned %v", sig)
	}
	if len(stamped) != 1 || !stamped[0].Equal(pollStart) {
		t.Fatalf("poll stamped with %v, want the clock time %v", stamped, pollStart)
	}
	inst, err := st.LatestInstance()
	if err != nil || inst == nil {
		t.Fatalf("latest instance: %v, %v", inst, err)
	}
	if inst.FirstSeen < inst.StartedAt {
		t.Fatalf("first_seen %d is before started_at %d", inst.FirstSeen, inst.StartedAt)
	}
}

// TestRestartDuringSlowLogQueryIsRecorded reproduces the missed 17:47 restart:
// a `log show` query took 324 s and an fseventsd instance started and died
// while it ran. With the query on its own goroutine, polls keep running, so
// that instance (and the one after it) is recorded at the poll that saw it,
// and the query's records are stored by the poll loop once it finishes.
func TestRestartDuringSlowLogQueryIsRecorded(t *testing.T) {
	dir := t.TempDir()
	st, err := store.OpenWriter(filepath.Join(dir, "s.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	cfg := config.Default()
	at := func(h, m, s int) time.Time { return time.Date(2026, 12, 15, h, m, s, 0, time.Local) }

	// The live fseventsd the fake lookup returns; the test changes it between ticks.
	instA := fseventsd.Instance{PID: 100, StartedAt: at(9, 0, 0)}
	instB := fseventsd.Instance{PID: 200, StartedAt: at(17, 47, 10)}
	instC := fseventsd.Instance{PID: 312, StartedAt: at(17, 48, 0)} // pid of the fixture's state records
	live := instA

	queryStarted := make(chan struct{})
	release := make(chan struct{})
	queries := 0
	fixture, err := os.ReadFile("../fseventsd/testdata/state_log.txt")
	if err != nil {
		t.Fatal(err)
	}
	parsed := fseventsd.ParseStateLog(string(fixture))
	var wantMax int64 = -1
	for _, g := range parsed.Globals {
		if g.DaemonPID == instC.PID && g.StringTableCount > wantMax {
			wantMax = g.StringTableCount
		}
	}
	if len(parsed.Globals) == 0 || wantMax < 0 {
		t.Fatalf("fixture has no state records for pid %d", instC.PID)
	}
	state := &pollState{
		lastFootprint:   -1,
		maxStringTable:  -1,
		logResults:      make(chan logResult, 1),
		currentInstance: func() (fseventsd.Instance, error) { return live, nil },
		queryLog: func(start time.Time) (string, time.Duration, error) {
			queries++
			close(queryStarted)
			<-release // the slow query: blocks until the test lets it finish
			return string(fixture), time.Second, nil
		},
	}

	ticks := make(chan time.Time)
	pollDone := make(chan struct{}) // each poll reports here, so tick returns only after its poll finished
	stop := make(chan os.Signal, 1)
	stored := make(chan struct{})
	var clockNow time.Time
	polls := 0
	done := make(chan os.Signal, 1)
	go func() {
		done <- pollLoop(ticks, stop, state.logResults, func() time.Time { return clockNow }, func(now time.Time) {
			// The two steps of pollOnce this test is about, called the same way.
			polls++
			if _, _, _, ok := checkInstance(st, logger, state, now); !ok {
				t.Error("checkInstance failed")
			}
			startLogQuery(st, cfg, logger, state, now)
			pollDone <- struct{}{}
		}, func(r logResult) {
			storeLogResult(st, logger, state, r)
			close(stored)
		})
	}()

	tick := func(now time.Time) {
		clockNow = now
		ticks <- now
		<-pollDone
	}
	tick(at(17, 40, 0)) // records A and launches the (first-ever, backfill) query
	<-queryStarted
	tick(at(17, 45, 0)) // query in flight: the poll still runs, A is seen again
	live = instB
	tick(at(17, 47, 30)) // B started at 17:47:10 and is seen while the query runs
	live = instC
	tick(at(17, 48, 30)) // B is already gone; C replaces it
	tick(at(17, 49, 0))  // C seen again
	close(release)
	<-stored
	stop <- os.Interrupt
	if sig := <-done; sig != os.Interrupt {
		t.Fatalf("pollLoop returned %v", sig)
	}

	if polls != 5 || queries != 1 {
		t.Fatalf("polls=%d queries=%d, want 5 polls and 1 query", polls, queries)
	}
	got, err := st.Instances()
	if err != nil {
		t.Fatal(err)
	}
	type row struct{ pid, started, first, last int64 }
	want := []row{
		{100, instA.StartedAt.Unix(), at(17, 40, 0).Unix(), at(17, 45, 0).Unix()},
		{200, instB.StartedAt.Unix(), at(17, 47, 30).Unix(), at(17, 47, 30).Unix()},
		{312, instC.StartedAt.Unix(), at(17, 48, 30).Unix(), at(17, 49, 0).Unix()},
	}
	if len(got) != len(want) {
		t.Fatalf("instances = %+v", got)
	}
	for i, w := range want {
		g := row{int64(got[i].PID), got[i].StartedAt, got[i].FirstSeen, got[i].LastSeen}
		if g != w {
			t.Errorf("instance %d = %+v, want %+v", i, g, w)
		}
		if got[i].FirstSeen < got[i].StartedAt {
			t.Errorf("instance %d first seen before it started", i)
		}
	}
	// The query is stamped with the poll that launched it, not when it finished.
	if v, _ := st.GetMeta(store.MetaLastLogQueryAt); v != strconv.FormatInt(at(17, 40, 0).Unix(), 10) {
		t.Errorf("last_log_query_at = %s", v)
	}
	if state.logInFlight {
		t.Error("query still marked in flight after its result was stored")
	}
	// The records were stored by the poll loop, and the current instance's
	// string_table_count is waiting for the next poll's alert step.
	if rows, _ := st.GlobalStatesSince(0); len(rows) != len(parsed.Globals) {
		t.Errorf("stored %d global states, want %d", len(rows), len(parsed.Globals))
	}
	if state.maxStringTable != wantMax {
		t.Errorf("maxStringTable = %d, want %d", state.maxStringTable, wantMax)
	}
}
