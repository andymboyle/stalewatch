// churn.go is the daemon side of churn attribution: it owns the churn FSEvents
// stream, feeds its events into a churn.Aggregator from one goroutine, flushes
// the aggregate every churn.interval_seconds into the store (one row per bucket
// and subtree, never one per event), and re-opens the stream after an fseventsd
// restart, recording the gap. The attribution logic lives in internal/churn.
//
// Why re-open after a restart: a stream that predates an fseventsd restart may
// be deaf (that is the bug stalewatch tracks), so the daemon never trusts it
// across one. The churn stream is delivered on a private dispatch queue (see
// internal/churn/stream_darwin.go), the scheduling that survived every measured
// restart in docs/COMPATIBILITY.md, but that is one macOS version's behaviour,
// so it is re-opened anyway. Events between the new fseventsd starting and the
// re-open are not seen; that window is stored in churn_gaps so `stalewatch
// churn` can say so rather than silently under-count.
//
// The stream is reached only through churnStream and a churnOpenFunc held in
// churnState, so tests can fabricate a restart with fake streams.
package daemon

import (
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/andymboyle/stalewatch/internal/churn"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/procs"
	"github.com/andymboyle/stalewatch/internal/store"
)

// churnStream is what the daemon needs from an open churn stream; *churn.Stream
// in real runs.
type churnStream interface {
	Events() <-chan churn.Event
	TakeDropped() int64
	Close()
}

// churnOpenFunc opens a churn stream; openRealChurnStream in real runs.
type churnOpenFunc func(roots, exclude []string, latencySeconds float64, queueSize int) (churnStream, error)

// openRealChurnStream opens the FSEvents churn stream. It exists so a failed
// open returns a nil interface rather than a non-nil interface holding a nil
// *churn.Stream.
func openRealChurnStream(roots, exclude []string, latencySeconds float64, queueSize int) (churnStream, error) {
	s, err := churn.Open(roots, exclude, latencySeconds, queueSize)
	if err != nil {
		return nil, err
	}
	return s, nil
}

// churnState is the daemon's churn stream plus its aggregator. mu guards agg,
// which the feeder goroutine writes and flushChurn reads.
type churnState struct {
	mu        sync.Mutex
	agg       *churn.Aggregator
	open      churnOpenFunc
	stream    churnStream
	roots     []string
	exclude   []string
	lastFlush time.Time
	// openedAt is when the current stream was opened (0 while down).
	openedAt int64
	// downSince is when the stream stopped listening (0 when it is open); the
	// next successful open records the gap from then.
	downSince  int64
	downReason string
}

// startChurn builds the aggregator and opens the stream with open. Returns nil
// when churn is disabled. An open failure leaves the stream nil;
// reopenChurnIfDown retries on every poll.
func startChurn(cfg config.Config, logger *slog.Logger, now time.Time, open churnOpenFunc) *churnState {
	if !cfg.Churn.Enabled {
		logger.Info("churn attribution disabled (churn.enabled is false)")
		return nil
	}
	home, _ := os.UserHomeDir()
	cs := &churnState{lastFlush: now, open: open}
	for _, r := range cfg.Churn.Roots {
		cs.roots = append(cs.roots, config.ExpandHome(r, home))
	}
	for _, e := range cfg.Churn.Exclude {
		cs.exclude = append(cs.exclude, config.ExpandHome(e, home))
	}
	settings := churn.Settings{Roots: cs.roots, Exclude: cs.exclude, HeavySubtrees: cfg.Churn.HeavySubtrees, MaxKeys: cfg.Churn.MaxBuckets}
	cs.agg = churn.NewAggregator(settings, procs.WorktreeRoot, now)
	openChurnStream(cfg, logger, cs, now)
	return cs
}

// openChurnStream opens the stream and starts its feeder goroutine. On failure
// it marks the stream down (keeping an earlier downSince).
func openChurnStream(cfg config.Config, logger *slog.Logger, cs *churnState, now time.Time) bool {
	s, err := cs.open(cs.roots, cs.exclude, cfg.Churn.LatencySeconds, cfg.Churn.QueueSize)
	if err != nil {
		logger.Error("open churn stream failed", "err", err.Error(), "roots", cs.roots)
		if cs.downSince == 0 {
			cs.downSince, cs.downReason = now.Unix(), "churn stream open failed"
		}
		return false
	}
	cs.stream, cs.openedAt = s, now.Unix()
	go func() {
		for ev := range s.Events() {
			cs.mu.Lock()
			cs.agg.Add(ev)
			cs.mu.Unlock()
		}
	}()
	logger.Info("churn stream opened", "roots", cs.roots, "exclude", cs.exclude, "latency_s", cfg.Churn.LatencySeconds)
	return true
}

// restartChurn handles a detected fseventsd restart: flush what was counted,
// close the possibly-deaf stream, re-open it, and record the gap from the new
// instance's start until now.
func restartChurn(st *store.Store, cfg config.Config, logger *slog.Logger, cs *churnState, instStartedAt int64, now time.Time) {
	if cs == nil {
		return
	}
	flushChurn(st, logger, cs, now)
	if cs.stream != nil {
		cs.stream.Close()
		cs.stream, cs.openedAt = nil, 0
	}
	if cs.downSince == 0 || instStartedAt < cs.downSince {
		cs.downSince, cs.downReason = instStartedAt, "fseventsd restarted; churn stream re-opened"
	}
	reopenChurnIfDown(st, cfg, logger, cs, now)
}

// reopenChurnIfDown retries a down stream and, once open, records the gap.
func reopenChurnIfDown(st *store.Store, cfg config.Config, logger *slog.Logger, cs *churnState, now time.Time) {
	if cs == nil || cs.stream != nil {
		return
	}
	if !openChurnStream(cfg, logger, cs, now) {
		return
	}
	if err := st.InsertChurnGap(cs.downSince, now.Unix(), cs.downReason); err != nil {
		logger.Error("record churn gap failed", "err", err.Error())
	}
	logger.Warn("churn gap recorded", "from", time.Unix(cs.downSince, 0).Format(time.RFC3339), "to", now.Format(time.RFC3339),
		"seconds", now.Unix()-cs.downSince, "reason", cs.downReason)
	cs.downSince, cs.downReason = 0, ""
}

// recordChurnStreamMeta stores whether the churn stream is listening (meta
// churn_stream_*), once per poll, for doctor. Only changed values are written.
func recordChurnStreamMeta(st *store.Store, logger *slog.Logger, cs *churnState) {
	state, since, reason := "disabled", int64(0), ""
	switch {
	case cs == nil:
	case cs.stream != nil:
		state, since = "open", cs.openedAt
	default:
		state, since, reason = "down", cs.downSince, cs.downReason
	}
	values := map[string]string{store.MetaChurnStreamState: state, store.MetaChurnStreamSince: strconv.FormatInt(since, 10), store.MetaChurnStreamReason: reason}
	for k, v := range values {
		if old, _ := st.GetMeta(k); old == v {
			continue
		}
		if err := st.SetMeta(k, v); err != nil {
			logger.Error("store churn stream state failed", "key", k, "err", err.Error())
		}
	}
}

// maybeFlushChurn flushes when the interval has elapsed.
func maybeFlushChurn(st *store.Store, cfg config.Config, logger *slog.Logger, cs *churnState, now time.Time) {
	if cs == nil || now.Sub(cs.lastFlush) < time.Duration(cfg.Churn.IntervalSeconds)*time.Second {
		return
	}
	flushChurn(st, logger, cs, now)
}

// flushChurn stores the current interval and starts the next one.
func flushChurn(st *store.Store, logger *slog.Logger, cs *churnState, now time.Time) {
	cs.mu.Lock()
	if cs.stream != nil {
		cs.agg.NoteDropped(cs.stream.TakeDropped())
	}
	iv := cs.agg.Flush(now)
	cs.mu.Unlock()
	cs.lastFlush = now

	rows := make([]store.ChurnRow, 0, len(iv.Rows))
	for _, r := range iv.Rows {
		rows = append(rows, store.ChurnRow{Bucket: r.Bucket, IsWorktree: r.IsWorktree, Subtree: r.Subtree, Created: r.Created,
			Removed: r.Removed, Renamed: r.Renamed, Modified: r.Modified, NewWorktrees: r.NewWorktrees})
	}
	// The header's Created is the aggregator's own counter, kept apart from the
	// (bounded) rows; the overflowed column means "counts are a lower bound".
	header := store.ChurnInterval{StartedAt: iv.Start.Unix(), EndedAt: iv.End.Unix(), Events: iv.Events, Excluded: iv.Excluded,
		MustScan: iv.MustScan, QueueDropped: iv.QueueDropped, Overflowed: iv.LowerBound, Created: iv.Created, Truncated: iv.Truncated,
		MustScanIgnored: iv.MustScanIgnored, UserDropped: iv.UserDropped, KernelDropped: iv.KernelDropped}
	if err := st.InsertChurnInterval(header, rows); err != nil {
		logger.Error("store churn interval failed", "err", err.Error())
		return
	}
	attrs := []any{"events", iv.Events, "created", iv.Created, "rows", len(rows), "excluded", iv.Excluded,
		"must_scan", iv.MustScan, "must_scan_ignored", iv.MustScanIgnored, "user_dropped", iv.UserDropped, "kernel_dropped", iv.KernelDropped,
		"queue_dropped", iv.QueueDropped, "truncated", iv.Truncated, "lower_bound", iv.LowerBound}
	if len(iv.LossPaths) > 0 {
		attrs = append(attrs, "loss_paths", iv.LossPaths)
	}
	if len(iv.Rows) > 0 {
		attrs = append(attrs, "top_bucket", iv.Rows[0].Bucket, "top_subtree", iv.Rows[0].Subtree, "top_created", iv.Rows[0].Created)
	}
	logger.Info("churn interval stored", attrs...)
}

// stopChurn flushes the partial interval and closes the stream on shutdown.
func stopChurn(st *store.Store, logger *slog.Logger, cs *churnState) {
	if cs == nil {
		return
	}
	flushChurn(st, logger, cs, time.Now())
	if cs.stream != nil {
		cs.stream.Close()
		cs.stream = nil
	}
	logger.Info("churn stream closed", "why", "daemon stopping")
}
