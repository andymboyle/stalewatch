// recovery.go holds the tables and queries for churn attribution and service
// bounces. Same conventions as store.go: the daemon writes (InsertChurnInterval,
// InsertChurnGap, InsertServiceOutcome), readers call the query functions. The
// schema is applied by OpenWriter after the main schema.
package store

import (
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const recoverySchema = `
-- One row per churn interval (default 5 minutes) of the daemon's churn stream.
-- overflowed=1 means the interval's counts are a lower bound: events were lost
-- (queue full, or FSEvents flagged must-scan/dropped events covering the
-- watched tree). Rows written before the created column existed also set it
-- when the distinct-key cap was hit (their totals were exact then too).
-- created is the exact total of new paths, counted apart from churn_rows; -1
-- on rows from older versions (readers then sum churn_rows). truncated=1 means
-- the distinct-key cap was hit and new keys went to the "(other)" bucket
-- (attribution coarser, totals exact). must_scan counts in-scope loss-flagged
-- events; must_scan_ignored those inside excluded paths; user_dropped and
-- kernel_dropped the events carrying those FSEvents flags. The three are -1 on
-- rows from older versions (not recorded).
CREATE TABLE IF NOT EXISTS churn_intervals (
  id                INTEGER PRIMARY KEY AUTOINCREMENT,
  started_at        INTEGER NOT NULL,
  ended_at          INTEGER NOT NULL,
  events            INTEGER NOT NULL,
  excluded          INTEGER NOT NULL,
  must_scan         INTEGER NOT NULL,
  queue_dropped     INTEGER NOT NULL,
  overflowed        INTEGER NOT NULL,
  created           INTEGER NOT NULL DEFAULT -1,
  truncated         INTEGER NOT NULL DEFAULT 0,
  must_scan_ignored INTEGER NOT NULL DEFAULT -1,
  user_dropped      INTEGER NOT NULL DEFAULT -1,
  kernel_dropped    INTEGER NOT NULL DEFAULT -1
);
CREATE INDEX IF NOT EXISTS churn_intervals_by_time ON churn_intervals(started_at);
-- Per-interval counts per (bucket, subtree). bucket is a git worktree root or a
-- top-level directory under a churn root; subtree '' means not inside a heavy
-- subtree such as node_modules.
CREATE TABLE IF NOT EXISTS churn_rows (
  interval_id   INTEGER NOT NULL,
  bucket        TEXT NOT NULL,
  is_worktree   INTEGER NOT NULL,
  subtree       TEXT NOT NULL,
  created       INTEGER NOT NULL,
  removed       INTEGER NOT NULL,
  renamed       INTEGER NOT NULL,
  modified      INTEGER NOT NULL,
  new_worktrees INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS churn_rows_by_interval ON churn_rows(interval_id);
-- Periods when the churn stream was not listening (fseventsd restarted and the
-- stream was re-opened, or opening failed). Events in a gap are not counted.
CREATE TABLE IF NOT EXISTS churn_gaps (
  started_at INTEGER NOT NULL,
  ended_at   INTEGER NOT NULL,
  reason     TEXT NOT NULL
);
-- One row per service per bounce run. run_at_ms + name is the dedupe key so the
-- interactive path's marker file can be re-read every poll.
CREATE TABLE IF NOT EXISTS service_outcomes (
  run_at_ms     INTEGER NOT NULL,
  name          TEXT NOT NULL,
  trigger       TEXT NOT NULL,
  status        TEXT NOT NULL,
  skip_reason   TEXT NOT NULL,
  exit_code     INTEGER NOT NULL,
  duration_ms   INTEGER NOT NULL,
  output_tail   TEXT NOT NULL,
  verify_status TEXT NOT NULL,
  verify_exit   INTEGER NOT NULL,
  PRIMARY KEY (run_at_ms, name)
);
`

// Meta keys for a pending (deferred) automatic restart. All three are "" when
// nothing is pending.
const (
	MetaAutoPendingSince   = "auto_restart_pending_since"
	MetaAutoPendingTrigger = "auto_restart_pending_trigger"
	MetaAutoPendingBusy    = "auto_restart_pending_busy"
)

// Meta keys describing the daemon's churn stream, rewritten every poll so
// readers (doctor) can tell whether it is listening: state is "open", "down" or
// "disabled"; since is the unix time the state began; reason explains "down".
const (
	MetaChurnStreamState  = "churn_stream_state"
	MetaChurnStreamSince  = "churn_stream_since"
	MetaChurnStreamReason = "churn_stream_reason"
)

// ---------- churn ----------

// ChurnInterval is a row of churn_intervals. Overflowed means the counts are a
// lower bound (the column keeps its original name). Created is the exact total
// of new paths; the daemon always sets it, and it should equal the sum of the
// rows' Created.
type ChurnInterval struct {
	StartedAt       int64
	EndedAt         int64
	Events          int64
	Excluded        int64
	MustScan        int64
	QueueDropped    int64
	Overflowed      bool
	Created         int64
	Truncated       bool
	MustScanIgnored int64
	UserDropped     int64
	KernelDropped   int64
}

// ChurnRow is a row of churn_rows.
type ChurnRow struct {
	Bucket       string `json:"bucket"`
	IsWorktree   bool   `json:"is_worktree"`
	Subtree      string `json:"subtree"`
	Created      int64  `json:"created"`
	Removed      int64  `json:"removed"`
	Renamed      int64  `json:"renamed"`
	Modified     int64  `json:"modified"`
	NewWorktrees int64  `json:"new_worktrees"`
}

// InsertChurnInterval stores one interval and its rows in a transaction.
func (s *Store) InsertChurnInterval(iv ChurnInterval, rows []ChurnRow) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return fmt.Errorf("begin churn interval: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT INTO churn_intervals(started_at, ended_at, events, excluded, must_scan, queue_dropped, overflowed,
  created, truncated, must_scan_ignored, user_dropped, kernel_dropped) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		iv.StartedAt, iv.EndedAt, iv.Events, iv.Excluded, iv.MustScan, iv.QueueDropped, boolInt(iv.Overflowed),
		iv.Created, boolInt(iv.Truncated), iv.MustScanIgnored, iv.UserDropped, iv.KernelDropped)
	if err != nil {
		return fmt.Errorf("insert churn interval: %w", err)
	}
	id, _ := res.LastInsertId()
	for _, r := range rows {
		if _, err := tx.Exec(`INSERT INTO churn_rows(interval_id, bucket, is_worktree, subtree, created, removed, renamed, modified, new_worktrees) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, r.Bucket, boolInt(r.IsWorktree), r.Subtree, r.Created, r.Removed, r.Renamed, r.Modified, r.NewWorktrees); err != nil {
			return fmt.Errorf("insert churn row: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit churn interval: %w", err)
	}
	return nil
}

// InsertChurnGap records a period the churn stream was not listening.
func (s *Store) InsertChurnGap(startedAt, endedAt int64, reason string) error {
	if _, err := s.DB.Exec(`INSERT INTO churn_gaps(started_at, ended_at, reason) VALUES(?, ?, ?)`, startedAt, endedAt, reason); err != nil {
		return fmt.Errorf("insert churn gap: %w", err)
	}
	return nil
}

// ChurnSummary is the whole-stream view of intervals in a window.
// OverflowedIntervals counts intervals whose counts are a lower bound.
// TruncatedIntervals counts intervals whose attribution was folded into
// "(other)" (totals exact). The ignored/user/kernel sums cover only intervals
// that recorded them (written by this version or later).
type ChurnSummary struct {
	Intervals           int   `json:"intervals"`
	OverflowedIntervals int   `json:"overflowed_intervals"`
	TruncatedIntervals  int   `json:"truncated_intervals"`
	CoveredSeconds      int64 `json:"covered_seconds"`
	FirstAt             int64 `json:"first_interval_start_unix"`
	LastAt              int64 `json:"last_interval_end_unix"`
	Events              int64 `json:"events"`
	Excluded            int64 `json:"excluded_events"`
	MustScan            int64 `json:"must_scan_events"`
	MustScanIgnored     int64 `json:"must_scan_ignored_events"`
	UserDropped         int64 `json:"user_dropped_events"`
	KernelDropped       int64 `json:"kernel_dropped_events"`
	QueueDropped        int64 `json:"queue_dropped_events"`
}

// churnLossColumns are the churn_intervals columns added together with the
// exact created total. A reader may open a database the daemon has not
// migrated yet; then they are read as their defaults instead.
var churnLossColumns = []string{"created", "truncated", "must_scan_ignored", "user_dropped", "kernel_dropped"}

// churnColumnExprs maps each churnLossColumns name to itself when the database
// has the columns, else to its default literal.
func (s *Store) churnColumnExprs() (map[string]string, error) {
	ok, err := hasColumn(s.DB, "churn_intervals", "created")
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, c := range churnLossColumns {
		out[c] = c
		if !ok {
			out[c] = "-1"
			if c == "truncated" {
				out[c] = "0"
			}
		}
	}
	return out, nil
}

// ChurnSummarySince sums interval headers starting at or after since.
func (s *Store) ChurnSummarySince(since int64) (ChurnSummary, error) {
	var c ChurnSummary
	var first, last sql.NullInt64
	col, err := s.churnColumnExprs()
	if err != nil {
		return c, err
	}
	err = s.DB.QueryRow(`SELECT COUNT(*), COALESCE(SUM(overflowed), 0), COALESCE(SUM(`+col["truncated"]+`), 0), COALESCE(SUM(ended_at - started_at), 0), MIN(started_at), MAX(ended_at),
COALESCE(SUM(events), 0), COALESCE(SUM(excluded), 0), COALESCE(SUM(must_scan), 0),
COALESCE(SUM(MAX(`+col["must_scan_ignored"]+`, 0)), 0), COALESCE(SUM(MAX(`+col["user_dropped"]+`, 0)), 0), COALESCE(SUM(MAX(`+col["kernel_dropped"]+`, 0)), 0),
COALESCE(SUM(queue_dropped), 0)
FROM churn_intervals WHERE started_at >= ?`, since).
		Scan(&c.Intervals, &c.OverflowedIntervals, &c.TruncatedIntervals, &c.CoveredSeconds, &first, &last, &c.Events, &c.Excluded, &c.MustScan,
			&c.MustScanIgnored, &c.UserDropped, &c.KernelDropped, &c.QueueDropped)
	if err != nil {
		return c, fmt.Errorf("churn summary: %w", err)
	}
	c.FirstAt, c.LastAt = first.Int64, last.Int64
	return c, nil
}

// ChurnRowsSince sums rows per (bucket, subtree) over intervals starting at or
// after since, largest creation count first.
func (s *Store) ChurnRowsSince(since int64) ([]ChurnRow, error) {
	rows, err := s.DB.Query(`SELECT r.bucket, MAX(r.is_worktree), r.subtree, SUM(r.created), SUM(r.removed), SUM(r.renamed), SUM(r.modified), SUM(r.new_worktrees)
FROM churn_rows r JOIN churn_intervals i ON i.id = r.interval_id WHERE i.started_at >= ?
GROUP BY r.bucket, r.subtree ORDER BY SUM(r.created) DESC, r.bucket, r.subtree`, since)
	if err != nil {
		return nil, fmt.Errorf("churn rows: %w", err)
	}
	defer rows.Close()
	var out []ChurnRow
	for rows.Next() {
		var r ChurnRow
		var wt int
		if err := rows.Scan(&r.Bucket, &wt, &r.Subtree, &r.Created, &r.Removed, &r.Renamed, &r.Modified, &r.NewWorktrees); err != nil {
			return nil, fmt.Errorf("scan churn row: %w", err)
		}
		r.IsWorktree = wt == 1
		out = append(out, r)
	}
	return out, rows.Err()
}

// ChurnGap is a row of churn_gaps.
type ChurnGap struct {
	StartedAt int64  `json:"started_at_unix"`
	EndedAt   int64  `json:"ended_at_unix"`
	Reason    string `json:"reason"`
}

// ChurnGapsSince returns gaps ending at or after since, oldest first.
func (s *Store) ChurnGapsSince(since int64) ([]ChurnGap, error) {
	rows, err := s.DB.Query(`SELECT started_at, ended_at, reason FROM churn_gaps WHERE ended_at >= ? ORDER BY started_at`, since)
	if err != nil {
		return nil, fmt.Errorf("churn gaps: %w", err)
	}
	defer rows.Close()
	out := []ChurnGap{}
	for rows.Next() {
		var g ChurnGap
		if err := rows.Scan(&g.StartedAt, &g.EndedAt, &g.Reason); err != nil {
			return nil, fmt.Errorf("scan churn gap: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// MemoryRange returns the first and last memory samples taken in [since, now]
// for one instance, or nils.
func (s *Store) MemoryRange(instanceID, since int64) (*MemorySample, *MemorySample, error) {
	first, err := s.FirstMemorySampleSince(instanceID, since)
	if err != nil || first == nil {
		return nil, nil, err
	}
	last, err := s.LatestMemorySample(instanceID)
	if err != nil {
		return nil, nil, err
	}
	return first, last, nil
}

// ---------- service outcomes ----------

// ServiceOutcome is a row of service_outcomes and the marker-file line format.
type ServiceOutcome struct {
	RunAtMs      int64  `json:"run_at_unix_ms"`
	Name         string `json:"name"`
	Trigger      string `json:"trigger"` // manual | auto | bounce_command
	Status       string `json:"status"`  // ok | failed | verify_failed | skipped
	SkipReason   string `json:"skip_reason"`
	ExitCode     int    `json:"exit_code"`
	DurationMs   int64  `json:"duration_ms"`
	OutputTail   string `json:"output_tail"`
	VerifyStatus string `json:"verify_status"` // "" (no verify) | ok | failed | not_run
	VerifyExit   int    `json:"verify_exit"`
}

// InsertServiceOutcome stores an outcome; returns false when already stored.
func (s *Store) InsertServiceOutcome(o ServiceOutcome) (bool, error) {
	res, err := s.DB.Exec(`INSERT OR IGNORE INTO service_outcomes(run_at_ms, name, trigger, status, skip_reason, exit_code, duration_ms, output_tail, verify_status, verify_exit) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		o.RunAtMs, o.Name, o.Trigger, o.Status, o.SkipReason, o.ExitCode, o.DurationMs, o.OutputTail, o.VerifyStatus, o.VerifyExit)
	if err != nil {
		return false, fmt.Errorf("insert service outcome %s: %w", o.Name, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// LatestServiceOutcome returns the newest outcome for a service, or nil.
func (s *Store) LatestServiceOutcome(name string) (*ServiceOutcome, error) {
	var o ServiceOutcome
	err := s.DB.QueryRow(`SELECT run_at_ms, name, trigger, status, skip_reason, exit_code, duration_ms, output_tail, verify_status, verify_exit FROM service_outcomes WHERE name = ? ORDER BY run_at_ms DESC LIMIT 1`, name).
		Scan(&o.RunAtMs, &o.Name, &o.Trigger, &o.Status, &o.SkipReason, &o.ExitCode, &o.DurationMs, &o.OutputTail, &o.VerifyStatus, &o.VerifyExit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("latest service outcome %s: %w", name, err)
	}
	return &o, nil
}

// pruneRecovery deletes churn and service rows older than cutoff.
func (s *Store) pruneRecovery(cutoff time.Time) error {
	c := cutoff.Unix()
	stmts := []struct {
		q   string
		arg int64
	}{
		{`DELETE FROM churn_rows WHERE interval_id IN (SELECT id FROM churn_intervals WHERE started_at < ?)`, c},
		{`DELETE FROM churn_intervals WHERE started_at < ?`, c},
		{`DELETE FROM churn_gaps WHERE ended_at < ?`, c},
		{`DELETE FROM service_outcomes WHERE run_at_ms < ?`, c * 1000},
	}
	for _, st := range stmts {
		if _, err := s.DB.Exec(st.q, st.arg); err != nil {
			return fmt.Errorf("prune (%s): %w", st.q, err)
		}
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
