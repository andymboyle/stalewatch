// leak.go holds the read-only queries behind `stalewatch leak` (internal/leak),
// which tests the leak hypothesis against the stored series. They only read
// tables the daemon already writes; nothing here changes the schema.
package store

import "fmt"

// MemorySamplesSince returns every memory sample taken at or after since, for
// all instances, oldest first.
func (s *Store) MemorySamplesSince(since int64) ([]MemorySample, error) {
	rows, err := s.DB.Query(`SELECT sampled_at, instance_id, footprint_bytes, compressed_bytes FROM memory_samples WHERE sampled_at >= ? ORDER BY sampled_at, instance_id`, since)
	if err != nil {
		return nil, fmt.Errorf("memory samples since %d: %w", since, err)
	}
	defer rows.Close()
	var out []MemorySample
	for rows.Next() {
		var m MemorySample
		if err := rows.Scan(&m.SampledAt, &m.InstanceID, &m.FootprintBytes, &m.CompressedBytes); err != nil {
			return nil, fmt.Errorf("scan memory sample: %w", err)
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// ChurnIntervalTotal is one churn interval header with the number of new paths
// it counted (the sum of its rows' created column).
type ChurnIntervalTotal struct {
	StartedAt  int64 `json:"started_at_unix"`
	EndedAt    int64 `json:"ended_at_unix"`
	Created    int64 `json:"created"`
	Overflowed bool  `json:"overflowed"`
}

// ChurnIntervalTotalsSince returns churn intervals that end after since (so an
// interval straddling since is included), oldest first, each with its total
// new paths.
func (s *Store) ChurnIntervalTotalsSince(since int64) ([]ChurnIntervalTotal, error) {
	rows, err := s.DB.Query(`SELECT i.started_at, i.ended_at, i.overflowed,
  COALESCE((SELECT SUM(r.created) FROM churn_rows r WHERE r.interval_id = i.id), 0)
FROM churn_intervals i WHERE i.ended_at > ? ORDER BY i.started_at, i.id`, since)
	if err != nil {
		return nil, fmt.Errorf("churn interval totals since %d: %w", since, err)
	}
	defer rows.Close()
	var out []ChurnIntervalTotal
	for rows.Next() {
		var c ChurnIntervalTotal
		var overflowed int
		if err := rows.Scan(&c.StartedAt, &c.EndedAt, &overflowed, &c.Created); err != nil {
			return nil, fmt.Errorf("scan churn interval total: %w", err)
		}
		c.Overflowed = overflowed == 1
		out = append(out, c)
	}
	return out, rows.Err()
}
