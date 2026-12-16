// Package churn attributes file-system churn to directories, to show what is
// feeding fseventsd's memory growth.
//
// Why creations are counted separately: the leading hypothesis (from this
// project's own measurements and other people's reports) is that fseventsd's
// leak tracks the number of DISTINCT NEW PATHS it has seen (its string table only
// grows), not the raw event rate or the number of watchers. A file rewritten a
// thousand times is one path; a dependency install is hundreds of thousands of new
// ones. So "created" is the headline count; renames, removals, modifications and
// dropped/must-rescan flags are kept beside it for context.
//
// Flow: the daemon opens a Stream (stream_darwin.go, the only cgo here) whose
// callback pushes events into a bounded channel; a goroutine feeds each event to
// Aggregator.Add; every interval (default 5 min) the daemon calls Flush and
// stores the returned Interval as one row per (bucket, subtree). Nothing in this
// file touches FSEvents, so the tests feed fabricated events.
//
// Attribution: each path is assigned to a bucket, the git worktree root it sits in
// (resolved with procs.WorktreeRoot, cached per directory) or, outside any
// worktree, the top-level directory under its watch root. Within a bucket the
// first path component that names a heavy subtree (node_modules, .git, dist...)
// becomes the subtree breakdown key; "" means "not inside a heavy subtree".
//
// Bounds: the number of distinct (bucket, subtree) keys per interval is capped
// (MaxKeys); past it, counts go to the "(overflow)" bucket and the interval is
// marked overflowed. The worktree cache is cleared when it reaches its cap. So
// memory stays bounded however large the burst.
package churn

import (
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// FSEvents flag bits (CoreServices FSEventStreamEventFlags). Mirrored here so the
// logic and its tests need no cgo.
const (
	FlagMustScanSubDirs = 0x00000001
	FlagUserDropped     = 0x00000002
	FlagKernelDropped   = 0x00000004
	FlagItemCreated     = 0x00000100
	FlagItemRemoved     = 0x00000200
	FlagItemRenamed     = 0x00000800
	FlagItemModified    = 0x00001000
	FlagItemIsDir       = 0x00020000
)

// OverflowBucket collects counts once MaxKeys distinct keys exist this interval.
const OverflowBucket = "(overflow)"

// Event is one FSEvents event: an absolute path and its flags.
type Event struct {
	Path  string
	Flags uint32
}

// Counts are per-key event counts. One event may set several flags (FSEvents
// coalesces, e.g. created then removed within the latency), so the fields do not
// sum to the event count.
type Counts struct {
	Created  int64 `json:"created"`
	Removed  int64 `json:"removed"`
	Renamed  int64 `json:"renamed"`
	Modified int64 `json:"modified"`
	// NewWorktrees counts creations of a bucket's own ".git" entry: a git worktree
	// (or clone) created in this interval.
	NewWorktrees int64 `json:"new_worktrees"`
}

// Key identifies one aggregation row.
type Key struct {
	Bucket  string
	Subtree string
}

// Row is one stored aggregation row.
type Row struct {
	Bucket     string `json:"bucket"`
	IsWorktree bool   `json:"is_worktree"`
	Subtree    string `json:"subtree"`
	Counts
}

// Interval is what Flush returns: the rows plus whole-stream counters.
type Interval struct {
	Start time.Time
	End   time.Time
	Rows  []Row
	// Events is every event received (including excluded ones).
	Events int64
	// Excluded events matched an exclude prefix or no root.
	Excluded int64
	// MustScan counts events flagged must-scan-subdirs or user/kernel dropped:
	// FSEvents itself lost detail, so counts are a lower bound.
	MustScan int64
	// QueueDropped counts events stalewatch dropped because its queue was full.
	QueueDropped int64
	// Overflowed is true when QueueDropped > 0, MustScan > 0 or MaxKeys was hit:
	// the counts are a lower bound.
	Overflowed bool
}

// Settings are the aggregator's declarative inputs (from config.Churn, with
// "~" already expanded).
type Settings struct {
	Roots         []string
	Exclude       []string
	HeavySubtrees []string
	MaxKeys       int
	// WorktreeCacheMax bounds the directory -> worktree cache.
	WorktreeCacheMax int
}

// Aggregator accumulates one interval's counts. It is not safe for concurrent
// use; the daemon feeds it from a single goroutine and flushes under a mutex.
type Aggregator struct {
	settings Settings
	heavy    map[string]bool
	// worktreeOf resolves a directory to its git worktree root ("" for none).
	// procs.WorktreeRoot in real runs; a map lookup in tests.
	worktreeOf func(dir string) string
	cache      map[string]string
	start      time.Time
	counts     map[Key]*Counts
	isWorktree map[string]bool
	events     int64
	excluded   int64
	mustScan   int64
	dropped    int64
	keyCapHit  bool
}

// NewAggregator returns an empty aggregator starting its first interval at start.
func NewAggregator(s Settings, worktreeOf func(string) string, start time.Time) *Aggregator {
	heavy := map[string]bool{}
	for _, h := range s.HeavySubtrees {
		heavy[h] = true
	}
	// Longest roots first so nested roots attribute to the most specific one.
	roots := append([]string{}, s.Roots...)
	sort.Slice(roots, func(i, j int) bool { return len(roots[i]) > len(roots[j]) })
	s.Roots = roots
	if s.WorktreeCacheMax <= 0 {
		s.WorktreeCacheMax = 4096
	}
	a := &Aggregator{settings: s, heavy: heavy, worktreeOf: worktreeOf, cache: map[string]string{}}
	a.reset(start)
	return a
}

func (a *Aggregator) reset(start time.Time) {
	a.start = start
	a.counts = map[Key]*Counts{}
	a.isWorktree = map[string]bool{}
	a.events, a.excluded, a.mustScan, a.dropped = 0, 0, 0, 0
	a.keyCapHit = false
}

// NoteDropped records events the stream layer dropped before reaching Add.
func (a *Aggregator) NoteDropped(n int64) {
	a.dropped += n
}

// Add attributes one event.
func (a *Aggregator) Add(ev Event) {
	a.events++
	if ev.Flags&(FlagMustScanSubDirs|FlagUserDropped|FlagKernelDropped) != 0 {
		a.mustScan++
	}
	root := a.rootOf(ev.Path)
	if root == "" {
		a.excluded++
		return
	}
	for _, ex := range a.settings.Exclude {
		if ev.Path == ex || strings.HasPrefix(ev.Path, ex+"/") {
			a.excluded++
			return
		}
	}
	bucket, subtree, isWT := a.attribute(root, ev.Path)
	key := Key{Bucket: bucket, Subtree: subtree}
	c, ok := a.counts[key]
	if !ok {
		if len(a.counts) >= a.settings.MaxKeys {
			a.keyCapHit = true
			key = Key{Bucket: OverflowBucket}
			c, ok = a.counts[key]
		}
		if !ok {
			c = &Counts{}
			a.counts[key] = c
		}
	}
	if key.Bucket != OverflowBucket && isWT {
		a.isWorktree[bucket] = true
	}
	if ev.Flags&FlagItemCreated != 0 {
		c.Created++
		if isWT && ev.Path == bucket+"/.git" {
			c.NewWorktrees++
		}
	}
	if ev.Flags&FlagItemRemoved != 0 {
		c.Removed++
	}
	if ev.Flags&FlagItemRenamed != 0 {
		c.Renamed++
	}
	if ev.Flags&FlagItemModified != 0 {
		c.Modified++
	}
}

// rootOf returns the watch root containing path, or "".
func (a *Aggregator) rootOf(path string) string {
	for _, r := range a.settings.Roots {
		if path == r || strings.HasPrefix(path, r+"/") || r == "/" {
			return r
		}
	}
	return ""
}

// attribute returns the bucket, the heavy subtree name ("" for none) and whether
// the bucket is a git worktree. The worktree lookup starts from the directory
// above the first heavy component (so every event inside one node_modules shares
// a single cache entry) or from the event's parent directory.
func (a *Aggregator) attribute(root, path string) (string, string, bool) {
	rel := strings.TrimPrefix(strings.TrimPrefix(path, root), "/")
	parts := strings.Split(rel, "/")
	subtree := ""
	lookupDir := filepath.Dir(path)
	for i, p := range parts {
		if a.heavy[p] {
			subtree = p
			lookupDir = filepath.Join(root, strings.Join(parts[:i], "/"))
			break
		}
	}
	wt, ok := a.cache[lookupDir]
	if !ok {
		if len(a.cache) >= a.settings.WorktreeCacheMax {
			a.cache = map[string]string{}
		}
		wt = a.worktreeOf(lookupDir)
		// A worktree outside the root (the root itself is inside a repository)
		// is too coarse to be useful: fall back to the top-level directory.
		if wt != "" && !(wt == root || strings.HasPrefix(wt, root+"/")) {
			wt = ""
		}
		a.cache[lookupDir] = wt
	}
	if wt != "" {
		return wt, subtree, true
	}
	if len(parts) <= 1 {
		return root, subtree, false
	}
	return filepath.Join(root, parts[0]), subtree, false
}

// Flush returns the interval ending at end and starts a new one. Rows are sorted
// by created descending, then bucket and subtree, so output is deterministic.
func (a *Aggregator) Flush(end time.Time) Interval {
	iv := Interval{Start: a.start, End: end, Events: a.events, Excluded: a.excluded, MustScan: a.mustScan, QueueDropped: a.dropped}
	iv.Overflowed = a.keyCapHit || a.dropped > 0 || a.mustScan > 0
	for k, c := range a.counts {
		iv.Rows = append(iv.Rows, Row{Bucket: k.Bucket, IsWorktree: a.isWorktree[k.Bucket], Subtree: k.Subtree, Counts: *c})
	}
	sort.Slice(iv.Rows, func(i, j int) bool {
		x, y := iv.Rows[i], iv.Rows[j]
		if x.Created != y.Created {
			return x.Created > y.Created
		}
		if x.Bucket != y.Bucket {
			return x.Bucket < y.Bucket
		}
		return x.Subtree < y.Subtree
	})
	a.reset(end)
	return iv
}
