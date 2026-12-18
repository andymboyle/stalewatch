// evidence.go is the daemon's watcher-evidence step (poll step 4b, right after
// the process scan). For every tracked process that started before the current
// fseventsd and whose runtime internal/classify expects to go deaf, it gathers
// the evidence internal/evidence.Decide uses and stores it in process_evidence:
//
//   - CPU baseline: the first time a process is seen under an fseventsd
//     instance (right after a restart, or at first sight afterwards) every
//     thread's CPU time is recorded. On later polls a watcher thread above its
//     baseline sets cpu_rose_at: proof the thread heard from the new fseventsd.
//   - Watcher detection: a thread named CFThreadLoop (Bun) is found by libproc
//     on every poll. Anything else is handed to `sample` once per process; the
//     result is cached by (pid, started_at).
//   - Re-checks: a process sampled with no watcher is sampled again (at most
//     hourly) only when it has had a thread newer than the sample for 10
//     minutes; a process whose watcher threads have all exited is re-checked
//     too. Short-lived dispatch worker threads come and go all the time, which
//     is why a new thread must persist before it counts.
//
// Cost control for `sample` (measured at about 1.2 s wall and 0.1 s CPU per process): samples
// run on one background goroutine per batch, two at a time, at nice 20; a batch
// holds at most watcher_evidence.max_samples_per_poll processes; at most
// max_samples_per_hour run per rolling hour; never-checked processes go first.
// The goroutine only runs `sample` and hands the reports back over a channel;
// the next poll parses and stores them, so the poll loop stays the only writer.
//
// The hook, status line and readers never run any of this; they read the rows.
package daemon

import (
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/evidence"
	"github.com/andymboyle/stalewatch/internal/store"
)

const (
	// sampleConcurrency is how many `sample` processes run at once.
	sampleConcurrency = 2
	// newThreadPersist is how long a thread newer than a no-watcher sample must
	// live before it triggers a re-sample.
	newThreadPersist = 10 * time.Minute
	// resampleMinInterval is the shortest gap between two samples of one process.
	resampleMinInterval = time.Hour
	// watcherGoneRecheck is the shortest gap before re-checking a process whose
	// watcher threads all exited.
	watcherGoneRecheck = 10 * time.Minute
)

// evidenceState is the step's in-memory state, kept in pollState.
type evidenceState struct {
	// listThreads, runSample and classify are the platform calls
	// (evidence.ListThreads, evidence.RunSample, classify.Classify); tests
	// pass fakes.
	listThreads func(pid int) ([]evidence.Thread, error)
	runSample   func(pid int) evidence.SampleRun
	classify    func(pid int, name string) classify.Verdict
	// expect caches each live process's classification (it reads the
	// executable's Mach-O header, so it is not repeated every poll).
	expect map[[2]int64]classify.Expectation
	// results carries one finished sample batch back to the poll loop (buffer
	// 1, at most one batch in flight, so the goroutine never blocks).
	results  chan []sampleResult
	inFlight bool
	// sampleTimes are the start times of samples in the last hour (hourly cap).
	sampleTimes []time.Time
	// newTIDs: for processes sampled with no watcher, when each thread newer
	// than the sample was first seen.
	newTIDs map[[2]int64]map[uint64]time.Time
}

// sampleResult is one finished `sample` run; at is the poll time that
// started its batch.
type sampleResult struct {
	key [2]int64
	at  time.Time
	run evidence.SampleRun
}

// newEvidenceState returns the state for a real daemon run.
func newEvidenceState() *evidenceState {
	return &evidenceState{
		listThreads: evidence.ListThreads,
		runSample:   evidence.RunSample,
		classify:    classify.Classify,
		expect:      map[[2]int64]classify.Expectation{},
		results:     make(chan []sampleResult, 1),
		newTIDs:     map[[2]int64]map[uint64]time.Time{},
	}
}

// evidenceStep runs the step once. es nil means watcher_evidence is disabled.
func evidenceStep(st *store.Store, cfg config.Config, logger *slog.Logger, es *evidenceState, inst store.Instance, tracked []store.Process, now time.Time) {
	if es == nil {
		return
	}
	begin := time.Now()
	rows, err := st.AllProcessEvidence()
	if err != nil {
		logger.Error("read process evidence failed", "err", err.Error())
		return
	}
	dirty := map[[2]int64]bool{}

	// 1. Store a finished sample batch.
	select {
	case batch := <-es.results:
		es.inFlight = false
		for _, r := range batch {
			row, ok := rows[r.key]
			if !ok {
				row = store.ProcessEvidence{PID: int(r.key[0]), StartedAt: r.key[1], CPUBaseline: map[uint64]uint64{}}
			}
			applySample(&row, r, logger)
			rows[r.key] = row
			dirty[r.key] = true
		}
	default:
	}

	// 2. libproc pass over the pre-restart, deaf-classed processes.
	type candidate struct {
		key         [2]int64
		neverChecks bool
	}
	var candidates []candidate
	seen := map[[2]int64]bool{}
	checked := 0
	for _, p := range tracked {
		if p.StartedAt >= inst.StartedAt {
			continue
		}
		key := [2]int64{int64(p.PID), p.StartedAt}
		seen[key] = true
		exp, ok := es.expect[key]
		if !ok {
			exp = es.classify(p.PID, p.Name).Expectation
			es.expect[key] = exp
		}
		if exp != classify.Deaf {
			continue
		}
		threads, err := es.listThreads(p.PID)
		if err != nil {
			logger.Debug("thread list failed", "pid", p.PID, "err", err.Error())
			continue
		}
		checked++
		row, ok := rows[key]
		if !ok {
			row = store.ProcessEvidence{PID: p.PID, StartedAt: p.StartedAt, CPUBaseline: map[uint64]uint64{}}
		}
		changed := false
		if row.CPUInstanceStartedAt != inst.StartedAt {
			row.CPUInstanceStartedAt = inst.StartedAt
			row.CPUBaseline = cpuByThread(threads)
			row.CPUBaselineAt = now.Unix()
			row.CPURoseAt = 0
			changed = true
		}
		named := evidence.FromThreadNames(threads)
		switch {
		case named.HasWatcher:
			if !(row.CheckedAt > 0 && row.HasWatcher && row.WatcherTIDs == evidence.JoinTIDs(named.TIDs)) {
				setDetection(&row, named, now)
				changed = true
				logger.Info("watcher check", "pid", p.PID, "method", evidence.MethodLibproc, "has_watcher", true, "kind", named.Kind)
			}
		case es.needsSample(row, threads, key, now):
			candidates = append(candidates, candidate{key: key, neverChecks: row.CheckedAt == 0})
		}
		if row.CheckedAt > 0 && row.HasWatcher && row.CPURoseAt == 0 &&
			evidence.Rose(evidence.SplitTIDs(row.WatcherTIDs), row.CPUBaseline, threads) {
			row.CPURoseAt = now.Unix()
			changed = true
			logger.Info("watcher thread active after fseventsd restart", "pid", p.PID, "fseventsd_pid", inst.PID, "kind", row.WatcherKind)
		}
		if changed {
			rows[key] = row
			dirty[key] = true
		}
	}
	for key := range es.expect {
		if !seen[key] {
			delete(es.expect, key)
			delete(es.newTIDs, key)
		}
	}

	var save []store.ProcessEvidence
	for key := range dirty {
		save = append(save, rows[key])
	}
	if err := st.SaveProcessEvidence(save); err != nil {
		logger.Error("save process evidence failed", "err", err.Error())
	}

	// 3. Start a sample batch when none is running and the budget allows.
	if es.inFlight || len(candidates) == 0 {
		logger.Debug("evidence step", "duration_ms", time.Since(begin).Milliseconds(), "checked", checked, "saved", len(save))
		return
	}
	cutoff := now.Add(-time.Hour)
	recent := es.sampleTimes[:0]
	for _, t := range es.sampleTimes {
		if t.After(cutoff) {
			recent = append(recent, t)
		}
	}
	es.sampleTimes = recent
	budget := min(cfg.WatcherEvidence.MaxSamplesPerPoll, cfg.WatcherEvidence.MaxSamplesPerHour-len(es.sampleTimes))
	if budget <= 0 {
		logger.Debug("sample budget used up", "waiting", len(candidates))
		return
	}
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].neverChecks && !candidates[j].neverChecks })
	var batch [][2]int64
	for _, c := range candidates {
		if len(batch) == budget {
			break
		}
		batch = append(batch, c.key)
		es.sampleTimes = append(es.sampleTimes, now)
	}
	es.inFlight = true
	logger.Info("sampling processes for watcher threads", "count", len(batch), "waiting", len(candidates)-len(batch))
	go runSampleBatch(batch, now, es.runSample, es.results)
	logger.Debug("evidence step", "duration_ms", time.Since(begin).Milliseconds(), "checked", checked, "saved", len(save))
}

// runSampleBatch samples every process of batch, sampleConcurrency at a time,
// and sends all results at once, each stamped with the poll time that started
// the batch (startedAt). It runs on its own goroutine and touches nothing but
// its arguments.
func runSampleBatch(batch [][2]int64, startedAt time.Time, run func(pid int) evidence.SampleRun, results chan<- []sampleResult) {
	out := make([]sampleResult, len(batch))
	sem := make(chan struct{}, sampleConcurrency)
	var wg sync.WaitGroup
	for i, key := range batch {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			out[i] = sampleResult{key: key, at: startedAt, run: run(int(key[0]))}
		}()
	}
	wg.Wait()
	results <- out
}

// needsSample decides whether a process without a name-identified watcher
// thread should be sampled now. See the file comment for the re-check rules.
func (es *evidenceState) needsSample(row store.ProcessEvidence, threads []evidence.Thread, key [2]int64, now time.Time) bool {
	sinceSample := now.Sub(time.Unix(row.SampledAt, 0))
	if row.SampledAt > 0 && row.SampleError != "" {
		return sinceSample >= resampleMinInterval
	}
	if row.CheckedAt == 0 {
		return true
	}
	if row.HasWatcher {
		present := map[uint64]bool{}
		for _, t := range threads {
			present[t.ID] = true
		}
		for _, tid := range evidence.SplitTIDs(row.WatcherTIDs) {
			if present[tid] {
				return false
			}
		}
		return sinceSample >= watcherGoneRecheck
	}
	// No watcher at the last sample: look for threads created since.
	firstSeen := es.newTIDs[key]
	if firstSeen == nil {
		firstSeen = map[uint64]time.Time{}
		es.newTIDs[key] = firstSeen
	}
	live := map[uint64]bool{}
	for _, t := range threads {
		if t.ID > uint64(row.MaxTID) {
			live[t.ID] = true
			if _, ok := firstSeen[t.ID]; !ok {
				firstSeen[t.ID] = now
			}
		}
	}
	persistent := false
	for tid, at := range firstSeen {
		if !live[tid] {
			delete(firstSeen, tid)
			continue
		}
		if now.Sub(at) >= newThreadPersist {
			persistent = true
		}
	}
	return persistent && sinceSample >= resampleMinInterval
}

// applySample stores one sample run's outcome on row. A failed run keeps the
// previous detection and records the error (retried after an hour).
func applySample(row *store.ProcessEvidence, r sampleResult, logger *slog.Logger) {
	row.SampledAt = r.at.Unix()
	row.SampleMs = r.run.Wall.Milliseconds()
	row.SampleCPUMs = r.run.CPU.Milliseconds()
	if r.run.Err != nil {
		row.SampleError = r.run.Err.Error()
		logger.Warn("sample failed", "pid", row.PID, "err", row.SampleError, "wall_ms", row.SampleMs)
		return
	}
	threads := evidence.ParseSample(r.run.Output)
	if len(threads) == 0 {
		row.SampleError = "sample output has no call graph threads"
		logger.Warn("sample unparsable", "pid", row.PID, "wall_ms", row.SampleMs)
		return
	}
	row.SampleError = ""
	d := evidence.FromSample(threads)
	setDetection(row, d, r.at)
	logger.Info("watcher check", "pid", row.PID, "method", evidence.MethodSample, "has_watcher", d.HasWatcher, "kind", d.Kind,
		"threads", len(threads), "wall_ms", row.SampleMs, "cpu_ms", row.SampleCPUMs)
}

func setDetection(row *store.ProcessEvidence, d evidence.Detection, at time.Time) {
	row.CheckedAt = at.Unix()
	row.Method = d.Method
	row.HasWatcher = d.HasWatcher
	row.WatcherTIDs = evidence.JoinTIDs(d.TIDs)
	row.WatcherKind = d.Kind
	row.MaxTID = int64(d.MaxTID)
}

func cpuByThread(threads []evidence.Thread) map[uint64]uint64 {
	out := make(map[uint64]uint64, len(threads))
	for _, t := range threads {
		out[t.ID] = t.CPUNs
	}
	return out
}
