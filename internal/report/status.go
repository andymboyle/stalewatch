// status.go implements `stalewatch status`: the one-shot answer to "did fseventsd
// restart, is it leaking, and am I affected?". Exit codes are part of the
// contract so agents and hooks can branch on them:
//
//	0 = fine, 1 = possibly stale or an alert is active, 2 = error.
//
// Without --pid, exit 1 means any tracked process is possibly stale, a threshold is
// exceeded, or the daemon's data is stale. With --pid N it means N (judged by
// itself if tracked, else by its nearest tracked ancestor and tracked descendants)
// is possibly stale, or a threshold is exceeded, or the daemon's data is stale.
package report

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/procs"
	"github.com/andymboyle/stalewatch/internal/store"
)

// StatusSchema versions the --json shape.
const StatusSchema = "stalewatch.status.v1"

// Status is the full `stalewatch status` result and its JSON shape.
type Status struct {
	Schema             string         `json:"schema"`
	GeneratedAt        string         `json:"generated_at"`
	ExitCode           int            `json:"exit_code"`
	Verdict            string         `json:"verdict"` // ok | possibly_stale | alert
	Reasons            []string       `json:"reasons"`
	Fseventsd          StatusInstance `json:"fseventsd"`
	Memory             *StatusMemory  `json:"memory"`
	StateRecord        *StatusState   `json:"state_record"`
	LastRestart        StatusRestart  `json:"last_restart"`
	Alerts             StatusAlerts   `json:"alerts"`
	Daemon             StatusDaemon   `json:"daemon"`
	TrackedLiveCount   int            `json:"tracked_live_count"`
	PossiblyStaleCount int            `json:"possibly_stale_count"`
	Caller             *CallerStatus  `json:"caller,omitempty"`
}

// StatusInstance describes the live fseventsd process.
type StatusInstance struct {
	PID              int    `json:"pid"`
	StartedAt        string `json:"started_at"`
	UptimeSeconds    int64  `json:"uptime_seconds"`
	RecordedByDaemon bool   `json:"recorded_by_daemon"`
}

// StatusMemory is the latest footprint sample of the live instance plus growth.
type StatusMemory struct {
	SampledAt                string `json:"sampled_at"`
	AgeSeconds               int64  `json:"age_seconds"`
	FootprintBytes           int64  `json:"footprint_bytes"`
	CompressedBytes          int64  `json:"compressed_bytes"`
	GrowthBytesPerHourLast1  *int64 `json:"growth_bytes_per_hour_last_1h"`
	GrowthBytesPerHourLast24 *int64 `json:"growth_bytes_per_hour_last_24h"`
}

// StatusState is the newest "FSEvents Global State" record.
type StatusState struct {
	LoggedAt            string `json:"logged_at"`
	AgeSeconds          int64  `json:"age_seconds"`
	DaemonPID           int    `json:"daemon_pid"`
	FromCurrentInstance bool   `json:"from_current_instance"`
	NumClients          int64  `json:"num_clients"`
	StringTableCount    int64  `json:"string_table_count"`
}

// StatusRestart describes the restart that created the live instance.
type StatusRestart struct {
	At                   string `json:"at"`
	PreviousPID          *int   `json:"previous_pid"`
	ObservedByStalewatch bool   `json:"observed_by_stalewatch"`
	Source               string `json:"source"` // observed | stalewatch restart | before_stalewatch
}

// StatusAlerts reports thresholds and notifications already sent this instance.
type StatusAlerts struct {
	MemoryOverThreshold      bool          `json:"memory_over_threshold"`
	MemoryThresholdBytes     int64         `json:"memory_threshold_bytes"`
	StringTableOverThreshold bool          `json:"string_table_over_threshold"`
	StringTableThreshold     int64         `json:"string_table_threshold"`
	Notified                 []store.Alert `json:"notified"`
}

// StatusDaemon reports how fresh the daemon's data is.
type StatusDaemon struct {
	PID                  int    `json:"pid"`
	LastPollAt           string `json:"last_poll_at"`
	SecondsSinceLastPoll int64  `json:"seconds_since_last_poll"`
	StaleAfterSeconds    int    `json:"stale_after_seconds"`
	Fresh                bool   `json:"fresh"`
	LastLogQueryMs       int64  `json:"last_log_query_duration_ms"`
}

// CallerStatus answers "is process N possibly affected by the last restart?".
type CallerStatus struct {
	PID                    int              `json:"pid"`
	Name                   string           `json:"name"`
	StartedAt              string           `json:"started_at"`
	StartedBeforeFseventsd bool             `json:"started_before_fseventsd"`
	Tracked                bool             `json:"tracked"`
	Basis                  string           `json:"basis"` // self | ancestor | descendants | ancestor_and_descendants | none
	PossiblyAffected       bool             `json:"possibly_affected"`
	NearestTrackedAncestor *TrackedProcess  `json:"nearest_tracked_ancestor"`
	TrackedDescendants     []TrackedProcess `json:"tracked_descendants"`
	Explanation            string           `json:"explanation"`
}

// BuildStatus assembles the status from the store and live snapshot. callerPID 0
// means no --pid.
func BuildStatus(st *store.Store, cfg config.Config, live Live, callerPID int) (Status, error) {
	now := live.Now
	s := Status{Schema: StatusSchema, GeneratedAt: now.Format(time.RFC3339), Reasons: []string{}}
	instStart := live.Instance.StartedAt.Unix()
	s.Fseventsd = StatusInstance{PID: live.Instance.PID, StartedAt: live.Instance.StartedAt.Format(time.RFC3339), UptimeSeconds: now.Unix() - instStart}

	instances, err := st.Instances()
	if err != nil {
		return s, err
	}
	var current *store.Instance
	for i := range instances {
		if instances[i].PID == live.Instance.PID && instances[i].StartedAt == instStart {
			current = &instances[i]
		}
	}
	s.Fseventsd.RecordedByDaemon = current != nil

	// Memory and growth, from the live instance's samples only.
	if current != nil {
		latest, err := st.LatestMemorySample(current.ID)
		if err != nil {
			return s, err
		}
		if latest != nil {
			m := &StatusMemory{SampledAt: time.Unix(latest.SampledAt, 0).Format(time.RFC3339), AgeSeconds: now.Unix() - latest.SampledAt,
				FootprintBytes: latest.FootprintBytes, CompressedBytes: latest.CompressedBytes}
			if m.GrowthBytesPerHourLast1, err = growthPerHour(st, current.ID, *latest, now.Add(-time.Hour)); err != nil {
				return s, err
			}
			if m.GrowthBytesPerHourLast24, err = growthPerHour(st, current.ID, *latest, now.Add(-24*time.Hour)); err != nil {
				return s, err
			}
			s.Memory = m
		}
	}

	// Newest global state record.
	g, err := st.LatestGlobalState()
	if err != nil {
		return s, err
	}
	if g != nil {
		s.StateRecord = &StatusState{LoggedAt: time.UnixMilli(g.LoggedAtMs).Format(time.RFC3339), AgeSeconds: now.Unix() - g.LoggedAtMs/1000,
			DaemonPID: g.DaemonPID, FromCurrentInstance: g.DaemonPID == live.Instance.PID, NumClients: g.NumClients, StringTableCount: g.StringTableCount}
	}

	// Last restart: the live instance's start. Previous pid comes from stalewatch's own
	// instance history, else from pids seen in state records.
	s.LastRestart = StatusRestart{At: s.Fseventsd.StartedAt, Source: "before_stalewatch"}
	if current != nil && current.RestartSource != "" {
		s.LastRestart.ObservedByStalewatch = true
		s.LastRestart.Source = current.RestartSource
	}
	for i := len(instances) - 1; i >= 0; i-- {
		if instances[i].PID != live.Instance.PID && instances[i].StartedAt < instStart {
			pid := instances[i].PID
			s.LastRestart.PreviousPID = &pid
			break
		}
	}
	if s.LastRestart.PreviousPID == nil {
		logPids, err := st.LogDaemonPIDs()
		if err != nil {
			return s, err
		}
		for i := len(logPids) - 1; i >= 0; i-- {
			if logPids[i].DaemonPID != live.Instance.PID {
				pid := logPids[i].DaemonPID
				s.LastRestart.PreviousPID = &pid
				break
			}
		}
	}

	// Alerts.
	s.Alerts = StatusAlerts{MemoryThresholdBytes: cfg.MemoryAlertBytes, StringTableThreshold: cfg.StringTableAlertCount, Notified: []store.Alert{}}
	if s.Memory != nil && s.Memory.FootprintBytes > cfg.MemoryAlertBytes {
		s.Alerts.MemoryOverThreshold = true
	}
	if s.StateRecord != nil && s.StateRecord.FromCurrentInstance && s.StateRecord.StringTableCount > cfg.StringTableAlertCount {
		s.Alerts.StringTableOverThreshold = true
	}
	if current != nil {
		if s.Alerts.Notified, err = st.AlertsForInstance(current.ID); err != nil {
			return s, err
		}
	}

	// Daemon freshness.
	s.Daemon = StatusDaemon{StaleAfterSeconds: cfg.DaemonStaleAfterSeconds, SecondsSinceLastPoll: -1}
	if v, _ := st.GetMeta(store.MetaDaemonPID); v != "" {
		s.Daemon.PID, _ = strconv.Atoi(v)
	}
	if v, _ := st.GetMeta(store.MetaLastLogQueryMs); v != "" {
		s.Daemon.LastLogQueryMs, _ = strconv.ParseInt(v, 10, 64)
	}
	if v, _ := st.GetMeta(store.MetaLastPollAt); v != "" {
		last, _ := strconv.ParseInt(v, 10, 64)
		s.Daemon.LastPollAt = time.Unix(last, 0).Format(time.RFC3339)
		s.Daemon.SecondsSinceLastPoll = now.Unix() - last
		s.Daemon.Fresh = s.Daemon.SecondsSinceLastPoll <= int64(cfg.DaemonStaleAfterSeconds)
	}

	// Tracked processes.
	tracked, err := LiveTracked(st, live)
	if err != nil {
		return s, err
	}
	s.TrackedLiveCount = len(tracked)
	for _, p := range tracked {
		if p.PossiblyStale {
			s.PossiblyStaleCount++
		}
	}

	if callerPID != 0 {
		c, err := buildCaller(callerPID, live, tracked)
		if err != nil {
			return s, err
		}
		s.Caller = &c
	}

	// Verdict and exit code.
	alert := false
	if s.Alerts.MemoryOverThreshold {
		alert = true
		s.Reasons = append(s.Reasons, fmt.Sprintf("fseventsd footprint %s exceeds %s", format.HumanBytes(s.Memory.FootprintBytes), format.HumanBytes(cfg.MemoryAlertBytes)))
	}
	if s.Alerts.StringTableOverThreshold {
		alert = true
		s.Reasons = append(s.Reasons, fmt.Sprintf("string_table_count %d exceeds %d", s.StateRecord.StringTableCount, cfg.StringTableAlertCount))
	}
	if !s.Daemon.Fresh {
		alert = true
		s.Reasons = append(s.Reasons, "stalewatch daemon data is stale or missing (is the LaunchAgent running? try `stalewatch install`)")
	}
	stale := false
	if s.Caller != nil {
		if s.Caller.PossiblyAffected {
			stale = true
			s.Reasons = append(s.Reasons, fmt.Sprintf("pid %d is possibly affected: %s", s.Caller.PID, s.Caller.Explanation))
		}
	} else if s.PossiblyStaleCount > 0 {
		stale = true
		s.Reasons = append(s.Reasons, fmt.Sprintf("%d tracked processes started before the current fseventsd instance (see `stalewatch stale`)", s.PossiblyStaleCount))
	}
	switch {
	case stale:
		s.Verdict, s.ExitCode = "possibly_stale", 1
	case alert:
		s.Verdict, s.ExitCode = "alert", 1
	default:
		s.Verdict, s.ExitCode = "ok", 0
	}
	return s, nil
}

// growthPerHour compares the latest sample with the first sample since `since`.
// Returns nil when the two are less than 10 minutes apart (too noisy to report).
func growthPerHour(st *store.Store, instanceID int64, latest store.MemorySample, since time.Time) (*int64, error) {
	first, err := st.FirstMemorySampleSince(instanceID, since.Unix())
	if err != nil || first == nil {
		return nil, err
	}
	dt := latest.SampledAt - first.SampledAt
	if dt < 600 {
		return nil, nil
	}
	rate := (latest.FootprintBytes - first.FootprintBytes) * 3600 / dt
	return &rate, nil
}

// buildCaller decides whether callerPID is possibly affected. A tracked process is
// judged by its own start time. An untracked one (a shell, a tool subprocess) is
// judged by its nearest tracked ancestor (e.g. the Claude Code session that spawned
// it) and its tracked descendants (e.g. the dev server a shell launched).
func buildCaller(callerPID int, live Live, tracked []TrackedProcess) (CallerStatus, error) {
	byPID := map[int]procs.Process{}
	children := map[int][]int{}
	for _, p := range live.Procs {
		byPID[p.PID] = p
		children[p.PPID] = append(children[p.PPID], p.PID)
	}
	self, ok := byPID[callerPID]
	if !ok {
		return CallerStatus{}, fmt.Errorf("pid %d is not a running process owned by this user", callerPID)
	}
	trackedByPID := map[int]TrackedProcess{}
	for _, t := range tracked {
		trackedByPID[t.PID] = t
	}
	instStart := live.Instance.StartedAt.Unix()
	c := CallerStatus{PID: self.PID, Name: self.Name, StartedAt: self.StartedAt.Format(time.RFC3339),
		StartedBeforeFseventsd: self.StartedAt.Unix() < instStart, TrackedDescendants: []TrackedProcess{}}

	if t, ok := trackedByPID[self.PID]; ok {
		c.Tracked = true
		c.Basis = "self"
		c.PossiblyAffected = t.PossiblyStale
		if c.PossiblyAffected {
			c.Explanation = fmt.Sprintf("%s (pid %d) started before fseventsd pid %d and may hold a deaf FSEvents stream", t.Name, t.PID, live.Instance.PID)
		} else if t.Reregistered {
			c.Explanation = fmt.Sprintf("%s (pid %d) started before fseventsd pid %d but a client-state record shows it registered with the current instance", t.Name, t.PID, live.Instance.PID)
		} else {
			c.Explanation = fmt.Sprintf("%s (pid %d) started after the current fseventsd instance", t.Name, t.PID)
		}
		return c, nil
	}

	// Nearest tracked ancestor.
	seen := map[int]bool{}
	for cur := self.PPID; cur > 1 && !seen[cur]; {
		seen[cur] = true
		if t, ok := trackedByPID[cur]; ok {
			tc := t
			c.NearestTrackedAncestor = &tc
			break
		}
		parent, ok := byPID[cur]
		if !ok {
			break
		}
		cur = parent.PPID
	}

	// Tracked descendants (breadth-first).
	queue := append([]int{}, children[self.PID]...)
	visited := map[int]bool{}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if visited[pid] {
			continue
		}
		visited[pid] = true
		if t, ok := trackedByPID[pid]; ok {
			c.TrackedDescendants = append(c.TrackedDescendants, t)
		}
		queue = append(queue, children[pid]...)
	}
	sort.Slice(c.TrackedDescendants, func(i, j int) bool { return c.TrackedDescendants[i].PID < c.TrackedDescendants[j].PID })

	staleDesc := 0
	for _, d := range c.TrackedDescendants {
		if d.PossiblyStale {
			staleDesc++
		}
	}
	ancestorStale := c.NearestTrackedAncestor != nil && c.NearestTrackedAncestor.PossiblyStale
	switch {
	case c.NearestTrackedAncestor != nil && len(c.TrackedDescendants) > 0:
		c.Basis = "ancestor_and_descendants"
	case c.NearestTrackedAncestor != nil:
		c.Basis = "ancestor"
	case len(c.TrackedDescendants) > 0:
		c.Basis = "descendants"
	default:
		c.Basis = "none"
	}
	c.PossiblyAffected = ancestorStale || staleDesc > 0
	switch {
	case c.Basis == "none":
		c.Explanation = "not tracked and no tracked ancestor or descendant; stalewatch has no evidence it watches files"
	case c.PossiblyAffected && ancestorStale:
		a := c.NearestTrackedAncestor
		c.Explanation = fmt.Sprintf("nearest tracked ancestor %s (pid %d) started before the current fseventsd instance", a.Name, a.PID)
		if staleDesc > 0 {
			c.Explanation += fmt.Sprintf("; %d tracked descendants did too", staleDesc)
		}
	case c.PossiblyAffected:
		c.Explanation = fmt.Sprintf("%d tracked descendants started before the current fseventsd instance", staleDesc)
	default:
		c.Explanation = "its tracked relatives all started after the current fseventsd instance"
	}
	return c, nil
}

// RenderStatus prints the human-readable status.
func RenderStatus(w io.Writer, s Status) {
	fmt.Fprintf(w, "fseventsd   pid %d, started %s (up %s)", s.Fseventsd.PID, shortTime(s.Fseventsd.StartedAt), format.HumanDuration(time.Duration(s.Fseventsd.UptimeSeconds)*time.Second))
	if !s.Fseventsd.RecordedByDaemon {
		fmt.Fprint(w, "  [not yet recorded by the daemon]")
	}
	fmt.Fprintln(w)
	if s.Memory != nil {
		fmt.Fprintf(w, "memory      %s footprint (%s compressed), sampled %s ago\n", format.HumanBytes(s.Memory.FootprintBytes), format.HumanBytes(s.Memory.CompressedBytes),
			format.HumanDuration(time.Duration(s.Memory.AgeSeconds)*time.Second))
		fmt.Fprintf(w, "growth      %s over last hour, %s over last day\n", growthText(s.Memory.GrowthBytesPerHourLast1), growthText(s.Memory.GrowthBytesPerHourLast24))
	} else {
		fmt.Fprintln(w, "memory      no sample for this instance yet")
	}
	if s.StateRecord != nil {
		owner := "current instance"
		if !s.StateRecord.FromCurrentInstance {
			owner = fmt.Sprintf("previous instance pid %d", s.StateRecord.DaemonPID)
		}
		fmt.Fprintf(w, "state log   string_table_count %d, num_clients %d at %s (%s ago, %s)\n", s.StateRecord.StringTableCount, s.StateRecord.NumClients,
			shortTime(s.StateRecord.LoggedAt), format.HumanDuration(time.Duration(s.StateRecord.AgeSeconds)*time.Second), owner)
	} else {
		fmt.Fprintln(w, "state log   no Global State record seen yet (they appear irregularly)")
	}
	prev := "unknown"
	if s.LastRestart.PreviousPID != nil {
		prev = strconv.Itoa(*s.LastRestart.PreviousPID)
	}
	fmt.Fprintf(w, "restart     last at %s (previous pid %s, source %s)\n", shortTime(s.LastRestart.At), prev, s.LastRestart.Source)
	fmt.Fprintf(w, "alerts      memory>%s: %v, string_table>%d: %v, notified this instance: %d\n", format.HumanBytes(s.Alerts.MemoryThresholdBytes), s.Alerts.MemoryOverThreshold,
		s.Alerts.StringTableThreshold, s.Alerts.StringTableOverThreshold, len(s.Alerts.Notified))
	if s.Daemon.SecondsSinceLastPoll >= 0 {
		fresh := "fresh"
		if !s.Daemon.Fresh {
			fresh = "STALE: daemon may not be running"
		}
		fmt.Fprintf(w, "daemon      pid %d, last poll %s ago (%s)\n", s.Daemon.PID, format.HumanDuration(time.Duration(s.Daemon.SecondsSinceLastPoll)*time.Second), fresh)
	} else {
		fmt.Fprintln(w, "daemon      has never polled")
	}
	fmt.Fprintf(w, "processes   %d tracked alive, %d possibly stale (started before fseventsd; run `stalewatch stale`)\n", s.TrackedLiveCount, s.PossiblyStaleCount)
	if c := s.Caller; c != nil {
		fmt.Fprintf(w, "pid %d      %s, started %s, tracked=%v, basis=%s, possibly affected=%v\n", c.PID, c.Name, shortTime(c.StartedAt), c.Tracked, c.Basis, c.PossiblyAffected)
		fmt.Fprintf(w, "            %s\n", c.Explanation)
	}
	fmt.Fprintf(w, "verdict     %s (exit %d)\n", s.Verdict, s.ExitCode)
	for _, r := range s.Reasons {
		fmt.Fprintf(w, "  - %s\n", r)
	}
}

func growthText(v *int64) string {
	if v == nil {
		return "n/a"
	}
	sign := "+"
	if *v < 0 {
		sign = ""
	}
	return sign + format.HumanBytes(*v) + "/h"
}

// shortTime reformats an RFC3339 string as local "2006-01-02 15:04:05".
func shortTime(rfc string) string {
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		return rfc
	}
	return t.Local().Format("2006-01-02 15:04:05")
}
