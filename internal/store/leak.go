// leak.go holds the read-only queries behind `stalewatch leak` (internal/leak),
// which tests the leak hypothesis against the stored series. They only read
// tables the daemon writes; nothing here changes the schema.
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
// it counted: the header's exact created column, or, for intervals written
// before that column existed (created = -1), the sum of its rows' created
// column. Overflowed means Created is a lower bound (events were lost; older
// rows also set it when only the distinct-key cap was hit). Truncated means
// attribution was folded into "(other)"; Created is still exact.
type ChurnIntervalTotal struct {
	StartedAt  int64 `json:"started_at_unix"`
	EndedAt    int64 `json:"ended_at_unix"`
	Created    int64 `json:"created"`
	Overflowed bool  `json:"overflowed"`
	Truncated  bool  `json:"truncated"`
}

// ChurnIntervalTotalsSince returns churn intervals that end after since (so an
// interval straddling since is included), oldest first, each with its total
// new paths.
func (s *Store) ChurnIntervalTotalsSince(since int64) ([]ChurnIntervalTotal, error) {
	col, err := s.churnColumnExprs()
	if err != nil {
		return nil, err
	}
	rows, err := s.DB.Query(`SELECT i.started_at, i.ended_at, i.overflowed, `+col["truncated"]+`,
  CASE WHEN `+col["created"]+` >= 0 THEN `+col["created"]+`
       ELSE COALESCE((SELECT SUM(r.created) FROM churn_rows r WHERE r.interval_id = i.id), 0) END
FROM churn_intervals i WHERE i.ended_at > ? ORDER BY i.started_at, i.id`, since)
	if err != nil {
		return nil, fmt.Errorf("churn interval totals since %d: %w", since, err)
	}
	defer rows.Close()
	var out []ChurnIntervalTotal
	for rows.Next() {
		var c ChurnIntervalTotal
		var overflowed, truncated int
		if err := rows.Scan(&c.StartedAt, &c.EndedAt, &overflowed, &truncated, &c.Created); err != nil {
			return nil, fmt.Errorf("scan churn interval total: %w", err)
		}
		c.Overflowed = overflowed == 1
		c.Truncated = truncated == 1
		out = append(out, c)
	}
	return out, rows.Err()
}
