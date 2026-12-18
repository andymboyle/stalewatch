// Package churn attributes file-system churn to directories: which git
// worktrees and directories send fseventsd the most events.
//
// Why creations are counted separately: one hypothesis about fseventsd's memory
// growth is that, at least once something has gone wrong inside an instance, it
// keeps every DISTINCT NEW PATH it is sent (its string table grows), so growth
// would follow new paths rather than the raw event rate or the number of
// watchers. The cause of the growth is not known: on the one machine observed,
// hours with over a million creations produced almost no growth, so churn alone
// does not explain it. `stalewatch leak` tests the hypothesis against this data.
// A file rewritten a thousand times is one path; a dependency install is hundreds
// of thousands of new ones. So "created" is the headline count; renames,
// removals, modifications and dropped/must-rescan flags are kept beside it for
// context.
//
// Totals versus attribution: the interval's total new-path count (Interval.Created)
// is a plain counter kept apart from the per-directory map, so it stays exact
// however many directories are touched. Only attribution is bounded (see Bounds).
// The total is a lower bound (Interval.LowerBound) only when events were really
// lost: stalewatch's own queue was full, or FSEvents flagged an event
// must-scan-subdirs / user-dropped / kernel-dropped for a path that covers the
// watched, non-excluded tree (FSEvents coalesced or dropped the per-file events
// under it, so creations there were never delivered one by one).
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
// (MaxKeys); past it, counts for new keys are folded into the "(other)" bucket
// and the interval is marked Truncated. Truncation loses attribution, never
// counts: the total and the sum of the rows stay exact. The worktree cache is
// cleared when it reaches its cap. So memory stays bounded however large the
// burst.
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

// OtherBucket collects counts for new keys once MaxKeys distinct keys exist this
// interval (the interval is then Truncated; its totals are still exact).
const OtherBucket = "(other)"

// LegacyOverflowBucket is the name older versions stored for the same catch-all
// bucket; readers treat both names alike.
const LegacyOverflowBucket = "(overflow)"

// IsCatchAllBucket reports whether bucket is the catch-all for keys past
// MaxKeys rather than a real directory.
func IsCatchAllBucket(bucket string) bool {
	return bucket == OtherBucket || bucket == LegacyOverflowBucket
}

// maxLossPaths is how many example paths of loss-flagged events an interval
// keeps, for the daemon log (diagnosing what FSEvents coalesced or dropped).
const maxLossPaths = 3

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
	// Created is the total of new paths in scope (not excluded), counted apart
	// from the rows so it is exact even when the rows were Truncated. It equals
	// the sum of the rows' Created.
	Created int64
	// Events is every event received (including excluded ones).
	Events int64
	// Excluded events matched an exclude prefix or no root.
	Excluded int64
	// MustScan counts events flagged must-scan-subdirs or user/kernel dropped
	// whose path covers the watched, non-excluded tree: FSEvents lost per-file
	// detail there, so Created is a lower bound.
	MustScan int64
	// MustScanIgnored counts loss-flagged events entirely inside an excluded
	// path: what was lost would not have been counted, so they do not make the
	// interval a lower bound.
	MustScanIgnored int64
	// UserDropped and KernelDropped count events carrying those FSEvents flags
	// (in or out of scope): user-dropped means this client fell behind,
	// kernel-dropped means the kernel's queue overflowed for every client.
	UserDropped   int64
	KernelDropped int64
	// LossPaths are up to maxLossPaths example paths of in-scope loss-flagged
	// events, for the log only (not stored).
	LossPaths []string
	// QueueDropped counts events stalewatch dropped because its queue was full.
	QueueDropped int64
	// Truncated is true when MaxKeys was hit and new keys went to OtherBucket.
	// Attribution is coarser; Created is still exact.
	Truncated bool
	// LowerBound is true when QueueDropped > 0 or MustScan > 0: events were lost,
	// so Created (and the rows) are a lower bound.
	LowerBound bool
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
	created    int64
	events     int64
	excluded   int64
	mustScan   int64
	mustIgnore int64
	userDrop   int64
	kernelDrop int64
	lossPaths  []string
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
	a.created, a.events, a.excluded, a.mustScan, a.dropped = 0, 0, 0, 0, 0
	a.mustIgnore, a.userDrop, a.kernelDrop = 0, 0, 0
	a.lossPaths = nil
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
		a.noteLoss(ev)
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
			key = Key{Bucket: OtherBucket}
			c, ok = a.counts[key]
		}
		if !ok {
			c = &Counts{}
			a.counts[key] = c
		}
	}
	if key.Bucket != OtherBucket && isWT {
		a.isWorktree[bucket] = true
	}
	if ev.Flags&FlagItemCreated != 0 {
		a.created++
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

// noteLoss counts one event FSEvents flagged as must-scan-subdirs or dropped.
// It makes the interval a lower bound unless the path lies entirely inside an
// excluded prefix (or outside every root without containing one). A path that
// contains a root (e.g. "/" on a kernel drop) covers the watched tree, so it
// counts.
func (a *Aggregator) noteLoss(ev Event) {
	if ev.Flags&FlagUserDropped != 0 {
		a.userDrop++
	}
	if ev.Flags&FlagKernelDropped != 0 {
		a.kernelDrop++
	}
	if !a.lossInScope(ev.Path) {
		a.mustIgnore++
		return
	}
	a.mustScan++
	if len(a.lossPaths) < maxLossPaths {
		a.lossPaths = append(a.lossPaths, ev.Path)
	}
}

// lossInScope reports whether events lost under path could include counted
// ones: path contains a root, or sits under a root and not under an exclude.
func (a *Aggregator) lossInScope(path string) bool {
	for _, r := range a.settings.Roots {
		if path == "/" || path == "" || strings.HasPrefix(r, strings.TrimSuffix(path, "/")+"/") {
			return true
		}
	}
	if a.rootOf(path) == "" {
		return false
	}
	for _, ex := range a.settings.Exclude {
		if path == ex || strings.HasPrefix(path, ex+"/") {
			return false
		}
	}
	return true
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
	iv := Interval{Start: a.start, End: end, Created: a.created, Events: a.events, Excluded: a.excluded,
		MustScan: a.mustScan, MustScanIgnored: a.mustIgnore, UserDropped: a.userDrop, KernelDropped: a.kernelDrop,
		LossPaths: a.lossPaths, QueueDropped: a.dropped, Truncated: a.keyCapHit}
	iv.LowerBound = a.dropped > 0 || a.mustScan > 0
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
