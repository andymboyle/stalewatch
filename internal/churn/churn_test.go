package churn

import (
	"strings"
	"testing"
	"time"
)

// fakeWorktrees resolves a directory to the first listed worktree that contains
// it, mimicking procs.WorktreeRoot without touching the filesystem, and counts
// lookups so the cache can be checked.
type fakeWorktrees struct {
	roots   []string
	lookups int
}

func (f *fakeWorktrees) resolve(dir string) string {
	f.lookups++
	for _, r := range f.roots {
		if dir == r || strings.HasPrefix(dir, r+"/") {
			return r
		}
	}
	return ""
}

func newTestAgg(f *fakeWorktrees, maxKeys int) *Aggregator {
	s := Settings{
		Roots:         []string{"/home/u", "/home/u/code"},
		Exclude:       []string{"/home/u/Library"},
		HeavySubtrees: []string{"node_modules", ".git", "dist"},
		MaxKeys:       maxKeys,
	}
	return NewAggregator(s, f.resolve, time.Unix(1000, 0))
}

func TestAttribution(t *testing.T) {
	f := &fakeWorktrees{roots: []string{"/home/u/code/app", "/home/u/code/wt-feature"}}
	cases := []struct {
		name       string
		path       string
		bucket     string
		subtree    string
		isWorktree bool
	}{
		{"node_modules in worktree", "/home/u/code/app/node_modules/react/index.js", "/home/u/code/app", "node_modules", true},
		{"nested node_modules keeps first heavy", "/home/u/code/app/node_modules/a/node_modules/b/x.js", "/home/u/code/app", "node_modules", true},
		{"git internals", "/home/u/code/wt-feature/.git/objects/ab/cd", "/home/u/code/wt-feature", ".git", true},
		{"plain source file", "/home/u/code/app/src/main.ts", "/home/u/code/app", "", true},
		{"outside worktree: top-level dir of the most specific root", "/home/u/code/scratch/a/b.txt", "/home/u/code/scratch", "", false},
		{"outside worktree under home root", "/home/u/Downloads/file.zip", "/home/u/Downloads", "", false},
		{"file directly in root", "/home/u/notes.txt", "/home/u", "", false},
		{"heavy subtree outside worktree", "/home/u/tmpproj/dist/out.js", "/home/u/tmpproj", "dist", false},
	}
	for _, c := range cases {
		a := newTestAgg(f, 100)
		a.Add(Event{Path: c.path, Flags: FlagItemCreated})
		iv := a.Flush(time.Unix(2000, 0))
		if len(iv.Rows) != 1 {
			t.Fatalf("%s: rows = %+v", c.name, iv.Rows)
		}
		r := iv.Rows[0]
		if r.Bucket != c.bucket || r.Subtree != c.subtree || r.IsWorktree != c.isWorktree || r.Created != 1 {
			t.Errorf("%s: got %+v, want bucket %s subtree %q worktree %v", c.name, r, c.bucket, c.subtree, c.isWorktree)
		}
	}
}

func TestExcludedAndOutsideRoots(t *testing.T) {
	a := newTestAgg(&fakeWorktrees{}, 100)
	a.Add(Event{Path: "/home/u/Library/Caches/x", Flags: FlagItemCreated})
	a.Add(Event{Path: "/home/u/Library", Flags: FlagItemModified})
	a.Add(Event{Path: "/opt/other/file", Flags: FlagItemCreated})
	a.Add(Event{Path: "/home/u/LibraryNotExcluded/f", Flags: FlagItemCreated})
	iv := a.Flush(time.Unix(2000, 0))
	if iv.Events != 4 || iv.Excluded != 3 {
		t.Fatalf("events %d excluded %d, want 4 and 3", iv.Events, iv.Excluded)
	}
	if len(iv.Rows) != 1 || iv.Rows[0].Bucket != "/home/u/LibraryNotExcluded" {
		t.Fatalf("rows = %+v", iv.Rows)
	}
}

func TestCountsPerFlagAndNewWorktree(t *testing.T) {
	f := &fakeWorktrees{roots: []string{"/home/u/code/wt"}}
	a := newTestAgg(f, 100)
	events := []Event{
		{"/home/u/code/wt/.git", FlagItemCreated},                                        // the worktree itself appeared
		{"/home/u/code/wt/node_modules/a.js", FlagItemCreated | FlagItemModified},        // coalesced flags
		{"/home/u/code/wt/node_modules/b.js", FlagItemCreated | FlagItemRemoved},         // created then deleted
		{"/home/u/code/wt/node_modules/c.js", FlagItemRenamed},                           // rename only
		{"/home/u/code/wt/src/x.ts", FlagItemModified},                                   // edit
		{"/home/u/code/wt/src", FlagMustScanSubDirs | FlagItemIsDir},                     // FSEvents lost detail
		{"/home/u/code/wt/node_modules/d.js", FlagItemCreated | FlagItemIsDir | 0x10000}, // unrelated bits ignored
	}
	for _, e := range events {
		a.Add(e)
	}
	iv := a.Flush(time.Unix(1300, 0))
	got := map[Key]Counts{}
	for _, r := range iv.Rows {
		got[Key{r.Bucket, r.Subtree}] = r.Counts
	}
	nm := got[Key{"/home/u/code/wt", "node_modules"}]
	if nm != (Counts{Created: 3, Removed: 1, Renamed: 1, Modified: 1}) {
		t.Errorf("node_modules counts = %+v", nm)
	}
	git := got[Key{"/home/u/code/wt", ".git"}]
	if git != (Counts{Created: 1, NewWorktrees: 1}) {
		t.Errorf(".git counts = %+v", git)
	}
	src := got[Key{"/home/u/code/wt", ""}]
	if src != (Counts{Modified: 1}) {
		t.Errorf("src counts = %+v", src)
	}
	if iv.MustScan != 1 || !iv.LowerBound {
		t.Errorf("must-scan %d lower bound %v, want 1 true (FSEvents dropped detail => lower bound)", iv.MustScan, iv.LowerBound)
	}
	if iv.Created != 4 || iv.Truncated {
		t.Errorf("created %d truncated %v, want 4 false", iv.Created, iv.Truncated)
	}
	if iv.Start != time.Unix(1000, 0) || iv.End != time.Unix(1300, 0) {
		t.Errorf("interval %v..%v", iv.Start, iv.End)
	}
	// Rows sorted by created desc.
	if iv.Rows[0].Subtree != "node_modules" {
		t.Errorf("first row = %+v, want node_modules", iv.Rows[0])
	}
}

func TestFlushResets(t *testing.T) {
	a := newTestAgg(&fakeWorktrees{}, 100)
	a.Add(Event{Path: "/home/u/a/f", Flags: FlagItemCreated})
	a.NoteDropped(5)
	first := a.Flush(time.Unix(1300, 0))
	if first.QueueDropped != 5 || !first.LowerBound {
		t.Fatalf("first = %+v", first)
	}
	second := a.Flush(time.Unix(1600, 0))
	if second.Events != 0 || second.Created != 0 || len(second.Rows) != 0 || second.LowerBound || second.Start != time.Unix(1300, 0) {
		t.Fatalf("second = %+v", second)
	}
}

// TestKeyCapFoldsIntoOther fills the per-directory map: keys past the cap go to
// the "(other)" bucket, the interval is truncated but not a lower bound, and
// the separate total stays exact.
func TestKeyCapFoldsIntoOther(t *testing.T) {
	a := newTestAgg(&fakeWorktrees{}, 3)
	for _, d := range []string{"a", "b", "c", "d", "e"} {
		a.Add(Event{Path: "/home/u/" + d + "/f", Flags: FlagItemCreated})
		a.Add(Event{Path: "/home/u/" + d + "/g", Flags: FlagItemCreated})
	}
	// An existing key keeps counting after the cap.
	a.Add(Event{Path: "/home/u/a/h", Flags: FlagItemCreated})
	iv := a.Flush(time.Unix(2000, 0))
	if !iv.Truncated || iv.LowerBound {
		t.Fatalf("truncated %v lower bound %v, want true false (attribution truncated, no event lost)", iv.Truncated, iv.LowerBound)
	}
	if len(iv.Rows) != 4 {
		t.Fatalf("rows = %+v, want 3 buckets + (other)", iv.Rows)
	}
	var sum, other int64
	for _, r := range iv.Rows {
		sum += r.Created
		if r.Bucket == OtherBucket {
			other = r.Created
		}
	}
	if iv.Created != 11 || sum != 11 || other != 4 {
		t.Errorf("total %d row sum %d other %d, want 11, 11 and 4", iv.Created, sum, other)
	}
	if !IsCatchAllBucket(OtherBucket) || !IsCatchAllBucket(LegacyOverflowBucket) || IsCatchAllBucket("/home/u/a") {
		t.Error("IsCatchAllBucket")
	}
}

// TestLossFlagsScope checks which must-scan/dropped events make the interval a
// lower bound: only those whose path covers the watched, non-excluded tree.
func TestLossFlagsScope(t *testing.T) {
	cases := []struct {
		name       string
		ev         Event
		lowerBound bool
		user       int64
		kernel     int64
	}{
		{"must-scan under a root", Event{"/home/u/code/app/node_modules", FlagMustScanSubDirs}, true, 0, 0},
		{"must-scan at a root", Event{"/home/u", FlagMustScanSubDirs}, true, 0, 0},
		{"kernel drop at / covers every root", Event{"/", FlagMustScanSubDirs | FlagKernelDropped}, true, 0, 1},
		{"user drop at a root's parent", Event{"/home", FlagMustScanSubDirs | FlagUserDropped}, true, 1, 0},
		{"must-scan inside an excluded path", Event{"/home/u/Library/Caches", FlagMustScanSubDirs}, false, 0, 0},
		{"must-scan at the excluded path itself", Event{"/home/u/Library", FlagMustScanSubDirs}, false, 0, 0},
		{"kernel drop outside every root", Event{"/opt/other", FlagMustScanSubDirs | FlagKernelDropped}, false, 0, 1},
	}
	for _, c := range cases {
		a := newTestAgg(&fakeWorktrees{}, 100)
		a.Add(Event{Path: "/home/u/code/app/x", Flags: FlagItemCreated})
		a.Add(c.ev)
		iv := a.Flush(time.Unix(2000, 0))
		if iv.LowerBound != c.lowerBound || iv.UserDropped != c.user || iv.KernelDropped != c.kernel {
			t.Errorf("%s: lower bound %v user %d kernel %d, want %v %d %d", c.name, iv.LowerBound, iv.UserDropped, iv.KernelDropped, c.lowerBound, c.user, c.kernel)
		}
		if c.lowerBound && (iv.MustScan != 1 || iv.MustScanIgnored != 0 || len(iv.LossPaths) != 1 || iv.LossPaths[0] != c.ev.Path) {
			t.Errorf("%s: must-scan %d ignored %d paths %v", c.name, iv.MustScan, iv.MustScanIgnored, iv.LossPaths)
		}
		if !c.lowerBound && (iv.MustScan != 0 || iv.MustScanIgnored != 1 || len(iv.LossPaths) != 0) {
			t.Errorf("%s: must-scan %d ignored %d paths %v", c.name, iv.MustScan, iv.MustScanIgnored, iv.LossPaths)
		}
		if iv.Created != 1 {
			t.Errorf("%s: created %d, want 1", c.name, iv.Created)
		}
	}
	// Example paths are capped.
	a := newTestAgg(&fakeWorktrees{}, 100)
	for i := 0; i < 10; i++ {
		a.Add(Event{Path: "/home/u/d", Flags: FlagMustScanSubDirs})
	}
	if iv := a.Flush(time.Unix(2000, 0)); iv.MustScan != 10 || len(iv.LossPaths) != maxLossPaths {
		t.Errorf("must-scan %d paths %d, want 10 and %d", iv.MustScan, len(iv.LossPaths), maxLossPaths)
	}
}

func TestWorktreeCacheIsPerDirectoryAndBounded(t *testing.T) {
	f := &fakeWorktrees{roots: []string{"/home/u/code/app"}}
	s := Settings{Roots: []string{"/home/u"}, HeavySubtrees: []string{"node_modules"}, MaxKeys: 100, WorktreeCacheMax: 2}
	a := NewAggregator(s, f.resolve, time.Unix(0, 0))
	for i := 0; i < 1000; i++ {
		a.Add(Event{Path: "/home/u/code/app/node_modules/pkg/sub/file.js", Flags: FlagItemCreated})
	}
	if f.lookups != 1 {
		t.Errorf("lookups = %d, want 1: every event inside one node_modules shares the directory above it", f.lookups)
	}
	for _, d := range []string{"x", "y", "z"} {
		a.Add(Event{Path: "/home/u/" + d + "/f", Flags: FlagItemCreated})
	}
	if len(a.cache) > 2 {
		t.Errorf("cache size %d exceeds cap 2", len(a.cache))
	}
}
