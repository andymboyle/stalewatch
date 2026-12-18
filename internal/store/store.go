// Package store owns the SQLite schema and every query stalewatch runs.
//
// Data flow: the daemon is the only writer (OpenWriter); every other command opens
// the database read-only (OpenReader) and fails with ErrNoDatabase when the daemon
// has never run. The database uses WAL so readers never block the writer.
//
// Time columns are unix seconds (INTEGER) except log-record timestamps, which keep
// milliseconds because they are the dedupe key for records re-read by overlapping
// `log show` windows.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// ErrNoDatabase means the daemon has not created the database yet.
var ErrNoDatabase = errors.New("no stalewatch database yet: the daemon is not installed or has not run its first poll. Next: `stalewatch install`, then `stalewatch doctor`")

const schema = `
CREATE TABLE IF NOT EXISTS meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
);
-- One row per observed fseventsd process. A new row after the first is a restart.
-- restart_source: '' for the first instance stalewatch ever saw; 'external' when the
-- daemon noticed a new pid it did not cause; 'manual' when a restart marker from
-- 'stalewatch restart' matches; 'auto' when the daemon's unattended restart caused it.
-- restart_reason: free text, e.g. the auto-restart trigger.
CREATE TABLE IF NOT EXISTS instances (
  id             INTEGER PRIMARY KEY AUTOINCREMENT,
  pid            INTEGER NOT NULL,
  started_at     INTEGER NOT NULL,
  first_seen     INTEGER NOT NULL,
  last_seen      INTEGER NOT NULL,
  restart_source TEXT NOT NULL DEFAULT '',
  restart_reason TEXT NOT NULL DEFAULT '',
  UNIQUE(pid, started_at)
);
CREATE TABLE IF NOT EXISTS memory_samples (
  sampled_at       INTEGER NOT NULL,
  instance_id      INTEGER NOT NULL,
  footprint_bytes  INTEGER NOT NULL,
  compressed_bytes INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS memory_samples_by_time ON memory_samples(sampled_at);
CREATE TABLE IF NOT EXISTS global_states (
  logged_at_ms       INTEGER NOT NULL,
  daemon_pid         INTEGER NOT NULL,
  num_clients        INTEGER NOT NULL,
  string_table_count INTEGER NOT NULL,
  curr_event_id      INTEGER NOT NULL,
  PRIMARY KEY (logged_at_ms, daemon_pid)
);
-- client_count is how many clients the record listed; num_clients is the
-- num_clients of the global_state embedded in the same record (-1 when the
-- record had none, or was stored before this column existed). The dump is
-- complete when the two are equal.
CREATE TABLE IF NOT EXISTS client_dumps (
  id           INTEGER PRIMARY KEY AUTOINCREMENT,
  logged_at_ms INTEGER NOT NULL,
  daemon_pid   INTEGER NOT NULL,
  client_count INTEGER NOT NULL,
  num_clients  INTEGER NOT NULL DEFAULT -1,
  UNIQUE(logged_at_ms, daemon_pid)
);
CREATE TABLE IF NOT EXISTS client_rows (
  dump_id         INTEGER NOT NULL,
  client_pid      INTEGER NOT NULL,
  client_name     TEXT NOT NULL,
  client_uid      INTEGER NOT NULL,
  client_flags    INTEGER NOT NULL,
  paths_json      TEXT NOT NULL,
  exclusion_count INTEGER NOT NULL,
  num_events      INTEGER NOT NULL,
  max_events      INTEGER NOT NULL,
  allocated_bytes INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS client_rows_by_dump ON client_rows(dump_id);
-- Tracked user processes, keyed by (pid, started_at) so pid reuse is not confused.
-- reason: 'name' (matched a configured pattern) or 'client_state' (named in a dump).
CREATE TABLE IF NOT EXISTS processes (
  pid        INTEGER NOT NULL,
  started_at INTEGER NOT NULL,
  ppid       INTEGER NOT NULL,
  name       TEXT NOT NULL,
  exe        TEXT NOT NULL,
  cmdline    TEXT NOT NULL,
  cwd        TEXT NOT NULL,
  worktree   TEXT NOT NULL,
  tty        TEXT NOT NULL,
  reason     TEXT NOT NULL,
  first_seen INTEGER NOT NULL,
  last_seen  INTEGER NOT NULL,
  PRIMARY KEY (pid, started_at)
);
CREATE INDEX IF NOT EXISTS processes_by_last_seen ON processes(last_seen);
-- Watcher-thread evidence per tracked process (internal/evidence), written by
-- the daemon for processes of a deaf-classed runtime that started before the
-- current fseventsd. checked_at is 0 until a detection ran; method is
-- 'libproc' (found by thread name) or 'sample'. watcher_tids is a
-- comma-separated list of thread ids; max_tid the largest thread id at the
-- check. sampled_at/sample_ms/sample_cpu_ms/sample_error describe the last
-- sample run (sampled_at 0: never sampled). cpu_baseline_json maps thread id to
-- CPU ns, taken under the fseventsd instance started at cpu_instance_started_at;
-- cpu_rose_at is when a watcher thread was first seen above it (0: not seen).
CREATE TABLE IF NOT EXISTS process_evidence (
  pid                     INTEGER NOT NULL,
  started_at              INTEGER NOT NULL,
  checked_at              INTEGER NOT NULL DEFAULT 0,
  method                  TEXT NOT NULL DEFAULT '',
  has_watcher             INTEGER NOT NULL DEFAULT 0,
  watcher_tids            TEXT NOT NULL DEFAULT '',
  watcher_kind            TEXT NOT NULL DEFAULT '',
  max_tid                 INTEGER NOT NULL DEFAULT 0,
  sampled_at              INTEGER NOT NULL DEFAULT 0,
  sample_ms               INTEGER NOT NULL DEFAULT 0,
  sample_cpu_ms           INTEGER NOT NULL DEFAULT 0,
  sample_error            TEXT NOT NULL DEFAULT '',
  cpu_instance_started_at INTEGER NOT NULL DEFAULT 0,
  cpu_baseline_json       TEXT NOT NULL DEFAULT '{}',
  cpu_baseline_at         INTEGER NOT NULL DEFAULT 0,
  cpu_rose_at             INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (pid, started_at)
);
-- "event table has grown too large" warnings from fseventsd, deduped by log time.
CREATE TABLE IF NOT EXISTS table_too_large (
  logged_at_ms INTEGER NOT NULL,
  daemon_pid   INTEGER NOT NULL,
  message      TEXT NOT NULL,
  PRIMARY KEY (logged_at_ms, daemon_pid)
);
-- Long-lived canary FSEvents streams the daemon opened. reason: 'daemon_start' or
-- 'reopened_deaf'. closed_at is 0 while open; a daemon that starts closes any rows
-- its predecessor left open.
CREATE TABLE IF NOT EXISTS canary_streams (
  id                   INTEGER PRIMARY KEY AUTOINCREMENT,
  opened_at            INTEGER NOT NULL,
  fseventsd_pid        INTEGER NOT NULL,
  fseventsd_started_at INTEGER NOT NULL,
  reason               TEXT NOT NULL,
  closed_at            INTEGER NOT NULL DEFAULT 0
);
-- Delivery probe results. kind: 'fresh' or 'canary'; latency_ms -1 when no event
-- arrived; canary_id is 0 for fresh probes.
CREATE TABLE IF NOT EXISTS probes (
  probed_at     INTEGER NOT NULL,
  kind          TEXT NOT NULL,
  ok            INTEGER NOT NULL,
  latency_ms    INTEGER NOT NULL,
  fseventsd_pid INTEGER NOT NULL,
  canary_id     INTEGER NOT NULL DEFAULT 0,
  detail        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS probes_by_kind_time ON probes(kind, probed_at);
-- One notification per (fseventsd instance, kind) at most.
CREATE TABLE IF NOT EXISTS alerts (
  instance_id INTEGER NOT NULL,
  kind        TEXT NOT NULL,
  sent_at     INTEGER NOT NULL,
  detail      TEXT NOT NULL,
  PRIMARY KEY (instance_id, kind)
);
`

// Store wraps one database handle.
type Store struct {
	DB *sql.DB
}

// OpenWriter opens (creating if needed) the database for the daemon.
func OpenWriter(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("create data dir: %w", err)
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply schema to %s: %w", path, err)
	}
	if _, err := db.Exec(recoverySchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply recovery schema to %s: %w", path, err)
	}
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate %s: %w", path, err)
	}
	return &Store{DB: db}, nil
}

// requiredColumns are columns added to existing tables after their first
// release: migrate adds them, SchemaProblems reports them missing. Each entry
// is table, column, and the column definition used by ALTER TABLE.
var requiredColumns = [][3]string{
	{"instances", "restart_reason", "TEXT NOT NULL DEFAULT ''"},
	{"client_dumps", "num_clients", "INTEGER NOT NULL DEFAULT -1"},
	{"churn_intervals", "created", "INTEGER NOT NULL DEFAULT -1"},
	{"churn_intervals", "truncated", "INTEGER NOT NULL DEFAULT 0"},
	{"churn_intervals", "must_scan_ignored", "INTEGER NOT NULL DEFAULT -1"},
	{"churn_intervals", "user_dropped", "INTEGER NOT NULL DEFAULT -1"},
	{"churn_intervals", "kernel_dropped", "INTEGER NOT NULL DEFAULT -1"},
}

// migrate upgrades databases created by earlier versions. Each step is
// idempotent: add every requiredColumns column that is missing (new tables
// come from the CREATE TABLE IF NOT EXISTS schema), then rename the old
// restart_source values to the manual/auto/external vocabulary.
func migrate(db *sql.DB) error {
	for _, c := range requiredColumns {
		ok, err := hasColumn(db, c[0], c[1])
		if err != nil {
			return err
		}
		if !ok {
			if _, err := db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, c[0], c[1], c[2])); err != nil {
				return fmt.Errorf("add %s.%s: %w", c[0], c[1], err)
			}
		}
	}
	if _, err := db.Exec(`UPDATE instances SET restart_source = 'external' WHERE restart_source = 'observed'`); err != nil {
		return fmt.Errorf("rename observed source: %w", err)
	}
	if _, err := db.Exec(`UPDATE instances SET restart_source = 'manual' WHERE restart_source = 'stalewatch restart'`); err != nil {
		return fmt.Errorf("rename manual source: %w", err)
	}
	return nil
}

// hasColumn reports whether table has column (false when the table is missing).
func hasColumn(db *sql.DB, table, column string) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info(?) WHERE name = ?`, table, column).Scan(&n); err != nil {
		return false, fmt.Errorf("inspect %s: %w", table, err)
	}
	return n > 0, nil
}

// OpenReader opens an existing database read-only.
func OpenReader(path string) (*Store, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoDatabase
	}
	dsn := "file:" + path + "?mode=ro&_pragma=busy_timeout(5000)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s read-only: %w", path, err)
	}
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open %s read-only: %w", path, err)
	}
	return &Store{DB: db}, nil
}

// SchemaProblems lists what an older or damaged database lacks compared with
// this binary: every table named in the schema constant must exist, and so must
// every requiredColumns column added by migrate. It is read-only; the
// daemon fixes a stale schema itself on its next start (OpenWriter).
func (s *Store) SchemaProblems() ([]string, error) {
	have := map[string]bool{}
	rows, err := s.DB.Query(`SELECT name FROM sqlite_master WHERE type = 'table'`)
	if err != nil {
		return nil, fmt.Errorf("list tables: %w", err)
	}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return nil, fmt.Errorf("list tables: %w", err)
		}
		have[name] = true
	}
	rows.Close()
	var problems []string
	for _, line := range strings.Split(schema, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimSpace(line), "CREATE TABLE IF NOT EXISTS ")
		if !ok {
			continue
		}
		name := strings.Fields(rest)[0]
		if !have[name] {
			problems = append(problems, "missing table "+name)
		}
	}
	for _, c := range requiredColumns {
		if !have[c[0]] {
			continue
		}
		ok, err := hasColumn(s.DB, c[0], c[1])
		if err != nil {
			return nil, err
		}
		if !ok {
			problems = append(problems, "missing column "+c[0]+"."+c[1])
		}
	}
	return problems, nil
}

// Close releases the handle.
func (s *Store) Close() error { return s.DB.Close() }

// ---------- meta ----------

// Meta keys written by the daemon and read by reports.
const (
	MetaLastPollAt       = "last_poll_at"
	MetaLastPollMs       = "last_poll_duration_ms"
	MetaLastLogQueryAt   = "last_log_query_at"
	MetaLastLogQueryMs   = "last_log_query_duration_ms"
	MetaLastMemoryAt     = "last_memory_sample_at"
	MetaDaemonPID        = "daemon_pid"
	MetaDaemonStartedAt  = "daemon_started_at"
	MetaLastProcScanSize = "last_process_scan_tracked"
	// MetaLastAutoRestartAttemptAt is when the daemon last ran (or tried to run)
	// an unattended restart; auto_restart.min_interval_seconds counts from it.
	MetaLastAutoRestartAttemptAt = "last_auto_restart_attempt_at"
	// MetaDaemonConfig is the JSON of the config the daemon is running with: the
	// file when it was valid at daemon start, else the previous MetaDaemonConfig,
	// else the defaults. It is the fallback when config.json becomes invalid.
	MetaDaemonConfig = "daemon_config"
	// MetaConfigError is "" while config.json is valid, else the validation
	// error the daemon saw on its latest poll.
	MetaConfigError = "config_error"
)

// SetMeta stores a string value.
func (s *Store) SetMeta(key, value string) error {
	_, err := s.DB.Exec(`INSERT INTO meta(key, value) VALUES(?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("set meta %s: %w", key, err)
	}
	return nil
}

// GetMeta returns "" when the key is absent.
func (s *Store) GetMeta(key string) (string, error) {
	var v string
	err := s.DB.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("get meta %s: %w", key, err)
	}
	return v, nil
}

// ---------- instances ----------

// Instance is a row of the instances table.
type Instance struct {
	ID            int64  `json:"id"`
	PID           int    `json:"pid"`
	StartedAt     int64  `json:"started_at_unix"`
	FirstSeen     int64  `json:"first_seen_unix"`
	LastSeen      int64  `json:"last_seen_unix"`
	RestartSource string `json:"restart_source"`
	RestartReason string `json:"restart_reason"`
}

// Restart sources stored in instances.restart_source.
const (
	SourceExternal = "external"
	SourceManual   = "manual"
	SourceAuto     = "auto"
)

// RecordInstance upserts the current fseventsd instance. It returns the row and
// isRestart=true when this is a new instance and an earlier instance exists.
func (s *Store) RecordInstance(pid int, startedAt, now int64) (Instance, bool, error) {
	var inst Instance
	err := s.DB.QueryRow(`SELECT id, pid, started_at, first_seen, last_seen, restart_source, restart_reason FROM instances WHERE pid = ? AND started_at = ?`, pid, startedAt).
		Scan(&inst.ID, &inst.PID, &inst.StartedAt, &inst.FirstSeen, &inst.LastSeen, &inst.RestartSource, &inst.RestartReason)
	if err == nil {
		if _, err := s.DB.Exec(`UPDATE instances SET last_seen = ? WHERE id = ?`, now, inst.ID); err != nil {
			return inst, false, fmt.Errorf("update instance last_seen: %w", err)
		}
		inst.LastSeen = now
		return inst, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return inst, false, fmt.Errorf("look up instance: %w", err)
	}
	var prior int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM instances`).Scan(&prior); err != nil {
		return inst, false, fmt.Errorf("count instances: %w", err)
	}
	source := ""
	if prior > 0 {
		source = SourceExternal
	}
	res, err := s.DB.Exec(`INSERT INTO instances(pid, started_at, first_seen, last_seen, restart_source) VALUES(?, ?, ?, ?, ?)`, pid, startedAt, now, now, source)
	if err != nil {
		return inst, false, fmt.Errorf("insert instance: %w", err)
	}
	id, _ := res.LastInsertId()
	return Instance{ID: id, PID: pid, StartedAt: startedAt, FirstSeen: now, LastSeen: now, RestartSource: source}, prior > 0, nil
}

// MarkRestartSource labels a restart instance with its cause (SourceManual or
// SourceAuto) and reason. The first instance ever seen (source ”) is left alone.
// Idempotent.
func (s *Store) MarkRestartSource(pid int, startedAt int64, source, reason string) error {
	_, err := s.DB.Exec(`UPDATE instances SET restart_source = ?, restart_reason = ? WHERE pid = ? AND started_at = ? AND restart_source != ''`, source, reason, pid, startedAt)
	if err != nil {
		return fmt.Errorf("mark restart source: %w", err)
	}
	return nil
}

// LatestInstance returns the most recently started instance, or nil.
func (s *Store) LatestInstance() (*Instance, error) {
	list, err := s.Instances()
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[len(list)-1], nil
}

// Instances returns every instance, oldest first.
func (s *Store) Instances() ([]Instance, error) {
	rows, err := s.DB.Query(`SELECT id, pid, started_at, first_seen, last_seen, restart_source, restart_reason FROM instances ORDER BY started_at, id`)
	if err != nil {
		return nil, fmt.Errorf("list instances: %w", err)
	}
	defer rows.Close()
	var out []Instance
	for rows.Next() {
		var i Instance
		if err := rows.Scan(&i.ID, &i.PID, &i.StartedAt, &i.FirstSeen, &i.LastSeen, &i.RestartSource, &i.RestartReason); err != nil {
			return nil, fmt.Errorf("scan instance: %w", err)
		}
		out = append(out, i)
	}
	return out, rows.Err()
}

// ---------- memory ----------

// MemorySample is a row of memory_samples.
type MemorySample struct {
	SampledAt       int64 `json:"sampled_at_unix"`
	InstanceID      int64 `json:"instance_id"`
	FootprintBytes  int64 `json:"footprint_bytes"`
	CompressedBytes int64 `json:"compressed_bytes"`
}

// InsertMemorySample appends one sample.
func (s *Store) InsertMemorySample(m MemorySample) error {
	_, err := s.DB.Exec(`INSERT INTO memory_samples(sampled_at, instance_id, footprint_bytes, compressed_bytes) VALUES(?, ?, ?, ?)`,
		m.SampledAt, m.InstanceID, m.FootprintBytes, m.CompressedBytes)
	if err != nil {
		return fmt.Errorf("insert memory sample: %w", err)
	}
	return nil
}

// LatestMemorySample returns the newest sample for the instance, or nil.
func (s *Store) LatestMemorySample(instanceID int64) (*MemorySample, error) {
	return s.oneSample(`SELECT sampled_at, instance_id, footprint_bytes, compressed_bytes FROM memory_samples WHERE instance_id = ? ORDER BY sampled_at DESC LIMIT 1`, instanceID)
}

// FirstMemorySampleSince returns the oldest sample of the instance at or after since.
func (s *Store) FirstMemorySampleSince(instanceID, since int64) (*MemorySample, error) {
	return s.oneSample(`SELECT sampled_at, instance_id, footprint_bytes, compressed_bytes FROM memory_samples WHERE instance_id = ? AND sampled_at >= ? ORDER BY sampled_at ASC LIMIT 1`, instanceID, since)
}

func (s *Store) oneSample(query string, args ...any) (*MemorySample, error) {
	var m MemorySample
	err := s.DB.QueryRow(query, args...).Scan(&m.SampledAt, &m.InstanceID, &m.FootprintBytes, &m.CompressedBytes)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("query memory sample: %w", err)
	}
	return &m, nil
}

// HourlyMemory is the peak footprint per hour bucket.
type HourlyMemory struct {
	HourStart     int64 `json:"hour_start_unix"`
	PeakFootprint int64 `json:"peak_footprint_bytes"`
	Samples       int   `json:"samples"`
}

// MemoryByHour returns hourly peaks since the given time, oldest first.
func (s *Store) MemoryByHour(since int64) ([]HourlyMemory, error) {
	rows, err := s.DB.Query(`SELECT (sampled_at / 3600) * 3600 AS h, MAX(footprint_bytes), COUNT(*) FROM memory_samples WHERE sampled_at >= ? GROUP BY h ORDER BY h`, since)
	if err != nil {
		return nil, fmt.Errorf("memory by hour: %w", err)
	}
	defer rows.Close()
	var out []HourlyMemory
	for rows.Next() {
		var h HourlyMemory
		if err := rows.Scan(&h.HourStart, &h.PeakFootprint, &h.Samples); err != nil {
			return nil, fmt.Errorf("scan hourly memory: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// ---------- log state records ----------

// GlobalState is a row of global_states.
type GlobalState struct {
	LoggedAtMs       int64 `json:"logged_at_unix_ms"`
	DaemonPID        int   `json:"daemon_pid"`
	NumClients       int64 `json:"num_clients"`
	StringTableCount int64 `json:"string_table_count"`
	CurrEventID      int64 `json:"curr_event_id"`
}

// InsertGlobalState stores a record; returns false when it was already stored.
func (s *Store) InsertGlobalState(g GlobalState) (bool, error) {
	res, err := s.DB.Exec(`INSERT OR IGNORE INTO global_states(logged_at_ms, daemon_pid, num_clients, string_table_count, curr_event_id) VALUES(?, ?, ?, ?, ?)`,
		g.LoggedAtMs, g.DaemonPID, g.NumClients, g.StringTableCount, g.CurrEventID)
	if err != nil {
		return false, fmt.Errorf("insert global state: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// LatestGlobalState returns the newest record, or nil.
func (s *Store) LatestGlobalState() (*GlobalState, error) {
	list, err := s.globalStates(`SELECT logged_at_ms, daemon_pid, num_clients, string_table_count, curr_event_id FROM global_states ORDER BY logged_at_ms DESC LIMIT 1`)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	return &list[0], nil
}

// GlobalStatesSince returns records logged at or after sinceMs, oldest first.
func (s *Store) GlobalStatesSince(sinceMs int64) ([]GlobalState, error) {
	return s.globalStates(`SELECT logged_at_ms, daemon_pid, num_clients, string_table_count, curr_event_id FROM global_states WHERE logged_at_ms >= ? ORDER BY logged_at_ms`, sinceMs)
}

func (s *Store) globalStates(query string, args ...any) ([]GlobalState, error) {
	rows, err := s.DB.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query global states: %w", err)
	}
	defer rows.Close()
	var out []GlobalState
	for rows.Next() {
		var g GlobalState
		if err := rows.Scan(&g.LoggedAtMs, &g.DaemonPID, &g.NumClients, &g.StringTableCount, &g.CurrEventID); err != nil {
			return nil, fmt.Errorf("scan global state: %w", err)
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// ClientDump is a row of client_dumps.
type ClientDump struct {
	ID          int64 `json:"-"`
	LoggedAtMs  int64 `json:"logged_at_unix_ms"`
	DaemonPID   int   `json:"daemon_pid"`
	ClientCount int   `json:"client_count"`
	// NumClients is the num_clients fseventsd embedded in the same record, -1
	// when unknown. ClientCount == NumClients means the dump is complete.
	NumClients int64 `json:"num_clients"`
}

// ClientRow is a row of client_rows.
type ClientRow struct {
	PID            int      `json:"pid"`
	Name           string   `json:"name"`
	UID            int      `json:"uid"`
	Flags          int64    `json:"flags"`
	Paths          []string `json:"paths"`
	ExclusionCount int      `json:"exclusion_count"`
	NumEvents      int64    `json:"num_events"`
	MaxEvents      int64    `json:"max_events"`
	AllocatedBytes int64    `json:"allocated_bytes"`
}

// InsertClientDump stores a dump with its rows in one transaction; returns false
// when the dump was already stored. client_count is len(rows); num_clients is
// d.NumClients.
func (s *Store) InsertClientDump(d ClientDump, rows []ClientRow) (bool, error) {
	tx, err := s.DB.Begin()
	if err != nil {
		return false, fmt.Errorf("begin client dump: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT OR IGNORE INTO client_dumps(logged_at_ms, daemon_pid, client_count, num_clients) VALUES(?, ?, ?, ?)`, d.LoggedAtMs, d.DaemonPID, len(rows), d.NumClients)
	if err != nil {
		return false, fmt.Errorf("insert client dump: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return false, nil
	}
	dumpID, _ := res.LastInsertId()
	for _, r := range rows {
		paths, _ := json.Marshal(r.Paths)
		if _, err := tx.Exec(`INSERT INTO client_rows(dump_id, client_pid, client_name, client_uid, client_flags, paths_json, exclusion_count, num_events, max_events, allocated_bytes) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			dumpID, r.PID, r.Name, r.UID, r.Flags, string(paths), r.ExclusionCount, r.NumEvents, r.MaxEvents, r.AllocatedBytes); err != nil {
			return false, fmt.Errorf("insert client row: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit client dump: %w", err)
	}
	return true, nil
}

// LatestClientDump returns the newest dump and its rows (largest allocation first),
// or nil when no dump has been seen.
func (s *Store) LatestClientDump() (*ClientDump, []ClientRow, error) {
	// num_clients is read only when the column exists: a reader may open a
	// database the daemon has not migrated yet.
	numClients := "-1"
	if ok, err := hasColumn(s.DB, "client_dumps", "num_clients"); err != nil {
		return nil, nil, err
	} else if ok {
		numClients = "num_clients"
	}
	var d ClientDump
	err := s.DB.QueryRow(`SELECT id, logged_at_ms, daemon_pid, client_count, `+numClients+` FROM client_dumps ORDER BY logged_at_ms DESC LIMIT 1`).
		Scan(&d.ID, &d.LoggedAtMs, &d.DaemonPID, &d.ClientCount, &d.NumClients)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("latest client dump: %w", err)
	}
	rows, err := s.DB.Query(`SELECT client_pid, client_name, client_uid, client_flags, paths_json, exclusion_count, num_events, max_events, allocated_bytes FROM client_rows WHERE dump_id = ? ORDER BY allocated_bytes DESC, num_events DESC, client_pid`, d.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("client rows: %w", err)
	}
	defer rows.Close()
	var out []ClientRow
	for rows.Next() {
		var r ClientRow
		var paths string
		if err := rows.Scan(&r.PID, &r.Name, &r.UID, &r.Flags, &paths, &r.ExclusionCount, &r.NumEvents, &r.MaxEvents, &r.AllocatedBytes); err != nil {
			return nil, nil, fmt.Errorf("scan client row: %w", err)
		}
		if err := json.Unmarshal([]byte(paths), &r.Paths); err != nil {
			return nil, nil, fmt.Errorf("decode client paths: %w", err)
		}
		out = append(out, r)
	}
	return &d, out, rows.Err()
}

// ClientPIDsLoggedBy returns, for every client pid named in a client dump logged
// by fseventsd pid daemonPID at or after sinceMs, the latest such log time (ms).
func (s *Store) ClientPIDsLoggedBy(daemonPID int, sinceMs int64) (map[int]int64, error) {
	rows, err := s.DB.Query(`SELECT r.client_pid, MAX(d.logged_at_ms) FROM client_rows r JOIN client_dumps d ON d.id = r.dump_id
WHERE d.daemon_pid = ? AND d.logged_at_ms >= ? GROUP BY r.client_pid`, daemonPID, sinceMs)
	if err != nil {
		return nil, fmt.Errorf("client pids logged by %d: %w", daemonPID, err)
	}
	defer rows.Close()
	out := map[int]int64{}
	for rows.Next() {
		var pid int
		var ms int64
		if err := rows.Scan(&pid, &ms); err != nil {
			return nil, fmt.Errorf("scan client pid: %w", err)
		}
		out[pid] = ms
	}
	return out, rows.Err()
}

// LogDaemonPIDs summarises which fseventsd pids appear in stored state records;
// a change of pid between records is evidence of a restart stalewatch did not witness.
type LogDaemonPID struct {
	DaemonPID   int   `json:"daemon_pid"`
	FirstSeenMs int64 `json:"first_record_unix_ms"`
	LastSeenMs  int64 `json:"last_record_unix_ms"`
	Records     int   `json:"records"`
}

// LogDaemonPIDs returns one row per fseventsd pid seen in state records, oldest first.
func (s *Store) LogDaemonPIDs() ([]LogDaemonPID, error) {
	rows, err := s.DB.Query(`
SELECT daemon_pid, MIN(t), MAX(t), COUNT(*) FROM (
  SELECT daemon_pid, logged_at_ms AS t FROM global_states
  UNION ALL
  SELECT daemon_pid, logged_at_ms AS t FROM client_dumps
) GROUP BY daemon_pid ORDER BY MIN(t)`)
	if err != nil {
		return nil, fmt.Errorf("log daemon pids: %w", err)
	}
	defer rows.Close()
	var out []LogDaemonPID
	for rows.Next() {
		var r LogDaemonPID
		if err := rows.Scan(&r.DaemonPID, &r.FirstSeenMs, &r.LastSeenMs, &r.Records); err != nil {
			return nil, fmt.Errorf("scan log daemon pid: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ---------- processes ----------

// Process is a row of the processes table.
type Process struct {
	PID       int    `json:"pid"`
	StartedAt int64  `json:"started_at_unix"`
	PPID      int    `json:"ppid"`
	Name      string `json:"name"`
	Exe       string `json:"exe"`
	Cmdline   string `json:"cmdline"`
	Cwd       string `json:"cwd"`
	Worktree  string `json:"worktree"`
	TTY       string `json:"tty"`
	Reason    string `json:"reason"`
	FirstSeen int64  `json:"first_seen_unix"`
	LastSeen  int64  `json:"last_seen_unix"`
}

// KnownProcessKeys returns the set of "pid:started_at" keys already stored, limited
// to rows seen recently (older rows belong to long-dead processes).
func (s *Store) KnownProcessKeys(seenSince int64) (map[[2]int64]bool, error) {
	rows, err := s.DB.Query(`SELECT pid, started_at FROM processes WHERE last_seen >= ?`, seenSince)
	if err != nil {
		return nil, fmt.Errorf("known process keys: %w", err)
	}
	defer rows.Close()
	out := map[[2]int64]bool{}
	for rows.Next() {
		var pid, started int64
		if err := rows.Scan(&pid, &started); err != nil {
			return nil, fmt.Errorf("scan process key: %w", err)
		}
		out[[2]int64{pid, started}] = true
	}
	return out, rows.Err()
}

// SaveProcessScan inserts new processes and bumps last_seen on known ones in one
// transaction.
func (s *Store) SaveProcessScan(newRows []Process, seenKeys [][2]int64, now int64) error {
	tx, err := s.DB.Begin()
	if err != nil {
		return fmt.Errorf("begin process scan: %w", err)
	}
	defer tx.Rollback()
	for _, p := range newRows {
		if _, err := tx.Exec(`INSERT INTO processes(pid, started_at, ppid, name, exe, cmdline, cwd, worktree, tty, reason, first_seen, last_seen)
VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(pid, started_at) DO UPDATE SET last_seen = excluded.last_seen`,
			p.PID, p.StartedAt, p.PPID, p.Name, p.Exe, p.Cmdline, p.Cwd, p.Worktree, p.TTY, p.Reason, now, now); err != nil {
			return fmt.Errorf("insert process %d: %w", p.PID, err)
		}
	}
	for _, k := range seenKeys {
		if _, err := tx.Exec(`UPDATE processes SET last_seen = ? WHERE pid = ? AND started_at = ?`, now, k[0], k[1]); err != nil {
			return fmt.Errorf("touch process %d: %w", k[0], err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit process scan: %w", err)
	}
	return nil
}

// RecentProcesses returns tracked rows seen at or after seenSince. Callers check
// liveness against a fresh ps snapshot.
func (s *Store) RecentProcesses(seenSince int64) ([]Process, error) {
	rows, err := s.DB.Query(`SELECT pid, started_at, ppid, name, exe, cmdline, cwd, worktree, tty, reason, first_seen, last_seen FROM processes WHERE last_seen >= ? ORDER BY started_at, pid`, seenSince)
	if err != nil {
		return nil, fmt.Errorf("recent processes: %w", err)
	}
	defer rows.Close()
	var out []Process
	for rows.Next() {
		var p Process
		if err := rows.Scan(&p.PID, &p.StartedAt, &p.PPID, &p.Name, &p.Exe, &p.Cmdline, &p.Cwd, &p.Worktree, &p.TTY, &p.Reason, &p.FirstSeen, &p.LastSeen); err != nil {
			return nil, fmt.Errorf("scan process: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---------- alerts ----------

// Alert is a row of the alerts table.
type Alert struct {
	InstanceID int64  `json:"instance_id"`
	Kind       string `json:"kind"`
	SentAt     int64  `json:"sent_at_unix"`
	Detail     string `json:"detail"`
}

// ClaimAlert records an alert for (instance, kind) and returns true only the first
// time, which is how notifications are rate-limited to once per instance.
func (s *Store) ClaimAlert(a Alert) (bool, error) {
	res, err := s.DB.Exec(`INSERT OR IGNORE INTO alerts(instance_id, kind, sent_at, detail) VALUES(?, ?, ?, ?)`, a.InstanceID, a.Kind, a.SentAt, a.Detail)
	if err != nil {
		return false, fmt.Errorf("claim alert %s: %w", a.Kind, err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// AlertsForInstance returns alerts raised for an instance.
func (s *Store) AlertsForInstance(instanceID int64) ([]Alert, error) {
	rows, err := s.DB.Query(`SELECT instance_id, kind, sent_at, detail FROM alerts WHERE instance_id = ? ORDER BY sent_at`, instanceID)
	if err != nil {
		return nil, fmt.Errorf("alerts: %w", err)
	}
	defer rows.Close()
	out := []Alert{}
	for rows.Next() {
		var a Alert
		if err := rows.Scan(&a.InstanceID, &a.Kind, &a.SentAt, &a.Detail); err != nil {
			return nil, fmt.Errorf("scan alert: %w", err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---------- retention ----------

// Prune deletes samples, records and dead processes older than cutoff, and
// the evidence rows of processes no longer stored.
// Instances and alerts are tiny and kept forever as restart history.
func (s *Store) Prune(cutoff time.Time) error {
	c := cutoff.Unix()
	stmts := []struct {
		q   string
		arg int64
	}{
		{`DELETE FROM memory_samples WHERE sampled_at < ?`, c},
		{`DELETE FROM global_states WHERE logged_at_ms < ?`, c * 1000},
		// The newest client dump is always kept so `stalewatch clients` has something to show.
		{`DELETE FROM client_rows WHERE dump_id IN (SELECT id FROM client_dumps WHERE logged_at_ms < ? AND id != (SELECT MAX(id) FROM client_dumps))`, c * 1000},
		{`DELETE FROM client_dumps WHERE logged_at_ms < ? AND id != (SELECT MAX(id) FROM client_dumps)`, c * 1000},
		{`DELETE FROM processes WHERE last_seen < ?`, c},
		{`DELETE FROM probes WHERE probed_at < ?`, c},
		{`DELETE FROM table_too_large WHERE logged_at_ms < ?`, c * 1000},
		{`DELETE FROM canary_streams WHERE closed_at != 0 AND closed_at < ?`, c},
	}
	for _, st := range stmts {
		if _, err := s.DB.Exec(st.q, st.arg); err != nil {
			return fmt.Errorf("prune (%s): %w", st.q, err)
		}
	}
	// Evidence rows go with their process row.
	if _, err := s.DB.Exec(`DELETE FROM process_evidence WHERE NOT EXISTS (SELECT 1 FROM processes p WHERE p.pid = process_evidence.pid AND p.started_at = process_evidence.started_at)`); err != nil {
		return fmt.Errorf("prune process evidence: %w", err)
	}
	return s.pruneRecovery(cutoff)
}
