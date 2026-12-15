package store

import (
	"errors"
	"path/filepath"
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
	if err != nil || !restart || second.RestartSource != "observed" {
		t.Fatalf("new instance: %+v restart=%v err=%v", second, restart, err)
	}
	// Same pid, different start time (pid reuse) is also a restart.
	third, restart, err := st.RecordInstance(4242, 9000, 9001)
	if err != nil || !restart || third.ID == second.ID {
		t.Fatalf("pid reuse: %+v restart=%v err=%v", third, restart, err)
	}
	if err := st.MarkRestartSource(4242, 5000, "stalewatch restart"); err != nil {
		t.Fatal(err)
	}
	if err := st.MarkRestartSource(312, 1000, "stalewatch restart"); err != nil {
		t.Fatal(err)
	}
	list, err := st.Instances()
	if err != nil || len(list) != 3 {
		t.Fatalf("instances: %v %v", list, err)
	}
	if list[0].RestartSource != "" || list[1].RestartSource != "stalewatch restart" {
		t.Errorf("restart sources: %q %q", list[0].RestartSource, list[1].RestartSource)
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
