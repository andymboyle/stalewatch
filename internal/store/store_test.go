package store

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func openTemp(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "stalewatch.db")
	st, err := OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, path
}

func TestRestartDetection(t *testing.T) {
	st, _ := openTemp(t)
	first, restart, err := st.RecordInstance(312, 1000, 2000)
	if err != nil || restart || first.RestartSource != "" {
		t.Fatalf("first instance: %+v restart=%v err=%v", first, restart, err)
	}
	again, restart, err := st.RecordInstance(312, 1000, 2030)
	if err != nil || restart || again.ID != first.ID || again.LastSeen != 2030 {
		t.Fatalf("same instance: %+v restart=%v err=%v", again, restart, err)
	}
	second, restart, err := st.RecordInstance(4242, 5000, 5010)
	if err != nil || !restart || second.RestartSource != SourceExternal {
		t.Fatalf("new instance: %+v restart=%v err=%v", second, restart, err)
	}
	// Same pid, different start time (pid reuse) is also a restart.
	third, restart, err := st.RecordInstance(4242, 9000, 9001)
	if err != nil || !restart || third.ID == second.ID {
		t.Fatalf("pid reuse: %+v restart=%v err=%v", third, restart, err)
	}
	if err := st.MarkRestartSource(4242, 5000, SourceAuto, "memory 5.0 GiB >= 4.0 GiB"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkRestartSource(312, 1000, SourceManual, "stalewatch restart"); err != nil {
		t.Fatal(err)
	}
	list, err := st.Instances()
	if err != nil || len(list) != 3 {
		t.Fatalf("instances: %v %v", list, err)
	}
	if list[0].RestartSource != "" || list[1].RestartSource != SourceAuto || list[1].RestartReason != "memory 5.0 GiB >= 4.0 GiB" {
		t.Errorf("restart sources: %+v %+v", list[0], list[1])
	}
	if a, err := st.LatestAutoRestart(); err != nil || a == nil || a.PID != 4242 || a.StartedAt != 5000 {
		t.Errorf("latest auto restart: %+v %v", a, err)
	}
}

// TestMigrateOldInstances opens a database created before restart_reason existed
// and checks the column is added and old source names are renamed.
func TestMigrateOldInstances(t *testing.T) {
	st, path := openTemp(t)
	if _, err := st.DB.Exec(`DROP TABLE instances`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.DB.Exec(`CREATE TABLE instances (id INTEGER PRIMARY KEY AUTOINCREMENT, pid INTEGER NOT NULL, started_at INTEGER NOT NULL,
first_seen INTEGER NOT NULL, last_seen INTEGER NOT NULL, restart_source TEXT NOT NULL DEFAULT '', UNIQUE(pid, started_at));
INSERT INTO instances(pid, started_at, first_seen, last_seen, restart_source) VALUES (1, 1, 1, 1, ''), (2, 2, 2, 2, 'observed'), (3, 3, 3, 3, 'stalewatch restart');`); err != nil {
		t.Fatal(err)
	}
	st.Close()
	st2, err := OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	list, err := st2.Instances()
	if err != nil || len(list) != 3 {
		t.Fatalf("instances: %v %v", list, err)
	}
	if list[0].RestartSource != "" || list[1].RestartSource != SourceExternal || list[2].RestartSource != SourceManual {
		t.Errorf("migrated sources: %+v", list)
	}
}

func TestTableTooLargeAndProbes(t *testing.T) {
	st, _ := openTemp(t)
	w := TableTooLarge{LoggedAtMs: 5_000_500, DaemonPID: 4242, Message: "event table has grown too large"}
	if ok, err := st.InsertTableTooLarge(w); err != nil || !ok {
		t.Fatalf("insert: %v %v", ok, err)
	}
	if ok, _ := st.InsertTableTooLarge(w); ok {
		t.Error("duplicate warning stored twice")
	}
	if _, err := st.InsertTableTooLarge(TableTooLarge{LoggedAtMs: 1_000, DaemonPID: 4242, Message: "older, before the instance started"}); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountTableTooLarge(4242, 5_000_000); n != 1 {
		t.Errorf("count = %d, want 1", n)
	}
	if l, _ := st.LatestTableTooLarge(); l == nil || l.LoggedAtMs != 5_000_500 {
		t.Errorf("latest = %+v", l)
	}

	id, err := st.InsertCanaryStream(CanaryStream{OpenedAt: 100, FseventsdPID: 312, FseventsdStartedAt: 50, Reason: "daemon_start"})
	if err != nil {
		t.Fatal(err)
	}
	for i, ok := range []bool{true, false, false} {
		if err := st.InsertProbe(ProbeRow{ProbedAt: int64(200 + i), Kind: "fresh", OK: ok, LatencyMs: 5, FseventsdPID: 312}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.InsertProbe(ProbeRow{ProbedAt: 202, Kind: "canary", OK: true, LatencyMs: 6, FseventsdPID: 312, CanaryID: id}); err != nil {
		t.Fatal(err)
	}
	recent, _ := st.RecentProbes("fresh", 10)
	if len(recent) != 3 || recent[0].ProbedAt != 202 || recent[0].OK {
		t.Errorf("recent = %+v", recent)
	}
	if at, _ := st.LastProbeSuccessAt("fresh"); at != 200 {
		t.Errorf("last fresh success = %d", at)
	}
	if c, _ := st.CanaryProbesSince(0); len(c) != 1 || c[0].CanaryID != id {
		t.Errorf("canary probes = %+v", c)
	}
	if err := st.CloseOpenCanaryStreams(300); err != nil {
		t.Fatal(err)
	}
	if list, _ := st.CanaryStreams(); len(list) != 1 || list[0].ClosedAt != 300 {
		t.Errorf("canaries = %+v", list)
	}
}

func TestAlertsOncePerInstance(t *testing.T) {
	st, _ := openTemp(t)
	a := Alert{InstanceID: 1, Kind: "memory_threshold", SentAt: 10, Detail: "x"}
	if ok, err := st.ClaimAlert(a); err != nil || !ok {
		t.Fatalf("first claim: %v %v", ok, err)
	}
	if ok, _ := st.ClaimAlert(a); ok {
		t.Error("second claim for same instance must be refused")
	}
	a.InstanceID = 2
	if ok, _ := st.ClaimAlert(a); !ok {
		t.Error("new instance must be able to alert again")
	}
}

func TestLogRecordDedupe(t *testing.T) {
	st, _ := openTemp(t)
	g := GlobalState{LoggedAtMs: 1, DaemonPID: 312, NumClients: 3, StringTableCount: 99}
	if ok, _ := st.InsertGlobalState(g); !ok {
		t.Fatal("first insert")
	}
	if ok, _ := st.InsertGlobalState(g); ok {
		t.Error("duplicate global state inserted")
	}
	rows := []ClientRow{{PID: 1, Name: "a", Paths: []string{"/x"}}, {PID: 2, Name: "b", AllocatedBytes: 50}}
	if ok, err := st.InsertClientDump(ClientDump{LoggedAtMs: 5, DaemonPID: 312}, rows); err != nil || !ok {
		t.Fatalf("dump insert: %v %v", ok, err)
	}
	if ok, _ := st.InsertClientDump(ClientDump{LoggedAtMs: 5, DaemonPID: 312}, rows); ok {
		t.Error("duplicate dump inserted")
	}
	d, got, err := st.LatestClientDump()
	if err != nil || d == nil || d.ClientCount != 2 || len(got) != 2 || got[0].Name != "b" || got[1].Paths[0] != "/x" {
		t.Errorf("latest dump: %+v %+v %v", d, got, err)
	}
}

func TestReaderMissingAndConcurrent(t *testing.T) {
	if _, err := OpenReader(filepath.Join(t.TempDir(), "none.db")); !errors.Is(err, ErrNoDatabase) {
		t.Fatalf("missing db: %v", err)
	}
	st, path := openTemp(t)
	if err := st.SetMeta("k", "v"); err != nil {
		t.Fatal(err)
	}
	r, err := OpenReader(path)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if v, err := r.GetMeta("k"); err != nil || v != "v" {
		t.Errorf("reader meta: %q %v", v, err)
	}
	if err := r.SetMeta("k", "w"); err == nil {
		t.Error("reader must be read-only")
	}
}

// TestSchemaProblems: a fresh database has none; an old one missing a table and
// the restart_reason column reports both.
func TestSchemaProblems(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.db")
	w, err := OpenWriter(path)
	if err != nil {
		t.Fatal(err)
	}
	problems, err := w.SchemaProblems()
	w.Close()
	if err != nil || len(problems) != 0 {
		t.Fatalf("fresh db: problems=%v err=%v", problems, err)
	}

	oldPath := filepath.Join(t.TempDir(), "old.db")
	w, err = OpenWriter(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.DB.Exec(`DROP TABLE probes`); err != nil {
		t.Fatal(err)
	}
	if _, err := w.DB.Exec(`ALTER TABLE instances DROP COLUMN restart_reason`); err != nil {
		t.Fatal(err)
	}
	w.Close()
	r, err := OpenReader(oldPath)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	problems, err = r.SchemaProblems()
	if err != nil {
		t.Fatal(err)
	}
	want := "missing table probes,missing column instances.restart_reason"
	if strings.Join(problems, ",") != want {
		t.Fatalf("problems = %v, want %s", problems, want)
	}
}
