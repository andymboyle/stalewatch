// evidence.go holds the queries for watcher-thread evidence (internal/evidence):
// the process_evidence table, written only by the daemon
// (internal/daemon/evidence.go), and the "complete client dump" lookup readers
// use to tell a pid that has no stream with the current fseventsd.
//
// Readers may open a database the daemon has not migrated yet (a new CLI with
// the old daemon still running), so the read functions return "no evidence"
// when the table or column they need is missing, never an error.
package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ProcessEvidence is a row of process_evidence. See the schema comment.
type ProcessEvidence struct {
	PID       int
	StartedAt int64
	// Watcher detection (CheckedAt 0: never ran).
	CheckedAt   int64
	Method      string
	HasWatcher  bool
	WatcherTIDs string // comma-separated thread ids (evidence.JoinTIDs)
	WatcherKind string
	MaxTID      int64
	// Last sample run (SampledAt 0: never sampled).
	SampledAt   int64
	SampleMs    int64
	SampleCPUMs int64
	SampleError string
	// Proof of life: per-thread CPU ns baseline under the fseventsd instance
	// started at CPUInstanceStartedAt, and when a watcher thread rose above it.
	CPUInstanceStartedAt int64
	CPUBaseline          map[uint64]uint64
	CPUBaselineAt        int64
	CPURoseAt            int64
}

const evidenceColumns = `pid, started_at, checked_at, method, has_watcher, watcher_tids, watcher_kind, max_tid,
sampled_at, sample_ms, sample_cpu_ms, sample_error, cpu_instance_started_at, cpu_baseline_json, cpu_baseline_at, cpu_rose_at`

// hasTable reports whether a table exists.
func hasTable(db *sql.DB, name string) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, name).Scan(&n); err != nil {
		return false, fmt.Errorf("look up table %s: %w", name, err)
	}
	return n > 0, nil
}

// AllProcessEvidence returns every evidence row keyed by (pid, started_at).
// Empty when the table does not exist yet.
func (s *Store) AllProcessEvidence() (map[[2]int64]ProcessEvidence, error) {
	out := map[[2]int64]ProcessEvidence{}
	if ok, err := hasTable(s.DB, "process_evidence"); err != nil || !ok {
		return out, err
	}
	rows, err := s.DB.Query(`SELECT ` + evidenceColumns + ` FROM process_evidence`)
	if err != nil {
		return nil, fmt.Errorf("list process evidence: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		e, err := scanEvidence(rows)
		if err != nil {
			return nil, err
		}
		out[[2]int64{int64(e.PID), e.StartedAt}] = e
	}
	return out, rows.Err()
}

// ProcessEvidenceFor returns one process's row, or nil when there is none (or
// the table does not exist yet). The hook and status line use it.
func (s *Store) ProcessEvidenceFor(pid int, startedAt int64) (*ProcessEvidence, error) {
	if ok, err := hasTable(s.DB, "process_evidence"); err != nil || !ok {
		return nil, err
	}
	row := s.DB.QueryRow(`SELECT `+evidenceColumns+` FROM process_evidence WHERE pid = ? AND started_at = ?`, pid, startedAt)
	e, err := scanEvidence(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &e, nil
}

type scanner interface {
	Scan(dest ...any) error
}

func scanEvidence(r scanner) (ProcessEvidence, error) {
	var e ProcessEvidence
	var has int
	var baseline string
	err := r.Scan(&e.PID, &e.StartedAt, &e.CheckedAt, &e.Method, &has, &e.WatcherTIDs, &e.WatcherKind, &e.MaxTID,
		&e.SampledAt, &e.SampleMs, &e.SampleCPUMs, &e.SampleError, &e.CPUInstanceStartedAt, &baseline, &e.CPUBaselineAt, &e.CPURoseAt)
	if errors.Is(err, sql.ErrNoRows) {
		return e, err
	}
	if err != nil {
		return e, fmt.Errorf("scan process evidence: %w", err)
	}
	e.HasWatcher = has != 0
	e.CPUBaseline = map[uint64]uint64{}
	if baseline != "" {
		if err := json.Unmarshal([]byte(baseline), &e.CPUBaseline); err != nil {
			return e, fmt.Errorf("decode cpu baseline of pid %d: %w", e.PID, err)
		}
	}
	return e, nil
}

// SaveProcessEvidence upserts whole rows in one transaction.
func (s *Store) SaveProcessEvidence(list []ProcessEvidence) error {
	if len(list) == 0 {
		return nil
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return fmt.Errorf("begin process evidence: %w", err)
	}
	defer tx.Rollback()
	for _, e := range list {
		baseline, err := json.Marshal(e.CPUBaseline)
		if err != nil {
			return fmt.Errorf("encode cpu baseline of pid %d: %w", e.PID, err)
		}
		has := 0
		if e.HasWatcher {
			has = 1
		}
		if _, err := tx.Exec(`INSERT OR REPLACE INTO process_evidence(`+evidenceColumns+`) VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.PID, e.StartedAt, e.CheckedAt, e.Method, has, e.WatcherTIDs, e.WatcherKind, e.MaxTID,
			e.SampledAt, e.SampleMs, e.SampleCPUMs, e.SampleError, e.CPUInstanceStartedAt, string(baseline), e.CPUBaselineAt, e.CPURoseAt); err != nil {
			return fmt.Errorf("save process evidence for pid %d: %w", e.PID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit process evidence: %w", err)
	}
	return nil
}

// LatestCompleteClientDump returns the newest complete client dump (listed
// clients == its num_clients) logged by fseventsd pid daemonPID at or after
// sinceMs, with the set of client pids it lists. nil when there is none, or
// when the database predates the num_clients column.
func (s *Store) LatestCompleteClientDump(daemonPID int, sinceMs int64) (*ClientDump, map[int]bool, error) {
	if ok, err := hasColumn(s.DB, "client_dumps", "num_clients"); err != nil || !ok {
		return nil, nil, err
	}
	var d ClientDump
	err := s.DB.QueryRow(`SELECT id, logged_at_ms, daemon_pid, client_count, num_clients FROM client_dumps
WHERE daemon_pid = ? AND logged_at_ms >= ? AND num_clients >= 0 AND num_clients = client_count
ORDER BY logged_at_ms DESC LIMIT 1`, daemonPID, sinceMs).Scan(&d.ID, &d.LoggedAtMs, &d.DaemonPID, &d.ClientCount, &d.NumClients)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("latest complete client dump: %w", err)
	}
	rows, err := s.DB.Query(`SELECT client_pid FROM client_rows WHERE dump_id = ?`, d.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("complete dump pids: %w", err)
	}
	defer rows.Close()
	pids := map[int]bool{}
	for rows.Next() {
		var pid int
		if err := rows.Scan(&pid); err != nil {
			return nil, nil, fmt.Errorf("scan complete dump pid: %w", err)
		}
		pids[pid] = true
	}
	return &d, pids, rows.Err()
}
