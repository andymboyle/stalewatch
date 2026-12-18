package daemon

import (
	"errors"
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/churn"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/store"
)

// fakeChurnStream is an in-memory churn stream. Its channel is unbuffered, so a
// send returns only once the feeder goroutine has taken the event; see feed.
type fakeChurnStream struct {
	events chan churn.Event
	closed bool
}

func (f *fakeChurnStream) Events() <-chan churn.Event { return f.events }
func (f *fakeChurnStream) TakeDropped() int64         { return 0 }
func (f *fakeChurnStream) Close() {
	if !f.closed {
		f.closed = true
		close(f.events)
	}
}

// fakeChurnOpener hands out fake streams in order; failNext makes the next open
// fail (as churn.Open would if FSEventStreamCreate failed).
type fakeChurnOpener struct {
	opened   []*fakeChurnStream
	failNext bool
}

func (o *fakeChurnOpener) open(roots, exclude []string, latency float64, queue int) (churnStream, error) {
	if o.failNext {
		o.failNext = false
		return nil, errors.New("FSEventStreamCreate/Start failed")
	}
	s := &fakeChurnStream{events: make(chan churn.Event)}
	o.opened = append(o.opened, s)
	return s, nil
}

// feed sends created events for paths, then a sentinel outside every root. The
// feeder adds one event fully (under cs.mu) before it receives the next, so once
// the sentinel is accepted every real event has been counted.
func feed(s *fakeChurnStream, paths ...string) {
	for _, p := range paths {
		s.events <- churn.Event{Path: p, Flags: churn.FlagItemCreated}
	}
	s.events <- churn.Event{Path: "/outside-every-root/sentinel"}
}

// createdSince sums created counts of stored churn rows since a time, and
// checks the daemon stored the same exact total in the interval headers.
func createdSince(t *testing.T, st *store.Store, since int64) int64 {
	t.Helper()
	rows, err := st.ChurnRowsSince(since)
	if err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, r := range rows {
		n += r.Created
	}
	totals, err := st.ChurnIntervalTotalsSince(since)
	if err != nil {
		t.Fatal(err)
	}
	var header int64
	for _, c := range totals {
		if c.StartedAt >= since {
			header += c.Created
		}
	}
	if header != n {
		t.Fatalf("header totals %d, rows %d: the daemon must store the exact total with each interval", header, n)
	}
	return n
}

// TestChurnAcrossFabricatedRestart drives the daemon's churn step through an
// fseventsd restart with injected streams: counting before the restart is
// flushed, the old stream is closed, a new one is opened, the gap from the new
// instance's start to the re-open is recorded, and counting continues on the new
// stream. A second case makes the first re-open fail: the gap then runs until
// the poll that finally re-opens it.
func TestChurnAcrossFabricatedRestart(t *testing.T) {
	cases := []struct {
		name         string
		failReopen   bool
		wantGapEnd   int64
		wantOpenings int
	}{
		{"re-open succeeds at once", false, 2_060, 2},
		{"first re-open fails, next poll succeeds", true, 2_090, 2},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			st, err := store.OpenWriter(filepath.Join(dir, "stalewatch.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
			root := filepath.Join(dir, "home")
			cfg := config.Default()
			cfg.Churn.Roots = []string{root}
			cfg.Churn.Exclude = nil
			cfg.Churn.IntervalSeconds = 300
			opener := &fakeChurnOpener{}

			cs := startChurn(cfg, logger, time.Unix(1_000, 0), opener.open)
			if cs == nil || len(opener.opened) != 1 {
				t.Fatalf("start: state %v, %d streams opened", cs, len(opener.opened))
			}
			feed(opener.opened[0], root+"/proj/a", root+"/proj/b")

			// fseventsd restarted at 2_040; the daemon notices on its poll at 2_060.
			opener.failNext = c.failReopen
			restartChurn(st, cfg, logger, cs, 2_040, time.Unix(2_060, 0))
			if !opener.opened[0].closed {
				t.Fatal("pre-restart stream was not closed")
			}
			if got := createdSince(t, st, 0); got != 2 {
				t.Fatalf("pre-restart counts not flushed: created %d, want 2", got)
			}
			if c.failReopen {
				if cs.stream != nil {
					t.Fatal("stream open although the opener failed")
				}
				if gaps, _ := st.ChurnGapsSince(0); len(gaps) != 0 {
					t.Fatalf("gap recorded before the stream re-opened: %+v", gaps)
				}
				recordChurnStreamMeta(st, logger, cs)
				if got, _ := st.GetMeta(store.MetaChurnStreamState); got != "down" {
					t.Fatalf("churn_stream_state = %q while down", got)
				}
				reopenChurnIfDown(st, cfg, logger, cs, time.Unix(2_090, 0)) // the next poll
			}
			recordChurnStreamMeta(st, logger, cs)
			if got, _ := st.GetMeta(store.MetaChurnStreamState); got != "open" {
				t.Fatalf("churn_stream_state = %q after re-open", got)
			}
			if len(opener.opened) != c.wantOpenings || cs.stream == nil {
				t.Fatalf("streams opened %d, want %d (stream %v)", len(opener.opened), c.wantOpenings, cs.stream)
			}

			gaps, err := st.ChurnGapsSince(0)
			if err != nil {
				t.Fatal(err)
			}
			if len(gaps) != 1 || gaps[0].StartedAt != 2_040 || gaps[0].EndedAt != c.wantGapEnd {
				t.Fatalf("gaps = %+v, want one from 2040 to %d", gaps, c.wantGapEnd)
			}

			// Counting continues on the new stream.
			feed(opener.opened[len(opener.opened)-1], root+"/proj/c", root+"/other/d", root+"/other/e")
			maybeFlushChurn(st, cfg, logger, cs, time.Unix(2_060+300, 0))
			if got := createdSince(t, st, 0); got != 5 {
				t.Fatalf("after restart: total created %d, want 5", got)
			}
		})
	}
}
