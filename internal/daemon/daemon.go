// Package daemon is stalewatch's poll loop: the only writer to the database.
//
// Each poll (default every 30 s) runs these steps in order; a failing step is
// logged and the remaining steps still run:
//  1. instance  - pgrep/ps for fseventsd; a new (pid, start time) is a restart.
//  2. memory    - `top` footprint sample (on its own slower interval).
//  3. state log - `log show` for state records and "event table has grown too
//     large" warnings (slower interval; 7-day backfill on the first ever run;
//     overlapping windows deduplicated by record timestamp). The query runs on
//     its own goroutine because one has taken 324 s on a busy machine; polls
//     (and so the instance check in step 1) keep running on their own cadence
//     while it is in flight. The finished query comes back to the poll loop
//     over a channel and is stored there (storeLogResult), so the poll loop
//     stays the only goroutine that writes the database.
//  4. processes - one ps call; new matching processes get command line + cwd +
//     git worktree.
//     4b. evidence - for pre-restart processes of a deaf-classed runtime: a
//     libproc thread listing (CPU baseline, proof of life, Bun's named watcher
//     thread) and, rarely, a background `sample` run to find a watcher thread
//     (evidence.go).
//  5. markers   - restart requests written by `stalewatch restart` label instances.
//  6. probes    - FSEvents delivery probes (fresh stream + long-lived canary) on
//     their own interval, and right after a restart; see internal/probe.
//  7. churn     - flush the churn aggregate every churn.interval_seconds; after a
//     restart, re-open the churn stream and record the gap; store whether the
//     stream is listening in meta churn_stream_* for doctor (churn.go).
//  8. services  - ingest service bounce outcomes written by the CLI (services.go).
//  9. alerts    - at most one notification per (fseventsd instance, kind).
//  10. auto     - optional unattended restart (off by default), deferred while the
//     machine is busy, optionally followed by bouncing declared services; see
//     internal/autorestart and services.go.
//  11. prune    - hourly retention cleanup.
//
// Config: Run loads config.json itself, after opening the database, so an
// invalid file never stops the daemon (launchd would otherwise respawn it every
// 30 s, silently). It runs on the file when valid, else on its previous config
// (meta daemon_config), else the defaults. Every poll re-validates the file
// (checkConfig); the problem is stored in meta config_error, logged, and
// notified once per distinct error, so status, doctor, the hook and the status
// line can say "config invalid: <reason>". A fixed file takes effect when the
// daemon next starts.
//
// Concurrency: one goroutine (the poll loop) does every database write. The
// only other goroutine is the in-flight log query, which runs `log show` and
// hands its raw output back without touching the store.
//
// Timing state that must survive a daemon restart (last log query, last
// auto-restart attempt) lives in the meta table; everything else, including the
// open canary stream, is kept in the pollState struct passed explicitly.
package daemon

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
	"github.com/andymboyle/stalewatch/internal/probe"
	"github.com/andymboyle/stalewatch/internal/procs"
	"github.com/andymboyle/stalewatch/internal/store"
)

// Alert kinds stored in the alerts table.
const (
	AlertRestart            = "restart"
	AlertMemory             = "memory_threshold"
	AlertStringTable        = "string_table_threshold"
	AlertTableTooLarge      = "table_too_large"
	AlertProbeFailures      = "probe_failures"
	AlertAutoRestart        = "auto_restart"         // claimed on the NEW instance an auto-restart created
	AlertAutoRestartBlocked = "auto_restart_blocked" // wanted to restart but the helper is missing
	AlertAutoRestartFailed  = "auto_restart_failed"  // sudo -n killall or the wait for a new pid failed
)

// RestartMarker is one JSON line appended by `stalewatch restart` after it sees the new
// fseventsd instance. The daemon uses it to label that instance (source manual).
type RestartMarker struct {
	RequestedAt  int64  `json:"requested_at_unix"`
	OldPID       int    `json:"old_pid"`
	NewPID       int    `json:"new_pid"`
	NewStartedAt int64  `json:"new_started_at_unix"`
	Reason       string `json:"reason"`
}

// Notifier shows a user notification. Real runs use Osascript; tests pass a fake.
type Notifier func(title, body string) error

// pollState carries in-memory state between polls.
type pollState struct {
	lastMemoryAt time.Time
	lastPruneAt  time.Time
	lastProbeAt  time.Time
	// probeSoon forces a probe on the next poll (set after an auto-restart).
	probeSoon bool
	// openStream opens FSEvents watchers; probe.OpenStream in real runs.
	openStream probe.OpenFunc
	// canary is the long-lived stream (nil until opened or if opening failed),
	// canaryID its canary_streams row and canaryInstStartedAt the start time of
	// the fseventsd instance it was opened under (probeCycle replaces a canary
	// from an earlier instance).
	canary              probe.Watcher
	canaryID            int64
	canaryInstStartedAt int64
	// lastFootprint is the newest footprint sample of the current fseventsd
	// instance (-1 when none yet). Auto-restart decisions use it on every poll,
	// not only on sampling polls, so a deferred memory trigger stays armed.
	lastFootprint int64
	// churn is the churn stream and aggregator (nil when churn is disabled).
	churn *churnState
	// churnReopen forces a churn stream re-open on the next poll (set after an
	// auto-restart, which the next poll does not see as a new instance).
	churnReopen bool
	// evidence is the watcher-evidence step's state (nil when
	// watcher_evidence is disabled); see evidence.go.
	evidence *evidenceState
	// currentInstance finds the live fseventsd; fseventsd.CurrentInstance in
	// real runs, a fake in tests.
	currentInstance func() (fseventsd.Instance, error)
	// queryLog runs the unified-log query; fseventsd.QueryStateLog in real
	// runs. startLogQuery calls it on its own goroutine.
	queryLog func(start time.Time) (string, time.Duration, error)
	// logResults carries a finished query back to the poll loop (buffer 1, and
	// at most one query is in flight, so the query goroutine never blocks).
	logResults chan logResult
	// logInFlight is true from startLogQuery until storeLogResult.
	logInFlight bool
	// inst is the fseventsd instance the latest poll recorded; storeLogResult
	// uses it to pick the current instance's string_table_count.
	inst store.Instance
	// maxStringTable is the largest string_table_count of the current instance
	// stored since the last alert step (-1 when none). storeLogResult raises it,
	// the alert step of the next poll reads and resets it.
	maxStringTable int64
}

// logResult is one finished `log show` query, handed from the query goroutine
// to the poll loop.
type logResult struct {
	start       time.Time     // --start of the query window
	requestedAt time.Time     // the poll stamp that launched it; becomes meta last_log_query_at
	out         string        // raw compact-style output
	cpu         time.Duration // CPU used by the log process
	elapsed     time.Duration // wall time of the query
	err         error
}

// newPollState returns the state for a real daemon run.
func newPollState() *pollState {
	return &pollState{
		openStream:      probe.OpenStream,
		lastFootprint:   -1,
		currentInstance: fseventsd.CurrentInstance,
		queryLog:        fseventsd.QueryStateLog,
		logResults:      make(chan logResult, 1),
		maxStringTable:  -1,
	}
}

// Run acquires the single-writer lock, resolves the config and polls until
// SIGINT/SIGTERM.
func Run(paths config.Paths, logger *slog.Logger) error {
	if err := os.MkdirAll(paths.DataDir, 0o755); err != nil {
		return fmt.Errorf("create data dir: %w", err)
	}
	lock, err := os.OpenFile(paths.LockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return fmt.Errorf("open lock %s: %w", paths.LockPath, err)
	}
	defer func() { _ = lock.Close() }()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("another stalewatch daemon holds %s; only one writer may run", paths.LockPath)
	}

	st, err := store.OpenWriter(paths.DBPath)
	if err != nil {
		return err
	}
	defer func() {
		if err := st.Close(); err != nil {
			logger.Error("close database failed", "err", err.Error())
		}
	}()

	cfg, err := resolveConfig(st, paths, logger)
	if err != nil {
		return err
	}

	now := time.Now()
	if err := st.SetMeta(store.MetaDaemonPID, strconv.Itoa(os.Getpid())); err != nil {
		return err
	}
	if err := st.SetMeta(store.MetaDaemonStartedAt, strconv.FormatInt(now.Unix(), 10)); err != nil {
		return err
	}
	// Canary rows left open by a previous daemon process died with it.
	if err := st.CloseOpenCanaryStreams(now.Unix()); err != nil {
		return err
	}
	logger.Info("daemon started", "pid", os.Getpid(), "db", paths.DBPath, "poll_interval_s", cfg.PollIntervalSeconds,
		"memory_interval_s", cfg.MemorySampleIntervalSeconds, "log_query_interval_s", cfg.LogQueryIntervalSeconds,
		"probe_interval_s", cfg.ProbeIntervalSeconds, "auto_restart_enabled", cfg.AutoRestart.Enabled)

	notify := Notifier(Osascript)
	if !cfg.NotificationsEnabled {
		notify = func(title, body string) error { return nil }
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	ticker := time.NewTicker(time.Duration(cfg.PollIntervalSeconds) * time.Second)
	defer ticker.Stop()

	state := newPollState()
	if cfg.WatcherEvidence.Enabled {
		state.evidence = newEvidenceState()
	}
	state.churn = startChurn(cfg, logger, time.Now(), openRealChurnStream)
	defer stopChurn(st, logger, state.churn)
	defer closeCanary(st, logger, state, "daemon stopping")
	pollOnce(st, cfg, paths, logger, notify, state, time.Now())
	sig := pollLoop(ticker.C, stop, state.logResults, time.Now, func(now time.Time) {
		pollOnce(st, cfg, paths, logger, notify, state, now)
	}, func(r logResult) {
		storeLogResult(st, logger, state, r)
	})
	logger.Info("daemon stopping", "signal", sig.String())
	return nil
}

// pollLoop calls poll once per tick and storeLog once per finished log query,
// until a signal arrives, and returns it. Both run on this goroutine, which is
// what keeps database writes serialised.
//
// Each poll is stamped with clock() when it starts, never with the tick's own
// time: a time.Ticker keeps one tick buffered while a poll runs, so after a slow
// poll (a `log show` query can take minutes on a busy machine) the next tick
// carries a time from minutes earlier. Stamping with it once recorded a new
// fseventsd instance as first seen before it had started.
func pollLoop(ticks <-chan time.Time, stop <-chan os.Signal, logResults <-chan logResult, clock func() time.Time,
	poll func(now time.Time), storeLog func(r logResult)) os.Signal {
	for {
		select {
		case sig := <-stop:
			return sig
		case <-ticks:
			poll(clock())
		case r := <-logResults:
			storeLog(r)
		}
	}
}

// PollOnce runs one full poll. Exported for tests and for a future `stalewatch poll`.
func pollOnce(st *store.Store, cfg config.Config, paths config.Paths, logger *slog.Logger, notify Notifier, state *pollState, now time.Time) {
	begin := time.Now()

	// 0. config file validity (the daemon keeps running on cfg either way).
	checkConfig(st, paths, logger, notify, now)

	// 1. fseventsd instance.
	inst, live, isRestart, ok := checkInstance(st, logger, state, now)
	if !ok {
		return
	}

	// 2. memory.
	var footprint int64 = -1
	if state.lastMemoryAt.IsZero() || now.Sub(state.lastMemoryAt) >= time.Duration(cfg.MemorySampleIntervalSeconds)*time.Second {
		footprint = sampleMemory(st, logger, inst, now)
		state.lastMemoryAt = now
		if footprint >= 0 {
			state.lastFootprint = footprint
		}
	}

	// 3. state log: start a query when due; its records are stored when it
	// finishes (storeLogResult), usually after this poll has returned.
	startLogQuery(st, cfg, logger, state, now)
	tooLarge, err := st.CountTableTooLarge(inst.PID, inst.StartedAt*1000)
	if err != nil {
		logger.Error("count table_too_large failed", "err", err.Error())
	}

	// 4. processes.
	tracked := scanProcesses(st, cfg, logger, now)
	evidenceStep(st, cfg, logger, state.evidence, inst, tracked, now)

	// 5. restart markers.
	applyRestartMarkers(st, paths, logger)

	// 6. probes.
	probeFailures := runProbes(st, cfg, paths, logger, state, inst, isRestart, now)

	// 7. churn.
	if isRestart || state.churnReopen {
		restartChurn(st, cfg, logger, state.churn, inst.StartedAt, now)
		state.churnReopen = false
	} else {
		reopenChurnIfDown(st, cfg, logger, state.churn, now)
	}
	maybeFlushChurn(st, cfg, logger, state.churn, now)
	recordChurnStreamMeta(st, logger, state.churn)

	// 8. service bounce outcomes from the CLI.
	ingestServiceOutcomes(st, paths, logger)

	// 9. alerts.
	staleCount := 0
	for _, p := range tracked {
		if p.StartedAt < inst.StartedAt {
			staleCount++
		}
	}
	if isRestart {
		raiseAlert(st, logger, notify, inst.ID, AlertRestart, now,
			"fseventsd restarted",
			fmt.Sprintf("New pid %d. %d tracked processes started earlier and may have deaf file watchers. Run: stalewatch stale", inst.PID, staleCount))
	}
	if footprint > cfg.MemoryAlertBytes {
		raiseAlert(st, logger, notify, inst.ID, AlertMemory, now,
			"fseventsd memory high",
			fmt.Sprintf("Footprint %s (threshold %s). Consider: stalewatch restart", format.HumanBytes(footprint), format.HumanBytes(cfg.MemoryAlertBytes)))
	}
	maxStringTable := state.maxStringTable
	state.maxStringTable = -1
	if maxStringTable > cfg.StringTableAlertCount {
		raiseAlert(st, logger, notify, inst.ID, AlertStringTable, now,
			"fseventsd string table growing",
			fmt.Sprintf("string_table_count %d (threshold %d): the leak is likely under way. Consider: stalewatch restart", maxStringTable, cfg.StringTableAlertCount))
	}
	if tooLarge > 0 {
		raiseAlert(st, logger, notify, inst.ID, AlertTableTooLarge, now,
			"fseventsd event table too large",
			fmt.Sprintf("fseventsd pid %d logged \"event table has grown too large\" (%d times). Consider: stalewatch restart", inst.PID, tooLarge))
	}
	if probeFailures >= cfg.ProbeFailureAlertCount {
		raiseAlert(st, logger, notify, inst.ID, AlertProbeFailures, now,
			"fseventsd is not delivering file events",
			fmt.Sprintf("%d consecutive delivery probes got no event within %ds. Consider: stalewatch restart", probeFailures, cfg.ProbeTimeoutSeconds))
	}

	// 10. optional unattended restart.
	maybeAutoRestart(st, cfg, logger, notify, state, inst, live, tooLarge, probeFailures, now)

	// 11. prune.
	if state.lastPruneAt.IsZero() || now.Sub(state.lastPruneAt) >= time.Hour {
		cutoff := now.AddDate(0, 0, -cfg.RetentionDays)
		if err := st.Prune(cutoff); err != nil {
			logger.Error("prune failed", "err", err.Error())
		}
		state.lastPruneAt = now
	}

	elapsed := time.Since(begin)
	_ = st.SetMeta(store.MetaLastPollAt, strconv.FormatInt(now.Unix(), 10))
	_ = st.SetMeta(store.MetaLastPollMs, strconv.FormatInt(elapsed.Milliseconds(), 10))
	logger.Debug("poll done", "duration_ms", elapsed.Milliseconds(), "tracked", len(tracked), "possibly_stale", staleCount)
}

// resolveConfig picks the config the daemon runs with (the file, else the last
// config it ran with, else the defaults) and stores it as the next fallback.
func resolveConfig(st *store.Store, paths config.Paths, logger *slog.Logger) (config.Config, error) {
	fallback, err := st.GetMeta(store.MetaDaemonConfig)
	if err != nil {
		return config.Config{}, err
	}
	cfg, problem := config.LoadWithFallback(paths.ConfigPath, fallback)
	if problem != nil {
		source := "defaults"
		if fallback != "" {
			source = "last valid config"
		}
		logger.Error("config invalid; running on fallback", "err", problem.Error(), "fallback", source)
	}
	data, err := config.Encode(cfg)
	if err != nil {
		return config.Config{}, err
	}
	if err := st.SetMeta(store.MetaDaemonConfig, string(data)); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}

// checkConfig re-validates config.json and records the result in meta
// config_error. A new problem is logged and notified once; a fixed file is
// logged and cleared. A missing file is recreated with defaults by config.Load.
func checkConfig(st *store.Store, paths config.Paths, logger *slog.Logger, notify Notifier, now time.Time) {
	_, problem := config.Load(paths.ConfigPath)
	current := ""
	if problem != nil {
		current = problem.Error()
	}
	previous, err := st.GetMeta(store.MetaConfigError)
	if err != nil {
		logger.Error("read config_error failed", "err", err.Error())
		return
	}
	if current == previous {
		return
	}
	if err := st.SetMeta(store.MetaConfigError, current); err != nil {
		logger.Error("store config_error failed", "err", err.Error())
		return
	}
	if current == "" {
		logger.Info("config valid again; it takes effect when the daemon restarts", "path", paths.ConfigPath)
		return
	}
	logger.Error("config invalid", "path", paths.ConfigPath, "err", current, "at", now.Format(time.RFC3339))
	if err := notify("config invalid", current+". Still running on the previous settings. Run: stalewatch config check"); err != nil {
		logger.Error("notification failed", "kind", "config_invalid", "err", err.Error())
	}
}

// sampleMemory stores one top sample and returns the footprint (-1 on failure).
func sampleMemory(st *store.Store, logger *slog.Logger, inst store.Instance, now time.Time) int64 {
	m, err := fseventsd.SampleMemory(inst.PID)
	if err != nil {
		logger.Error("memory sample failed", "pid", inst.PID, "err", err.Error())
		return -1
	}
	if err := st.InsertMemorySample(store.MemorySample{SampledAt: now.Unix(), InstanceID: inst.ID, FootprintBytes: m.FootprintBytes, CompressedBytes: m.CompressedBytes}); err != nil {
		logger.Error("store memory sample failed", "err", err.Error())
		return -1
	}
	_ = st.SetMeta(store.MetaLastMemoryAt, strconv.FormatInt(now.Unix(), 10))
	return m.FootprintBytes
}

// checkInstance looks up the live fseventsd and records it, stamped with now.
// A new (pid, start time) is a restart. ok is false when the lookup or the
// write failed (logged); the poll then stops early.
func checkInstance(st *store.Store, logger *slog.Logger, state *pollState, now time.Time) (inst store.Instance, live fseventsd.Instance, isRestart bool, ok bool) {
	live, err := state.currentInstance()
	if err != nil {
		logger.Error("instance check failed", "err", err.Error())
		return inst, live, false, false
	}
	inst, isRestart, err = st.RecordInstance(live.PID, live.StartedAt.Unix(), now.Unix())
	if err != nil {
		logger.Error("record instance failed", "err", err.Error())
		return inst, live, false, false
	}
	state.inst = inst
	if isRestart {
		logger.Warn("fseventsd restart detected", "new_pid", inst.PID, "started_at", live.StartedAt.Format(time.RFC3339))
		state.lastFootprint = -1
	}
	return inst, live, isRestart, true
}

// startLogQuery launches a `log show` query on its own goroutine when one is
// due and none is in flight, and returns at once. The window starts at the
// previous query's poll stamp minus the overlap (or the backfill on the first
// ever run). The goroutine only runs the query and sends a logResult on
// state.logResults; the poll loop stores it with storeLogResult.
func startLogQuery(st *store.Store, cfg config.Config, logger *slog.Logger, state *pollState, now time.Time) {
	if state.logInFlight {
		return
	}
	lastStr, err := st.GetMeta(store.MetaLastLogQueryAt)
	if err != nil {
		logger.Error("read last log query time failed", "err", err.Error())
		return
	}
	var start time.Time
	if lastStr == "" {
		start = now.AddDate(0, 0, -cfg.BackfillDays)
	} else {
		lastUnix, _ := strconv.ParseInt(lastStr, 10, 64)
		last := time.Unix(lastUnix, 0)
		if now.Sub(last) < time.Duration(cfg.LogQueryIntervalSeconds)*time.Second {
			return
		}
		start = last.Add(-time.Duration(cfg.LogQueryOverlapSeconds) * time.Second)
		if oldest := now.AddDate(0, 0, -cfg.BackfillDays); start.Before(oldest) {
			start = oldest
		}
	}

	state.logInFlight = true
	query, results := state.queryLog, state.logResults
	logger.Debug("log query started", "start", start.Format(time.RFC3339))
	go func() {
		begin := time.Now()
		out, cpu, err := query(start)
		results <- logResult{start: start, requestedAt: now, out: out, cpu: cpu, elapsed: time.Since(begin), err: err}
	}()
}

// storeLogResult stores the new records of a finished query (state records,
// client dumps and "event table has grown too large" warnings) and raises
// state.maxStringTable to the largest newly stored string_table_count of the
// current instance. It runs on the poll loop goroutine. A failed query leaves
// meta last_log_query_at alone, so the next poll retries the same window.
func storeLogResult(st *store.Store, logger *slog.Logger, state *pollState, r logResult) {
	state.logInFlight = false
	if r.err != nil {
		logger.Error("log query failed", "err", r.err.Error(), "duration_ms", r.elapsed.Milliseconds())
		return
	}
	parsed := fseventsd.ParseStateLog(r.out)
	for _, p := range parsed.Problems {
		logger.Warn("unparsable state record", "problem", p)
	}

	newGlobals, newDumps := 0, 0
	for _, g := range parsed.Globals {
		inserted, err := st.InsertGlobalState(store.GlobalState{LoggedAtMs: g.LoggedAt.UnixMilli(), DaemonPID: g.DaemonPID, NumClients: g.NumClients, StringTableCount: g.StringTableCount, CurrEventID: g.CurrEventID})
		if err != nil {
			logger.Error("store global state failed", "err", err.Error())
			continue
		}
		if inserted {
			newGlobals++
			if g.DaemonPID == state.inst.PID && g.StringTableCount > state.maxStringTable {
				state.maxStringTable = g.StringTableCount
			}
		}
	}
	for _, d := range parsed.Dumps {
		var rows []store.ClientRow
		for _, c := range d.Clients {
			rows = append(rows, store.ClientRow{PID: c.PID, Name: c.Name, UID: c.UID, Flags: c.Flags, Paths: c.Paths, ExclusionCount: c.ExclusionCount, NumEvents: c.NumEvents, MaxEvents: c.MaxEvents, AllocatedBytes: c.AllocatedBytes})
		}
		inserted, err := st.InsertClientDump(store.ClientDump{LoggedAtMs: d.LoggedAt.UnixMilli(), DaemonPID: d.DaemonPID, NumClients: d.NumClients}, rows)
		if err != nil {
			logger.Error("store client dump failed", "err", err.Error())
			continue
		}
		if inserted {
			newDumps++
		}
	}
	newTooLarge := 0
	for _, w := range parsed.TooLarge {
		inserted, err := st.InsertTableTooLarge(store.TableTooLarge{LoggedAtMs: w.LoggedAt.UnixMilli(), DaemonPID: w.DaemonPID, Message: w.Message})
		if err != nil {
			logger.Error("store table_too_large failed", "err", err.Error())
			continue
		}
		if inserted {
			newTooLarge++
			logger.Warn("fseventsd event table too large", "daemon_pid", w.DaemonPID, "logged_at", w.LoggedAt.Format(time.RFC3339), "message", w.Message)
		}
	}
	_ = st.SetMeta(store.MetaLastLogQueryAt, strconv.FormatInt(r.requestedAt.Unix(), 10))
	_ = st.SetMeta(store.MetaLastLogQueryMs, strconv.FormatInt(r.elapsed.Milliseconds(), 10))
	logger.Info("log query done", "start", r.start.Format(time.RFC3339), "duration_ms", r.elapsed.Milliseconds(), "cpu_ms", r.cpu.Milliseconds(),
		"globals_seen", len(parsed.Globals), "dumps_seen", len(parsed.Dumps), "globals_new", newGlobals, "dumps_new", newDumps,
		"too_large_seen", len(parsed.TooLarge), "too_large_new", newTooLarge)
}

// scanProcesses lists the user's processes, keeps the ones worth tracking, fetches
// details for new ones, and stores the scan. Returns the tracked live processes.
func scanProcesses(st *store.Store, cfg config.Config, logger *slog.Logger, now time.Time) []store.Process {
	all, err := procs.ListUser(os.Getuid())
	if err != nil {
		logger.Error("process list failed", "err", err.Error())
		return nil
	}

	// Pids named in the latest client dump, valid only for processes that already
	// existed when the dump was logged (guards against pid reuse).
	clientPids := map[int]bool{}
	var dumpAt int64
	if cfg.TrackClientStatePids {
		dump, rows, err := st.LatestClientDump()
		if err != nil {
			logger.Error("read client dump failed", "err", err.Error())
		}
		if dump != nil {
			dumpAt = dump.LoggedAtMs / 1000
			for _, r := range rows {
				clientPids[r.PID] = true
			}
		}
	}

	var candidates []procs.Process
	reasons := map[int]string{}
	selfPID := os.Getpid()
	for _, p := range all {
		if p.PID == selfPID {
			continue
		}
		if procs.Matches(p.Name, cfg.TrackProcessNames) {
			candidates = append(candidates, p)
			reasons[p.PID] = "name"
			continue
		}
		if clientPids[p.PID] && p.StartedAt.Unix() <= dumpAt {
			candidates = append(candidates, p)
			reasons[p.PID] = "client_state"
		}
	}

	known, err := st.KnownProcessKeys(now.Add(-24 * time.Hour).Unix())
	if err != nil {
		logger.Error("read known processes failed", "err", err.Error())
		return nil
	}
	var fresh []procs.Process
	var seen [][2]int64
	for _, p := range candidates {
		k := [2]int64{int64(p.PID), p.StartedAt.Unix()}
		if known[k] {
			seen = append(seen, k)
		} else {
			fresh = append(fresh, p)
		}
	}

	details, err := procs.Details(fresh, cfg.MaxCmdlineChars)
	if err != nil {
		logger.Error("process details failed", "err", err.Error())
	}
	worktreeCache := map[string]string{}
	var newRows []store.Process
	for _, p := range fresh {
		d, ok := details[procs.Key{PID: p.PID, StartedAt: p.StartedAt.Unix()}]
		if !ok {
			continue // exited between the two ps calls
		}
		wt, cached := worktreeCache[d.Cwd]
		if !cached {
			wt = procs.WorktreeRoot(d.Cwd)
			worktreeCache[d.Cwd] = wt
		}
		newRows = append(newRows, store.Process{PID: p.PID, StartedAt: p.StartedAt.Unix(), PPID: p.PPID, Name: p.Name, Exe: p.Exe,
			Cmdline: d.Cmdline, Cwd: d.Cwd, Worktree: wt, TTY: p.TTY, Reason: reasons[p.PID]})
	}
	if err := st.SaveProcessScan(newRows, seen, now.Unix()); err != nil {
		logger.Error("save process scan failed", "err", err.Error())
		return nil
	}
	if len(newRows) > 0 {
		logger.Info("new tracked processes", "count", len(newRows), "tracked_total", len(seen)+len(newRows))
	}
	_ = st.SetMeta(store.MetaLastProcScanSize, strconv.Itoa(len(seen)+len(newRows)))

	var tracked []store.Process
	for _, p := range candidates {
		tracked = append(tracked, store.Process{PID: p.PID, StartedAt: p.StartedAt.Unix(), Name: p.Name})
	}
	return tracked
}

// applyRestartMarkers labels instances created by `stalewatch restart`. The marker file
// is tiny and the update idempotent, so it is simply re-read every poll.
func applyRestartMarkers(st *store.Store, paths config.Paths, logger *slog.Logger) {
	f, err := os.Open(paths.RestartMarkerPath)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		logger.Error("open restart markers failed", "err", err.Error())
		return
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var m RestartMarker
		if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
			logger.Warn("bad restart marker line", "err", err.Error())
			continue
		}
		reason := m.Reason
		if reason == "" {
			reason = "stalewatch restart"
		}
		if err := st.MarkRestartSource(m.NewPID, m.NewStartedAt, store.SourceManual, reason); err != nil {
			logger.Error("apply restart marker failed", "err", err.Error())
		}
	}
}

// raiseAlert notifies once per (instance, kind).
func raiseAlert(st *store.Store, logger *slog.Logger, notify Notifier, instanceID int64, kind string, now time.Time, title, body string) {
	first, err := st.ClaimAlert(store.Alert{InstanceID: instanceID, Kind: kind, SentAt: now.Unix(), Detail: body})
	if err != nil {
		logger.Error("claim alert failed", "kind", kind, "err", err.Error())
		return
	}
	if !first {
		return
	}
	logger.Warn("alert", "kind", kind, "instance_id", instanceID, "detail", body)
	if err := notify(title, body); err != nil {
		logger.Error("notification failed", "kind", kind, "err", err.Error())
	}
}

// Osascript shows a macOS notification. Title and body are passed as argv, never
// interpolated into AppleScript source, so quotes in them are harmless.
func Osascript(title, body string) error {
	cmd := exec.Command("/usr/bin/osascript",
		"-e", "on run argv",
		"-e", "display notification (item 2 of argv) with title (item 1 of argv)",
		"-e", "end run",
		"stalewatch: "+title, body)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("osascript: %w: %s", err, out)
	}
	return nil
}
