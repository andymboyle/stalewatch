package store

import (
	"strings"
	"testing"
)

func TestLeakQueries(t *testing.T) {
	st, _ := openTemp(t)
	// Interval 1 (100..400) straddles since=200, interval 2 has no rows,
	// interval 0 (0..100) ends before since and is excluded.
	// Interval 3 is truncated: its header total (the exact counter) is what
	// the query returns, not the sum of its rows.
	if err := st.InsertChurnInterval(ChurnInterval{StartedAt: 0, EndedAt: 100, Created: 7}, []ChurnRow{{Bucket: "/w/a", Created: 7}}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertChurnInterval(ChurnInterval{StartedAt: 100, EndedAt: 400, Overflowed: true, Created: 8},
		[]ChurnRow{{Bucket: "/w/a", Created: 5}, {Bucket: "/w/b", Subtree: ".git", Created: 3}}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertChurnInterval(ChurnInterval{StartedAt: 400, EndedAt: 700}, nil); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertChurnInterval(ChurnInterval{StartedAt: 700, EndedAt: 1000, Created: 30, Truncated: true},
		[]ChurnRow{{Bucket: "/w/a", Created: 25}}); err != nil {
		t.Fatal(err)
	}
	got, err := st.ChurnIntervalTotalsSince(200)
	if err != nil {
		t.Fatal(err)
	}
	want := []ChurnIntervalTotal{{StartedAt: 100, EndedAt: 400, Created: 8, Overflowed: true}, {StartedAt: 400, EndedAt: 700},
		{StartedAt: 700, EndedAt: 1000, Created: 30, Truncated: true}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Fatalf("got %+v, want %+v", got, want)
	}

	for _, at := range []int64{100, 300, 500} {
		if err := st.InsertMemorySample(MemorySample{SampledAt: at, InstanceID: 1, FootprintBytes: at}); err != nil {
			t.Fatal(err)
		}
	}
	samples, err := st.MemorySamplesSince(300)
	if err != nil {
		t.Fatal(err)
	}
	if len(samples) != 2 || samples[0].SampledAt != 300 || samples[1].FootprintBytes != 500 {
		t.Fatalf("samples %+v", samples)
	}
}

// oldChurnIntervals is churn_intervals as created before the exact total and
// loss columns existed.
const oldChurnIntervals = `CREATE TABLE churn_intervals (
  id INTEGER PRIMARY KEY AUTOINCREMENT, started_at INTEGER NOT NULL, ended_at INTEGER NOT NULL, events INTEGER NOT NULL,
  excluded INTEGER NOT NULL, must_scan INTEGER NOT NULL, queue_dropped INTEGER NOT NULL, overflowed INTEGER NOT NULL)`

// TestMigrateChurnIntervals opens a database with the old churn_intervals
// table: a reader works on it before migration (defaults for the new columns),
// the writer adds the columns, and old rows keep their overflowed flag and row
// sums (created -1: nothing invented).
func TestMigrateChurnIntervals(t *testing.T) {
	st, path := openTemp(t)
	if _, err := st.DB.Exec(`DROP TABLE churn_intervals`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(oldChurnIntervals); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`INSERT INTO churn_intervals(started_at, ended_at, events, excluded, must_scan, queue_dropped, overflowed) VALUES
  (100, 400, 50, 0, 3, 0, 1), (400, 700, 10, 0, 0, 0, 0);
INSERT INTO churn_rows(interval_id, bucket, is_worktree, subtree, created, removed, renamed, modified, new_worktrees) VALUES
  (1, '/w/a', 0, '', 40, 0, 0, 0, 0), (1, '/w/b', 0, '', 2, 0, 0, 0, 0), (2, '/w/a', 0, '', 6, 0, 0, 0, 0);`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	want := []ChurnIntervalTotal{{StartedAt: 100, EndedAt: 400, Created: 42, Overflowed: true}, {StartedAt: 400, EndedAt: 700, Created: 6}}
	check := func(label string, s *Store) {
		t.Helper()
		got, err := s.ChurnIntervalTotalsSince(0)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
			t.Fatalf("%s: got %+v, want %+v", label, got, want)
		}
		sum, err := s.ChurnSummarySince(0)
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		if sum.Intervals != 2 || sum.OverflowedIntervals != 1 || sum.TruncatedIntervals != 0 || sum.MustScan != 3 || sum.UserDropped != 0 || sum.MustScanIgnored != 0 {
			t.Fatalf("%s: summary %+v", label, sum)
		}
	}

	r, err := OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	check("unmigrated reader", r)
	problems, err := r.SchemaProblems()
	r.Close()
	if err != nil || !strings.Contains(strings.Join(problems, ","), "missing column churn_intervals.created") {
		t.Fatalf("problems %v err %v", problems, err)
	}

	w, err := OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	check("migrated", w)
	if problems, err := w.SchemaProblems(); err != nil || len(problems) != 0 {
		t.Fatalf("after migration: problems %v err %v", problems, err)
	}
	var created, truncated, ignored, user, kernel int64
	if err := w.DB.QueryRow(`SELECT created, truncated, must_scan_ignored, user_dropped, kernel_dropped FROM churn_intervals WHERE id = 1`).
		Scan(&created, &truncated, &ignored, &user, &kernel); err != nil {
		t.Fatal(err)
	}
	if created != -1 || truncated != 0 || ignored != -1 || user != -1 || kernel != -1 {
		t.Fatalf("old row defaults: created %d truncated %d ignored %d user %d kernel %d", created, truncated, ignored, user, kernel)
	}
	// A new interval written after migration stores every column.
	if err := w.InsertChurnInterval(ChurnInterval{StartedAt: 700, EndedAt: 1000, Created: 9, Truncated: true, MustScan: 1, Overflowed: true,
		MustScanIgnored: 2, UserDropped: 1, KernelDropped: 0}, []ChurnRow{{Bucket: "(other)", Created: 9}}); err != nil {
		t.Fatal(err)
	}
	sum, err := w.ChurnSummarySince(0)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Intervals != 3 || sum.OverflowedIntervals != 2 || sum.TruncatedIntervals != 1 || sum.MustScanIgnored != 2 || sum.UserDropped != 1 {
		t.Fatalf("summary after new interval %+v", sum)
	}
}
