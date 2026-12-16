package store

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestMigrateToEvidenceSchema: a database from before watcher evidence (no
// process_evidence table, no client_dumps.num_clients) is readable by the new
// readers without errors, reports both gaps, and is upgraded by the daemon's
// OpenWriter with old dumps marked num_clients -1 (completeness unknown).
func TestMigrateToEvidenceSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP TABLE process_evidence`,
		`ALTER TABLE client_dumps DROP COLUMN num_clients`,
		`INSERT INTO client_dumps(logged_at_ms, daemon_pid, client_count) VALUES (5000, 312, 1)`,
		`INSERT INTO client_rows(dump_id, client_pid, client_name, client_uid, client_flags, paths_json, exclusion_count, num_events, max_events, allocated_bytes)
		 VALUES (1, 42, 'node', 501, 0, '[]', 0, 0, 0, 0)`,
	} {
		if _, err := w.DB.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	w.Close()

	// A reader on the old database: no evidence, no errors.
	r, err := OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	problems, err := r.SchemaProblems()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(problems, ","); got != "missing table process_evidence,missing column client_dumps.num_clients" {
		t.Fatalf("problems = %s", got)
	}
	if rows, err := r.AllProcessEvidence(); err != nil || len(rows) != 0 {
		t.Fatalf("evidence on old db: %v %v", rows, err)
	}
	if row, err := r.ProcessEvidenceFor(42, 1); err != nil || row != nil {
		t.Fatalf("evidence for pid on old db: %v %v", row, err)
	}
	if d, _, err := r.LatestCompleteClientDump(312, 0); err != nil || d != nil {
		t.Fatalf("complete dump on old db: %v %v", d, err)
	}
	if d, rows, err := r.LatestClientDump(); err != nil || d == nil || d.NumClients != -1 || len(rows) != 1 {
		t.Fatalf("latest dump on old db: %+v %v %v", d, rows, err)
	}
	r.Close()

	// The daemon upgrades it.
	w, err = OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if problems, err := w.SchemaProblems(); err != nil || len(problems) != 0 {
		t.Fatalf("after migrate: %v %v", problems, err)
	}
	if d, _, err := w.LatestClientDump(); err != nil || d.NumClients != -1 {
		t.Fatalf("old dump after migrate: %+v %v", d, err)
	}
	if d, _, err := w.LatestCompleteClientDump(312, 0); err != nil || d != nil {
		t.Fatalf("an old dump must not count as complete: %+v %v", d, err)
	}
	if err := w.SaveProcessEvidence([]ProcessEvidence{{PID: 42, StartedAt: 1, CPUBaseline: map[uint64]uint64{}}}); err != nil {
		t.Fatal(err)
	}
	// Opening again is a no-op.
	w2, err := OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	w2.Close()
}

// TestLatestCompleteClientDump: only dumps whose listed count equals their
// num_clients count, only from the asked fseventsd pid, at or after since.
func TestLatestCompleteClientDump(t *testing.T) {
	st, _ := openTemp(t)
	two := []ClientRow{{PID: 10, Name: "a"}, {PID: 11, Name: "b"}}
	dumps := []struct {
		d    ClientDump
		rows []ClientRow
	}{
		{ClientDump{LoggedAtMs: 1000, DaemonPID: 500, NumClients: 2}, two},                               // complete, before since
		{ClientDump{LoggedAtMs: 3000, DaemonPID: 500, NumClients: 2}, []ClientRow{{PID: 10}, {PID: 12}}}, // complete, the answer
		{ClientDump{LoggedAtMs: 4000, DaemonPID: 500, NumClients: 9}, two},                               // newer but incomplete
		{ClientDump{LoggedAtMs: 5000, DaemonPID: 600, NumClients: 2}, two},                               // other fseventsd
		{ClientDump{LoggedAtMs: 6000, DaemonPID: 500, NumClients: -1}, nil},                              // unknown count, empty
	}
	for _, d := range dumps {
		if _, err := st.InsertClientDump(d.d, d.rows); err != nil {
			t.Fatal(err)
		}
	}
	d, pids, err := st.LatestCompleteClientDump(500, 2000)
	if err != nil || d == nil {
		t.Fatalf("dump %v err %v", d, err)
	}
	if d.LoggedAtMs != 3000 || d.ClientCount != 2 || d.NumClients != 2 || !pids[10] || !pids[12] || pids[11] {
		t.Fatalf("dump %+v pids %v", d, pids)
	}
	if d, _, _ := st.LatestCompleteClientDump(500, 7000); d != nil {
		t.Fatalf("nothing after 7000, got %+v", d)
	}
}

func TestProcessEvidenceRoundTripAndPrune(t *testing.T) {
	st, _ := openTemp(t)
	now := time.Unix(1_800_000_000, 0)
	if err := st.SaveProcessScan([]Process{{PID: 7, StartedAt: 100, Name: "node", Reason: "name"}}, nil, now.Unix()); err != nil {
		t.Fatal(err)
	}
	in := ProcessEvidence{PID: 7, StartedAt: 100, CheckedAt: 200, Method: "sample", HasWatcher: true, WatcherTIDs: "181822459",
		WatcherKind: "libuv FSEvents thread (uv__cf_loop_runner)", MaxTID: 191682504, SampledAt: 200, SampleMs: 1300, SampleCPUMs: 100,
		CPUInstanceStartedAt: 150, CPUBaseline: map[uint64]uint64{181822459: 1137972000}, CPUBaselineAt: 160, CPURoseAt: 170}
	orphan := ProcessEvidence{PID: 8, StartedAt: 100, CPUBaseline: map[uint64]uint64{}}
	if err := st.SaveProcessEvidence([]ProcessEvidence{in, orphan}); err != nil {
		t.Fatal(err)
	}
	got, err := st.ProcessEvidenceFor(7, 100)
	if err != nil || got == nil {
		t.Fatalf("%v %v", got, err)
	}
	if got.WatcherTIDs != in.WatcherTIDs || !got.HasWatcher || got.CPUBaseline[181822459] != 1137972000 || got.CPURoseAt != 170 || got.MaxTID != in.MaxTID {
		t.Fatalf("round trip: %+v", got)
	}
	if err := st.Prune(now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	all, err := st.AllProcessEvidence()
	if err != nil || len(all) != 1 {
		t.Fatalf("after prune: %v %v", all, err)
	}
	if _, ok := all[[2]int64{7, 100}]; !ok {
		t.Fatalf("tracked process's evidence pruned: %v", all)
	}
}
