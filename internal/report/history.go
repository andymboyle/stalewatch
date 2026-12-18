// history.go implements `stalewatch history`: fseventsd instances stalewatch has observed
// (restart events), fseventsd pids seen in state records (restarts before stalewatch was
// watching), an hourly memory series and the string-table series.
package report

import (
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/store"
)

// HistorySchema versions the --json shape.
const HistorySchema = "stalewatch.history.v1"

// HistoryReport is the `stalewatch history` result and its JSON shape.
type HistoryReport struct {
	Schema       string               `json:"schema"`
	GeneratedAt  string               `json:"generated_at"`
	WindowHours  int                  `json:"window_hours"`
	Instances    []HistoryInstance    `json:"instances"`
	LogPIDs      []store.LogDaemonPID `json:"state_record_daemon_pids"`
	MemoryHourly []store.HourlyMemory `json:"memory_hourly"`
	StringTable  []store.GlobalState  `json:"string_table_series"`
	// PendingAutoRestart is set while a triggered automatic restart is deferred
	// because the machine is busy ("" fields when none is pending).
	PendingAutoRestart *PendingAuto `json:"pending_auto_restart"`
}

// PendingAuto is a deferred automatic restart.
type PendingAuto struct {
	Since   string `json:"since"`
	Trigger string `json:"trigger"`
	Busy    string `json:"busy"`
}

// HistoryInstance is one observed fseventsd process. IsRestart is false for the
// first instance stalewatch ever saw (its cause is unknown). RestartSource is
// manual (`stalewatch restart`), auto (the daemon's unattended restart) or
// external (anything else: a crash, a reboot, someone else's killall).
type HistoryInstance struct {
	PID           int    `json:"pid"`
	StartedAt     string `json:"started_at"`
	FirstSeen     string `json:"first_seen"`
	LastSeen      string `json:"last_seen"`
	IsRestart     bool   `json:"is_restart"`
	RestartSource string `json:"restart_source"`
	RestartReason string `json:"restart_reason"`
}

// BuildHistory gathers the series for the last windowHours (state records use
// the whole retained history since they are sparse).
func BuildHistory(st *store.Store, live Live, windowHours int) (HistoryReport, error) {
	r := HistoryReport{Schema: HistorySchema, GeneratedAt: live.Now.Format(time.RFC3339), WindowHours: windowHours,
		Instances: []HistoryInstance{}, LogPIDs: []store.LogDaemonPID{}, MemoryHourly: []store.HourlyMemory{}, StringTable: []store.GlobalState{}}
	instances, err := st.Instances()
	if err != nil {
		return r, err
	}
	for _, i := range instances {
		r.Instances = append(r.Instances, HistoryInstance{PID: i.PID, StartedAt: time.Unix(i.StartedAt, 0).Format(time.RFC3339),
			FirstSeen: time.Unix(i.FirstSeen, 0).Format(time.RFC3339), LastSeen: time.Unix(i.LastSeen, 0).Format(time.RFC3339),
			IsRestart: i.RestartSource != "", RestartSource: i.RestartSource, RestartReason: i.RestartReason})
	}
	if pids, err := st.LogDaemonPIDs(); err != nil {
		return r, err
	} else if pids != nil {
		r.LogPIDs = pids
	}
	since := live.Now.Add(-time.Duration(windowHours) * time.Hour)
	if mem, err := st.MemoryByHour(since.Unix()); err != nil {
		return r, err
	} else if mem != nil {
		r.MemoryHourly = mem
	}
	if gs, err := st.GlobalStatesSince(0); err != nil {
		return r, err
	} else if gs != nil {
		r.StringTable = gs
	}
	if v, _ := st.GetMeta(store.MetaAutoPendingSince); v != "" {
		since, _ := strconv.ParseInt(v, 10, 64)
		p := PendingAuto{Since: time.Unix(since, 0).Format(time.RFC3339)}
		p.Trigger, _ = st.GetMeta(store.MetaAutoPendingTrigger)
		p.Busy, _ = st.GetMeta(store.MetaAutoPendingBusy)
		r.PendingAutoRestart = &p
	}
	return r, nil
}

// RenderHistory prints the three sections. color makes the word RESTART yellow.
func RenderHistory(w io.Writer, r HistoryReport, color bool) {
	if p := r.PendingAutoRestart; p != nil {
		fmt.Fprintf(w, "PENDING automatic restart since %s (%s), deferred while busy: %s\n\n", shortTime(p.Since), p.Trigger, p.Busy)
	}
	fmt.Fprintln(w, "fseventsd instances observed by stalewatch:")
	for _, i := range r.Instances {
		kind := "first seen (cause unknown)"
		if i.IsRestart {
			kind = format.Yellow(color, "RESTART") + ", source " + i.RestartSource
			if i.RestartReason != "" {
				kind += ": " + i.RestartReason
			}
		}
		fmt.Fprintf(w, "  pid %-7d started %s  seen %s .. %s  %s\n", i.PID, shortTime(i.StartedAt), shortTime(i.FirstSeen), shortTime(i.LastSeen), kind)
	}
	fmt.Fprintln(w, "\nfseventsd pids seen in state records (a pid change is a restart):")
	for _, p := range r.LogPIDs {
		fmt.Fprintf(w, "  pid %-7d %s .. %s  (%d records)\n", p.DaemonPID, format.LocalTime(p.FirstSeenMs/1000), format.LocalTime(p.LastSeenMs/1000), p.Records)
	}
	fmt.Fprintf(w, "\nstring_table_count (leak indicator):\n")
	for _, g := range r.StringTable {
		fmt.Fprintf(w, "  %s  pid %-7d string_table %10d  clients %4d\n", format.LocalTime(g.LoggedAtMs/1000), g.DaemonPID, g.StringTableCount, g.NumClients)
	}
	fmt.Fprintf(w, "\nmemory footprint, hourly peak, last %dh:\n", r.WindowHours)
	for _, m := range r.MemoryHourly {
		fmt.Fprintf(w, "  %s  %10s  (%d samples)\n", time.Unix(m.HourStart, 0).Format("2006-01-02 15:00"), format.HumanBytes(m.PeakFootprint), m.Samples)
	}
}
