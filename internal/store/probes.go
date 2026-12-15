// probes.go holds the queries for the three newer signals: "event table has grown
// too large" log lines, delivery probe results and canary streams, plus the
// auto-restart lookups. Same conventions as store.go: the daemon writes, readers
// only call the Latest*/Count*/list functions.
package store

import (
	"database/sql"
	"errors"
	"fmt"
)

// ---------- table too large ----------

// TableTooLarge is one "event table has grown too large" warning from fseventsd.
type TableTooLarge struct {
	LoggedAtMs int64  `json:"logged_at_unix_ms"`
	DaemonPID  int    `json:"daemon_pid"`
	Message    string `json:"message"`
}

// InsertTableTooLarge stores a warning; returns false when already stored.
func (s *Store) InsertTableTooLarge(t TableTooLarge) (bool, error) {
	res, err := s.DB.Exec(`INSERT OR IGNORE INTO table_too_large(logged_at_ms, daemon_pid, message) VALUES(?, ?, ?)`, t.LoggedAtMs, t.DaemonPID, t.Message)
	if err != nil {
		return false, fmt.Errorf("insert table_too_large: %w", err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// CountTableTooLarge counts warnings logged by fseventsd pid daemonPID at or after
// sinceMs (the instance's start, which guards against pid reuse).
func (s *Store) CountTableTooLarge(daemonPID int, sinceMs int64) (int, error) {
	var n int
	if err := s.DB.QueryRow(`SELECT COUNT(*) FROM table_too_large WHERE daemon_pid = ? AND logged_at_ms >= ?`, daemonPID, sinceMs).Scan(&n); err != nil {
		return 0, fmt.Errorf("count table_too_large: %w", err)
	}
	return n, nil
}

// LatestTableTooLarge returns the newest warning from any instance, or nil.
func (s *Store) LatestTableTooLarge() (*TableTooLarge, error) {
	var t TableTooLarge
	err := s.DB.QueryRow(`SELECT logged_at_ms, daemon_pid, message FROM table_too_large ORDER BY logged_at_ms DESC LIMIT 1`).Scan(&t.LoggedAtMs, &t.DaemonPID, &t.Message)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("latest table_too_large: %w", err)
	}
	return &t, nil
}

// ---------- canary streams ----------

// CanaryStream is a row of canary_streams.
type CanaryStream struct {
	ID                 int64  `json:"id"`
	OpenedAt           int64  `json:"opened_at_unix"`
	FseventsdPID       int    `json:"fseventsd_pid"`
	FseventsdStartedAt int64  `json:"fseventsd_started_at_unix"`
	Reason             string `json:"reason"`
	ClosedAt           int64  `json:"closed_at_unix"`
}

// InsertCanaryStream records a newly opened canary and returns its id.
func (s *Store) InsertCanaryStream(c CanaryStream) (int64, error) {
	res, err := s.DB.Exec(`INSERT INTO canary_streams(opened_at, fseventsd_pid, fseventsd_started_at, reason) VALUES(?, ?, ?, ?)`,
		c.OpenedAt, c.FseventsdPID, c.FseventsdStartedAt, c.Reason)
	if err != nil {
		return 0, fmt.Errorf("insert canary stream: %w", err)
	}
	return res.LastInsertId()
}

// CloseCanaryStream marks one canary closed.
func (s *Store) CloseCanaryStream(id, at int64) error {
	if _, err := s.DB.Exec(`UPDATE canary_streams SET closed_at = ? WHERE id = ? AND closed_at = 0`, at, id); err != nil {
		return fmt.Errorf("close canary stream %d: %w", id, err)
	}
	return nil
}

// CloseOpenCanaryStreams marks every open canary closed; a starting daemon calls it
// because its predecessor's streams died with that process.
func (s *Store) CloseOpenCanaryStreams(at int64) error {
	if _, err := s.DB.Exec(`UPDATE canary_streams SET closed_at = ? WHERE closed_at = 0`, at); err != nil {
		return fmt.Errorf("close open canary streams: %w", err)
	}
	return nil
}

// CanaryStreams returns every stored canary, oldest first.
func (s *Store) CanaryStreams() ([]CanaryStream, error) {
	rows, err := s.DB.Query(`SELECT id, opened_at, fseventsd_pid, fseventsd_started_at, reason, closed_at FROM canary_streams ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list canary streams: %w", err)
	}
	defer rows.Close()
	var out []CanaryStream
	for rows.Next() {
		var c CanaryStream
		if err := rows.Scan(&c.ID, &c.OpenedAt, &c.FseventsdPID, &c.FseventsdStartedAt, &c.Reason, &c.ClosedAt); err != nil {
			return nil, fmt.Errorf("scan canary stream: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------- probes ----------

// ProbeRow is a row of probes.
type ProbeRow struct {
	ProbedAt     int64  `json:"probed_at_unix"`
	Kind         string `json:"kind"`
	OK           bool   `json:"ok"`
	LatencyMs    int64  `json:"latency_ms"`
	FseventsdPID int    `json:"fseventsd_pid"`
	CanaryID     int64  `json:"canary_id"`
	Detail       string `json:"detail"`
}

// InsertProbe appends one probe result.
func (s *Store) InsertProbe(p ProbeRow) error {
	_, err := s.DB.Exec(`INSERT INTO probes(probed_at, kind, ok, latency_ms, fseventsd_pid, canary_id, detail) VALUES(?, ?, ?, ?, ?, ?, ?)`,
		p.ProbedAt, p.Kind, p.OK, p.LatencyMs, p.FseventsdPID, p.CanaryID, p.Detail)
	if err != nil {
		return fmt.Errorf("insert probe: %w", err)
	}
	return nil
}

// RecentProbes returns up to limit results of one kind, newest first.
func (s *Store) RecentProbes(kind string, limit int) ([]ProbeRow, error) {
	return s.probes(`SELECT probed_at, kind, ok, latency_ms, fseventsd_pid, canary_id, detail FROM probes WHERE kind = ? ORDER BY probed_at DESC, rowid DESC LIMIT ?`, kind, limit)
}

// CanaryProbesSince returns canary results at or after since, oldest first.
func (s *Store) CanaryProbesSince(since int64) ([]ProbeRow, error) {
	return s.probes(`SELECT probed_at, kind, ok, latency_ms, fseventsd_pid, canary_id, detail FROM probes WHERE kind = 'canary' AND probed_at >= ? ORDER BY probed_at, rowid`, since)
}

// LastProbeSuccessAt returns the newest successful probe time of a kind, or 0.
func (s *Store) LastProbeSuccessAt(kind string) (int64, error) {
	var at sql.NullInt64
	if err := s.DB.QueryRow(`SELECT MAX(probed_at) FROM probes WHERE kind = ? AND ok = 1`, kind).Scan(&at); err != nil {
		return 0, fmt.Errorf("last probe success: %w", err)
	}
	return at.Int64, nil
}

func (s *Store) probes(query string, args ...any) ([]ProbeRow, error) {
	rows, err := s.DB.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query probes: %w", err)
	}
	defer rows.Close()
	var out []ProbeRow
	for rows.Next() {
		var p ProbeRow
		if err := rows.Scan(&p.ProbedAt, &p.Kind, &p.OK, &p.LatencyMs, &p.FseventsdPID, &p.CanaryID, &p.Detail); err != nil {
			return nil, fmt.Errorf("scan probe: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// ---------- auto restart ----------

// LatestAutoRestart returns the newest instance created by an automatic restart,
// or nil.
func (s *Store) LatestAutoRestart() (*Instance, error) {
	list, err := s.Instances()
	if err != nil {
		return nil, err
	}
	for i := len(list) - 1; i >= 0; i-- {
		if list[i].RestartSource == SourceAuto {
			return &list[i], nil
		}
	}
	return nil, nil
}
