package store

import "testing"

func TestLeakQueries(t *testing.T) {
	st, _ := openTemp(t)
	// Interval 1 (100..400) straddles since=200, interval 2 has no rows,
	// interval 0 (0..100) ends before since and is excluded.
	if err := st.InsertChurnInterval(ChurnInterval{StartedAt: 0, EndedAt: 100}, []ChurnRow{{Bucket: "/w/a", Created: 7}}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertChurnInterval(ChurnInterval{StartedAt: 100, EndedAt: 400, Overflowed: true},
		[]ChurnRow{{Bucket: "/w/a", Created: 5}, {Bucket: "/w/b", Subtree: ".git", Created: 3}}); err != nil {
		t.Fatal(err)
	}
	if err := st.InsertChurnInterval(ChurnInterval{StartedAt: 400, EndedAt: 700}, nil); err != nil {
		t.Fatal(err)
	}
	got, err := st.ChurnIntervalTotalsSince(200)
	if err != nil {
		t.Fatal(err)
	}
	want := []ChurnIntervalTotal{{StartedAt: 100, EndedAt: 400, Created: 8, Overflowed: true}, {StartedAt: 400, EndedAt: 700}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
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
