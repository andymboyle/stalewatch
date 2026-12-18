// status.go implements `stalewatch status`: the one-shot answer to "did fseventsd
// restart, is it leaking, and am I affected?". Exit codes are part of the
// contract so agents and hooks can branch on them:
//
//	0 = fine, 1 = possibly stale or an alert is active, 2 = error.
//
// "Possibly stale" for the verdict means started before the current fseventsd
// instance AND its internal/evidence verdict is "confirmed deaf" or "expected
// deaf" (see TrackedProcess.ExpectedAffected), the same rule as the hook and
// status line. Processes whose verdict is alive, no watcher, unknown or
// expected fine are counted and shown but never make the exit code 1.
//
// Without --pid, exit 1 means any tracked process is possibly stale, a threshold is
// exceeded (memory, string table, "event table has grown too large" logged by the
// current instance, consecutive delivery-probe failures), or the daemon's data is
// stale. With --pid N it means N (judged by
// itself if tracked, else by its nearest tracked ancestor and tracked descendants)
// is possibly stale, or a threshold is exceeded, or the daemon's data is stale.
package report

import (
	"fmt"
	"io"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/classify"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/evidence"
	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/probe"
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
	TableTooLarge      StatusTooLarge `json:"table_too_large"`
	Probes             StatusProbes   `json:"probes"`
	AutoRestart        StatusAuto     `json:"auto_restart"`
	Daemon             StatusDaemon   `json:"daemon"`
	TrackedLiveCount   int            `json:"tracked_live_count"`
	PossiblyStaleCount int            `json:"possibly_stale_count"`
	// The possibly-stale processes split by expected behaviour (internal/classify).
	StaleDeafCount     int `json:"stale_expected_deaf_count"`
	StaleUnknownCount  int `json:"stale_expected_unknown_count"`
	StaleSurvivesCount int `json:"stale_expected_survives_count"`
	// StaleVerdicts splits PossiblyStaleCount by verdict (internal/evidence);
	// StaleCount is the part that counts as stale and drives the exit code.
	StaleVerdicts VerdictCounts `json:"stale_verdict_counts"`
	StaleCount    int           `json:"stale_count"`
	Caller        *CallerStatus `json:"caller,omitempty"`
	// ConfigError is "" when config.json is valid, else why not; see
	// MarkConfigInvalid.
	ConfigError string `json:"config_error"`
	// Churn is the top churn source of the last hour (see churn.go).
	Churn StatusChurn `json:"churn"`
}

// StatusChurn names the top churn source of the last hour (Bucket "" when no
// churn was recorded).
type StatusChurn struct {
	Enabled      bool   `json:"enabled"`
	Bucket       string `json:"top_bucket_last_hour"`
	Created      int64  `json:"top_bucket_created"`
	TotalCreated int64  `json:"total_created_last_hour"`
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
	Source               string `json:"source"` // external | manual | auto | before_stalewatch
	Reason               string `json:"reason"`
}

// StatusAlerts reports thresholds and notifications already sent this instance.
type StatusAlerts struct {
	MemoryOverThreshold      bool          `json:"memory_over_threshold"`
	MemoryThresholdBytes     int64         `json:"memory_threshold_bytes"`
	StringTableOverThreshold bool          `json:"string_table_over_threshold"`
	StringTableThreshold     int64         `json:"string_table_threshold"`
	Notified                 []store.Alert `json:"notified"`
}

// StatusTooLarge summarises "event table has grown too large" warnings: how many
// the current instance logged, and the newest one from any instance.
type StatusTooLarge struct {
	CurrentInstanceCount int    `json:"current_instance_count"`
	LatestAt             string `json:"latest_at"` // "" when never seen
	LatestDaemonPID      int    `json:"latest_daemon_pid"`
	LatestMessage        string `json:"latest_message"`
}

// StatusProbe is one stored probe result.
type StatusProbe struct {
	ProbedAt     string `json:"probed_at"`
	AgeSeconds   int64  `json:"age_seconds"`
	OK           bool   `json:"ok"`
	LatencyMs    int64  `json:"latency_ms"`
	FseventsdPID int    `json:"fseventsd_pid"`
	Detail       string `json:"detail"`
}

// StatusProbes reports the delivery probes. SecondsSince*Success is -1 when there
// has never been a success.
//
// The canary is reported as two separate things so they can never be mixed up:
// CanaryStream is the newest canary row (the one open now, or the last one closed
// when none is open, e.g. right after a daemon restart), and CanaryAcross is what
// the canary that was open when the current fseventsd instance started observed
// across that restart; it names its own canary id and the restart time.
// CanaryAcrossRestart repeats CanaryAcross.Code and CanaryAcrossRestartText is
// the full dated sentence status prints.
type StatusProbes struct {
	IntervalSeconds           int                     `json:"interval_seconds"`
	Fresh                     *StatusProbe            `json:"fresh"`
	Canary                    *StatusProbe            `json:"canary"`
	SecondsSinceFreshSuccess  int64                   `json:"seconds_since_fresh_success"`
	SecondsSinceCanarySuccess int64                   `json:"seconds_since_canary_success"`
	ConsecutiveFreshFailures  int                     `json:"consecutive_fresh_failures"`
	FailureThreshold          int                     `json:"failure_threshold"`
	CanaryStream              *store.CanaryStream     `json:"canary_stream"`
	CanaryAcross              probe.CanaryObservation `json:"canary_across"`
	CanaryAcrossRestart       string                  `json:"canary_across_restart"`
	CanaryAcrossRestartText   string                  `json:"canary_across_restart_text"`
}

// StatusAuto reports the optional unattended restart.
type StatusAuto struct {
	Enabled            bool   `json:"enabled"`
	HelperInstalled    bool   `json:"helper_installed"`
	MemoryBytes        int64  `json:"memory_bytes"`
	OnTableTooLarge    bool   `json:"on_table_too_large"`
	OnProbeFailures    bool   `json:"on_probe_failures"`
	MinIntervalSeconds int    `json:"min_interval_seconds"`
	LastAutoRestartAt  string `json:"last_auto_restart_at"` // "" when never
	LastAutoReason     string `json:"last_auto_restart_reason"`
	DeferWhenBusy      bool   `json:"defer_when_busy"`
	// Pending* describe a triggered restart deferred while the machine is busy
	// ("" when none is pending).
	PendingSince   string `json:"pending_since"`
	PendingTrigger string `json:"pending_trigger"`
	PendingBusy    string `json:"pending_busy"`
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

// MarkConfigInvalid records an invalid config.json (reason from
// session.LoadConfig) on a built status: it is a reason, and it raises an ok
// verdict to "alert" (exit 1) because the user's settings are not in effect.
func MarkConfigInvalid(s *Status, reason string) {
	if reason == "" {
		return
	}
	s.ConfigError = reason
	s.Reasons = append(s.Reasons, "config invalid: "+reason)
	if s.ExitCode == 0 {
		s.ExitCode = 1
		s.Verdict = "alert"
	}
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
		s.LastRestart.Reason = current.RestartReason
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

	if s.TableTooLarge, err = buildTooLarge(st, live); err != nil {
		return s, err
	}
	if s.Probes, err = buildProbes(st, cfg, live, s.LastRestart); err != nil {
		return s, err
	}
	if s.AutoRestart, err = buildAuto(st, cfg, live); err != nil {
		return s, err
	}
	s.Churn = StatusChurn{Enabled: cfg.Churn.Enabled}
	if s.Churn.Bucket, s.Churn.Created, s.Churn.TotalCreated, err = TopChurnSource(st, now.Add(-time.Hour).Unix()); err != nil {
		return s, err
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
		if !p.PossiblyStale {
			continue
		}
		s.PossiblyStaleCount++
		switch classify.Expectation(p.Expectation) {
		case classify.Deaf:
			s.StaleDeafCount++
		case classify.Survives:
			s.StaleSurvivesCount++
		default:
			s.StaleUnknownCount++
		}
		s.StaleVerdicts.add(evidence.Verdict(p.Verdict))
	}
	s.StaleCount = s.StaleVerdicts.Stale()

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
	if s.TableTooLarge.CurrentInstanceCount > 0 {
		alert = true
		s.Reasons = append(s.Reasons, fmt.Sprintf("fseventsd logged \"event table has grown too large\" %d times this instance", s.TableTooLarge.CurrentInstanceCount))
	}
	if s.Probes.ConsecutiveFreshFailures >= s.Probes.FailureThreshold {
		alert = true
		s.Reasons = append(s.Reasons, fmt.Sprintf("%d consecutive delivery probes failed: fseventsd is not delivering file events to new streams", s.Probes.ConsecutiveFreshFailures))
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
	} else if s.StaleCount > 0 {
		stale = true
		s.Reasons = append(s.Reasons, fmt.Sprintf("%d tracked processes started before the current fseventsd instance, %d count as stale: %s (see `stalewatch stale`)",
			s.PossiblyStaleCount, s.StaleCount, s.StaleVerdicts.Text()))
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

// buildTooLarge counts the current instance's warnings (by pid, logged at or
// after its start, which guards against pid reuse) and finds the newest one.
func buildTooLarge(st *store.Store, live Live) (StatusTooLarge, error) {
	var t StatusTooLarge
	n, err := st.CountTableTooLarge(live.Instance.PID, live.Instance.StartedAt.UnixMilli())
	if err != nil {
		return t, err
	}
	t.CurrentInstanceCount = n
	latest, err := st.LatestTableTooLarge()
	if err != nil {
		return t, err
	}
	if latest != nil {
		t.LatestAt = time.UnixMilli(latest.LoggedAtMs).Format(time.RFC3339)
		t.LatestDaemonPID = latest.DaemonPID
		t.LatestMessage = latest.Message
	}
	return t, nil
}

// buildProbes gathers the newest fresh and canary results, time since each last
// succeeded, the run of fresh failures, the newest canary stream, and what the
// canary observed across the restart that created the live instance (described
// with the restart's time and previous pid from restart, already built).
func buildProbes(st *store.Store, cfg config.Config, live Live, restart StatusRestart) (StatusProbes, error) {
	p := StatusProbes{IntervalSeconds: cfg.ProbeIntervalSeconds, FailureThreshold: cfg.ProbeFailureAlertCount, SecondsSinceFreshSuccess: -1, SecondsSinceCanarySuccess: -1}
	now := live.Now.Unix()
	fresh, err := st.RecentProbes(probe.KindFresh, cfg.ProbeFailureAlertCount)
	if err != nil {
		return p, err
	}
	ok := make([]bool, len(fresh))
	for i, r := range fresh {
		ok[i] = r.OK
	}
	p.ConsecutiveFreshFailures = probe.ConsecutiveFailures(ok)
	if len(fresh) > 0 {
		p.Fresh = probeView(fresh[0], now)
	}
	canary, err := st.RecentProbes(probe.KindCanary, 1)
	if err != nil {
		return p, err
	}
	if len(canary) > 0 {
		p.Canary = probeView(canary[0], now)
	}
	if at, err := st.LastProbeSuccessAt(probe.KindFresh); err != nil {
		return p, err
	} else if at > 0 {
		p.SecondsSinceFreshSuccess = now - at
	}
	if at, err := st.LastProbeSuccessAt(probe.KindCanary); err != nil {
		return p, err
	} else if at > 0 {
		p.SecondsSinceCanarySuccess = now - at
	}

	streams, err := st.CanaryStreams()
	if err != nil {
		return p, err
	}
	if len(streams) > 0 {
		last := streams[len(streams)-1]
		p.CanaryStream = &last
	}
	canaryProbes, err := st.CanaryProbesSince(0)
	if err != nil {
		return p, err
	}
	var infos []probe.CanaryStreamInfo
	for _, c := range streams {
		infos = append(infos, probe.CanaryStreamInfo{ID: c.ID, OpenedAt: c.OpenedAt, FseventsdStartedAt: c.FseventsdStartedAt, ClosedAt: c.ClosedAt})
	}
	var pinfos []probe.CanaryProbeInfo
	for _, r := range canaryProbes {
		pinfos = append(pinfos, probe.CanaryProbeInfo{CanaryID: r.CanaryID, ProbedAt: r.ProbedAt, OK: r.OK})
	}
	p.CanaryAcross = probe.CanaryAcrossRestart(infos, pinfos, live.Instance.StartedAt.Unix())
	p.CanaryAcrossRestart = p.CanaryAcross.Code
	p.CanaryAcrossRestartText = canaryAcrossText(p.CanaryAcross, restart, live.Instance.PID)
	return p, nil
}

// canaryAcrossText is the dated sentence for the canary observation across the
// restart that created the live instance (pid livePID). It always names the
// restart time and, when a canary spanned it, that canary's id and open time,
// so it cannot be read as describing the current canary.
func canaryAcrossText(obs probe.CanaryObservation, restart StatusRestart, livePID int) string {
	restartText := fmt.Sprintf("fseventsd restart at %s", shortTime(restart.At))
	if restart.PreviousPID != nil {
		restartText += fmt.Sprintf(" (pid %d -> %d)", *restart.PreviousPID, livePID)
	}
	if obs.Code == probe.CanaryNoRestart {
		if restart.Source == "before_stalewatch" {
			return "no fseventsd restart observed yet; the current instance predates stalewatch's records"
		}
		return restartText + ": no canary stream was open across it"
	}
	canaryText := fmt.Sprintf("stream #%d (opened %s)", obs.CanaryID, format.LocalTime(obs.OpenedAt))
	switch obs.Code {
	case probe.CanaryKept:
		return fmt.Sprintf("%s: %s kept receiving events (first probe after it at %s)", restartText, canaryText, format.LocalTime(obs.FirstProbeAt))
	case probe.CanaryDeafened:
		return fmt.Sprintf("%s: %s stopped receiving events (first probe after it at %s)", restartText, canaryText, format.LocalTime(obs.FirstProbeAt))
	default:
		if obs.ClosedAt != 0 {
			return fmt.Sprintf("%s: %s was closed at %s before any probe after the restart; no observation", restartText, canaryText, format.LocalTime(obs.ClosedAt))
		}
		return fmt.Sprintf("%s: %s not probed since the restart yet", restartText, canaryText)
	}
}

func probeView(r store.ProbeRow, now int64) *StatusProbe {
	return &StatusProbe{ProbedAt: time.Unix(r.ProbedAt, 0).Format(time.RFC3339), AgeSeconds: now - r.ProbedAt, OK: r.OK,
		LatencyMs: r.LatencyMs, FseventsdPID: r.FseventsdPID, Detail: r.Detail}
}

func buildAuto(st *store.Store, cfg config.Config, live Live) (StatusAuto, error) {
	a := StatusAuto{Enabled: cfg.AutoRestart.Enabled, HelperInstalled: live.HelperInstalled, MemoryBytes: cfg.AutoRestart.MemoryBytes,
		OnTableTooLarge: cfg.AutoRestart.OnTableTooLarge, OnProbeFailures: cfg.AutoRestart.OnProbeFailures, MinIntervalSeconds: cfg.AutoRestart.MinIntervalSeconds}
	last, err := st.LatestAutoRestart()
	if err != nil {
		return a, err
	}
	if last != nil {
		a.LastAutoRestartAt = time.Unix(last.StartedAt, 0).Format(time.RFC3339)
		a.LastAutoReason = last.RestartReason
	}
	a.DeferWhenBusy = cfg.AutoRestart.DeferWhenBusy
	if v, _ := st.GetMeta(store.MetaAutoPendingSince); v != "" {
		since, _ := strconv.ParseInt(v, 10, 64)
		a.PendingSince = time.Unix(since, 0).Format(time.RFC3339)
		a.PendingTrigger, _ = st.GetMeta(store.MetaAutoPendingTrigger)
		a.PendingBusy, _ = st.GetMeta(store.MetaAutoPendingBusy)
	}
	return a, nil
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
		c.PossiblyAffected = t.ExpectedAffected
		label := evidence.Verdict(t.Verdict).Label()
		if c.PossiblyAffected {
			c.Explanation = fmt.Sprintf("%s (pid %d) started before fseventsd pid %d and is %s: %s (runtime: %s)", t.Name, t.PID, live.Instance.PID, label, t.VerdictEvidence, t.RuntimeSignal)
		} else if t.Reregistered {
			c.Explanation = fmt.Sprintf("%s (pid %d) started before fseventsd pid %d but a client-state record shows it registered with the current instance", t.Name, t.PID, live.Instance.PID)
		} else if t.PossiblyStale {
			c.Explanation = fmt.Sprintf("%s (pid %d) started before fseventsd pid %d but is not counted as stale (%s): %s (runtime: %s)", t.Name, t.PID, live.Instance.PID, label, t.VerdictEvidence, t.RuntimeSignal)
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
		if d.ExpectedAffected {
			staleDesc++
		}
	}
	ancestorStale := c.NearestTrackedAncestor != nil && c.NearestTrackedAncestor.ExpectedAffected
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
		c.Explanation = fmt.Sprintf("nearest tracked ancestor %s (pid %d) started before the current fseventsd instance and is %s: %s", a.Name, a.PID, evidence.Verdict(a.Verdict).Label(), a.VerdictEvidence)
		if staleDesc > 0 {
			c.Explanation += fmt.Sprintf("; %d tracked descendants did too", staleDesc)
		}
	case c.PossiblyAffected:
		c.Explanation = fmt.Sprintf("%d tracked descendants started before the current fseventsd instance and are confirmed or expected deaf", staleDesc)
	default:
		c.Explanation = "none of its tracked relatives is confirmed or expected deaf (started after the current fseventsd instance, alive, no watcher, unknown or expected fine)"
	}
	return c, nil
}

// RenderStatus prints the human-readable status. Each line starts with a field
// name padded to statusFieldWidth. color (format.ColorEnabled in cmd/stalewatch)
// dims the field names, colours the verdict, true alert values and the verdict
// labels; everything else stays plain.
func RenderStatus(w io.Writer, s Status, color bool) {
	fmt.Fprintf(w, "%spid %d, started %s (up %s)", statusField(color, "fseventsd"), s.Fseventsd.PID, shortTime(s.Fseventsd.StartedAt), format.HumanDuration(time.Duration(s.Fseventsd.UptimeSeconds)*time.Second))
	if !s.Fseventsd.RecordedByDaemon {
		fmt.Fprint(w, "  [not yet recorded by the daemon]")
	}
	fmt.Fprintln(w)
	if s.Memory != nil {
		fmt.Fprintf(w, "%s%s footprint (%s compressed), sampled %s ago\n", statusField(color, "memory"), format.HumanBytes(s.Memory.FootprintBytes), format.HumanBytes(s.Memory.CompressedBytes),
			format.HumanDuration(time.Duration(s.Memory.AgeSeconds)*time.Second))
		fmt.Fprintf(w, "%s%s over last hour, %s over last day\n", statusField(color, "growth"), growthText(s.Memory.GrowthBytesPerHourLast1), growthText(s.Memory.GrowthBytesPerHourLast24))
	} else {
		fmt.Fprintf(w, "%sno sample for this instance yet\n", statusField(color, "memory"))
	}
	if s.StateRecord != nil {
		owner := "current instance"
		if !s.StateRecord.FromCurrentInstance {
			owner = fmt.Sprintf("previous instance pid %d", s.StateRecord.DaemonPID)
		}
		fmt.Fprintf(w, "%sstring_table_count %d, num_clients %d at %s (%s ago, %s)\n", statusField(color, "state log"), s.StateRecord.StringTableCount, s.StateRecord.NumClients,
			shortTime(s.StateRecord.LoggedAt), format.HumanDuration(time.Duration(s.StateRecord.AgeSeconds)*time.Second), owner)
	} else {
		fmt.Fprintf(w, "%sno Global State record seen yet (they appear irregularly)\n", statusField(color, "state log"))
	}
	prev := "unknown"
	if s.LastRestart.PreviousPID != nil {
		prev = strconv.Itoa(*s.LastRestart.PreviousPID)
	}
	fmt.Fprintf(w, "%slast at %s (previous pid %s, source %s)", statusField(color, "restart"), shortTime(s.LastRestart.At), prev, s.LastRestart.Source)
	if s.LastRestart.Reason != "" {
		fmt.Fprintf(w, ": %s", s.LastRestart.Reason)
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "%smemory>%s: %s, string_table>%d: %s, notified this instance: %d\n", statusField(color, "alerts"), format.HumanBytes(s.Alerts.MemoryThresholdBytes), alertValue(color, s.Alerts.MemoryOverThreshold),
		s.Alerts.StringTableThreshold, alertValue(color, s.Alerts.StringTableOverThreshold), len(s.Alerts.Notified))
	renderNewSections(w, s, color)
	if s.Daemon.SecondsSinceLastPoll >= 0 {
		fresh := "fresh"
		if !s.Daemon.Fresh {
			fresh = "STALE: daemon may not be running"
		}
		fmt.Fprintf(w, "%spid %d, last poll %s ago (%s)\n", statusField(color, "daemon"), s.Daemon.PID, format.HumanDuration(time.Duration(s.Daemon.SecondsSinceLastPoll)*time.Second), fresh)
	} else {
		fmt.Fprintf(w, "%shas never polled\n", statusField(color, "daemon"))
	}
	fmt.Fprintf(w, "%s%d tracked alive, %d started before fseventsd, %d count as stale (run `stalewatch stale`)\n", statusField(color, "processes"),
		s.TrackedLiveCount, s.PossiblyStaleCount, s.StaleCount)
	fmt.Fprintf(w, "            %s\n", s.StaleVerdicts.Render(color))
	if c := s.Caller; c != nil {
		// "pid N" is the field name here; it is not padded to statusFieldWidth.
		fmt.Fprintf(w, "%s      %s, started %s, tracked=%v, basis=%s, possibly affected=%v\n", format.Dim(color, fmt.Sprintf("pid %d", c.PID)), c.Name, shortTime(c.StartedAt), c.Tracked, c.Basis, c.PossiblyAffected)
		fmt.Fprintf(w, "            %s\n", paintLabels(color, c.Explanation))
	}
	if s.ConfigError != "" {
		fmt.Fprintf(w, "%sconfig invalid: %s (running on the previous settings; see `stalewatch config check`)\n", statusField(color, "config"), s.ConfigError)
	}
	fmt.Fprintf(w, "%s%s (exit %d)\n", statusField(color, "verdict"), paintStatusVerdict(color, s.Verdict), s.ExitCode)
	for _, r := range s.Reasons {
		fmt.Fprintf(w, "  - %s\n", r)
	}
}

// renderNewSections prints the table-too-large, probe, canary and auto-restart
// lines; color only dims their field names.
func renderNewSections(w io.Writer, s Status, color bool) {
	t := s.TableTooLarge
	latest := "never seen"
	if t.LatestAt != "" {
		latest = fmt.Sprintf("latest %s from pid %d", shortTime(t.LatestAt), t.LatestDaemonPID)
	}
	fmt.Fprintf(w, "%s%d \"event table has grown too large\" warnings this instance (%s)\n", statusField(color, "too large"), t.CurrentInstanceCount, latest)

	p := s.Probes
	if p.IntervalSeconds == 0 {
		fmt.Fprintf(w, "%sdisabled (probe_interval_seconds is 0)\n", statusField(color, "probes"))
	} else {
		fmt.Fprintf(w, "%sfresh %s (last success %s); canary %s (last success %s)\n", statusField(color, "probes"),
			probeText(p.Fresh), sinceText(p.SecondsSinceFreshSuccess), probeText(p.Canary), sinceText(p.SecondsSinceCanarySuccess))
		if p.ConsecutiveFreshFailures > 0 {
			fmt.Fprintf(w, "            %d consecutive fresh failures (alert at %d)\n", p.ConsecutiveFreshFailures, p.FailureThreshold)
		}
	}
	// Two lines: the canary as it is now, then the dated cross-restart observation.
	switch c := p.CanaryStream; {
	case c == nil:
		fmt.Fprintf(w, "%snow: none opened yet (the daemon opens one at its first probe cycle)\n", statusField(color, "canary"))
	case c.ClosedAt != 0:
		fmt.Fprintf(w, "%snow: none open (stream #%d closed %s); the daemon opens a new one at its next probe cycle\n", statusField(color, "canary"),
			c.ID, format.LocalTime(c.ClosedAt))
	default:
		fmt.Fprintf(w, "%snow: stream #%d open since %s under fseventsd pid %d (%s)\n", statusField(color, "canary"), c.ID, format.LocalTime(c.OpenedAt), c.FseventsdPID, c.Reason)
	}
	fmt.Fprintf(w, "            across: %s\n", p.CanaryAcrossRestartText)

	a := s.AutoRestart
	helperText, autoText := "no", "disabled"
	if a.HelperInstalled {
		helperText = "yes"
	}
	if a.Enabled {
		autoText = fmt.Sprintf("enabled (memory>=%s, table_too_large=%v, probe_failures=%v, min interval %s)", format.HumanBytes(a.MemoryBytes),
			a.OnTableTooLarge, a.OnProbeFailures, format.HumanDuration(time.Duration(a.MinIntervalSeconds)*time.Second))
	}
	fmt.Fprintf(w, "%shelper installed: %s; auto-restart: %s", statusField(color, "auto"), helperText, autoText)
	if a.LastAutoRestartAt != "" {
		fmt.Fprintf(w, "; last %s (%s)", shortTime(a.LastAutoRestartAt), a.LastAutoReason)
	}
	fmt.Fprintln(w)
	if a.PendingSince != "" {
		fmt.Fprintf(w, "            PENDING since %s (%s), deferred while busy: %s\n", shortTime(a.PendingSince), a.PendingTrigger, a.PendingBusy)
	}

	c := s.Churn
	switch {
	case !c.Enabled:
		fmt.Fprintf(w, "%sdisabled (churn.enabled is false)\n", statusField(color, "churn"))
	case c.Bucket == "":
		fmt.Fprintf(w, "%sno new paths recorded in the last hour\n", statusField(color, "churn"))
	default:
		fmt.Fprintf(w, "%stop source last hour: %s (%d of %d new paths; see `stalewatch churn`)\n", statusField(color, "churn"), format.ShortPath(c.Bucket), c.Created, c.TotalCreated)
	}
}

// statusFieldWidth is the column the status values start at.
const statusFieldWidth = 12

// statusField returns a status field name padded to statusFieldWidth, with
// only the name (not the padding) dimmed so alignment is unchanged.
func statusField(color bool, name string) string {
	pad := statusFieldWidth - len(name)
	if pad < 1 {
		pad = 1
	}
	return format.Dim(color, name) + strings.Repeat(" ", pad)
}

// alertValue prints an alert flag as true/false, true in red.
func alertValue(color bool, on bool) string {
	if on {
		return format.Red(color, "true")
	}
	return "false"
}

// paintStatusVerdict colours the overall verdict: ok green, possibly_stale
// yellow, alert and error red.
func paintStatusVerdict(color bool, verdict string) string {
	switch verdict {
	case "ok":
		return format.Green(color, verdict)
	case "possibly_stale":
		return format.Yellow(color, verdict)
	case "alert", "error":
		return format.Red(color, verdict)
	}
	return verdict
}

// labelVerdicts lists the verdicts whose labels paintLabels colours inside
// free text, longest label first so "expected deaf" is matched before a
// shorter label could match inside it.
var labelVerdicts = []evidence.Verdict{evidence.ConfirmedDeaf, evidence.ExpectedDeaf, evidence.Survives,
	evidence.NoWatcher, evidence.Unknown, evidence.Alive}

// paintLabels colours every verdict label found in text (the status --pid
// explanation, built plain because it also goes into --json). Labels are
// replaced in one left-to-right pass so an inserted escape code is never
// matched again, and only as whole words ("keepalived" is left alone).
// Returns text unchanged when color is off.
func paintLabels(color bool, text string) string {
	if !color {
		return text
	}
	var out strings.Builder
	for i := 0; i < len(text); {
		matched := false
		for _, v := range labelVerdicts {
			label := v.Label()
			end := i + len(label)
			if strings.HasPrefix(text[i:], label) && (i == 0 || !isWordByte(text[i-1])) && (end == len(text) || !isWordByte(text[end])) {
				out.WriteString(paintVerdict(true, v, label))
				i += len(label)
				matched = true
				break
			}
		}
		if !matched {
			out.WriteByte(text[i])
			i++
		}
	}
	return out.String()
}

// isWordByte reports whether b is part of a word (letter, digit, underscore).
func isWordByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func probeText(p *StatusProbe) string {
	if p == nil {
		return "not run yet"
	}
	ago := format.HumanDuration(time.Duration(p.AgeSeconds) * time.Second)
	if p.OK {
		return fmt.Sprintf("ok %dms %s ago", p.LatencyMs, ago)
	}
	return fmt.Sprintf("FAILED %s ago (%s)", ago, p.Detail)
}

func sinceText(sec int64) string {
	if sec < 0 {
		return "never"
	}
	return format.HumanDuration(time.Duration(sec)*time.Second) + " ago"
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
