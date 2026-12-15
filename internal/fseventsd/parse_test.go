package fseventsd

import (
	"os"
	"testing"
	"time"
)

func TestParseStateLogFixture(t *testing.T) {
	data, err := os.ReadFile("testdata/state_log.txt")
	if err != nil {
		t.Fatal(err)
	}
	got := ParseStateLog(string(data))

	if len(got.Globals) != 2 {
		t.Fatalf("globals = %d, want 2", len(got.Globals))
	}
	g := got.Globals[1]
	if g.DaemonPID != 312 || g.StringTableCount != 23476940 || g.NumClients != 248 || g.CurrEventID != 1980797585 {
		t.Errorf("second global = %+v", g)
	}
	wantTime := time.Date(2026, 12, 13, 13, 17, 47, 780_000_000, time.Local)
	if !g.LoggedAt.Equal(wantTime) {
		t.Errorf("logged at = %v, want %v", g.LoggedAt, wantTime)
	}

	if len(got.Dumps) != 1 {
		t.Fatalf("dumps = %d, want 1 (truncated record must be skipped)", len(got.Dumps))
	}
	if len(got.Problems) != 1 {
		t.Errorf("problems = %v, want exactly the truncated client record", got.Problems)
	}
	d := got.Dumps[0]
	if d.DaemonPID != 4242 || len(d.Clients) != 3 {
		t.Fatalf("dump pid %d with %d clients", d.DaemonPID, len(d.Clients))
	}
	self := d.Clients[0]
	if self.Name != "fseventsd" || self.NumEvents != 29329 || self.MaxEvents != 8192 || self.AllocatedBytes != 3894843 || self.UID != -1 {
		t.Errorf("fseventsd client = %+v", self)
	}
	fc := d.Clients[1]
	if fc.PID != 703 || fc.NumEvents != 0 || len(fc.Paths) != 1 || fc.Paths[0] != "/System/Volumes/Data/Users/user/Pictures/Photos Library.photoslibrary" {
		t.Errorf("filecoordinationd client = %+v", fc)
	}
	node := d.Clients[2]
	if node.PID != 51234 || node.UID != 501 || node.ExclusionCount != 2 || len(node.Paths) != 2 || node.Flags != 3072 {
		t.Errorf("node client = %+v", node)
	}
}

func TestParseTop(t *testing.T) {
	data, err := os.ReadFile("testdata/top.txt")
	if err != nil {
		t.Fatal(err)
	}
	m, err := ParseTop(string(data), 4242)
	if err != nil {
		t.Fatal(err)
	}
	if m.FootprintBytes != 25<<30 || m.CompressedBytes != 1536<<20 {
		t.Errorf("sample = %+v", m)
	}
	if _, err := ParseTop(string(data), 999); err == nil {
		t.Error("expected error for missing pid")
	}
}

func TestParseTopBytesUnits(t *testing.T) {
	cases := map[string]int64{"5426K": 5426 << 10, "12B": 12, "7": 7, "1.5G": 3 << 29, "100M-": 100 << 20}
	for in, want := range cases {
		got, err := parseTopBytes(in)
		if err != nil || got != want {
			t.Errorf("parseTopBytes(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
}

func TestParseLstart(t *testing.T) {
	got, err := ParseLstart("Tue Dec  1 08:00:00 2026")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Equal(time.Date(2026, 12, 1, 8, 0, 0, 0, time.Local)) {
		t.Errorf("got %v", got)
	}
}

func TestParsePlistNested(t *testing.T) {
	v, err := parsePlist(`{ a = "x \"y\""; b = ( 1, "two", ); c = { d = e; }; }`)
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	if m["a"] != `x "y"` || len(m["b"].([]any)) != 2 || m["c"].(map[string]any)["d"] != "e" {
		t.Errorf("parsed %#v", m)
	}
}
