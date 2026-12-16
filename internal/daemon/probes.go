// probes.go is the daemon side of the delivery probes and the unattended
// restart: it runs probe cycles, keeps the canary stream open (re-opening it when
// it goes deaf), stores every result, and acts on autorestart.Decide. The logic
// that decides anything lives in internal/probe and internal/autorestart; this
// file only performs side effects and records them.
package daemon

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/andymboyle/stalewatch/internal/autorestart"
	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/fseventsd"
	"github.com/andymboyle/stalewatch/internal/helper"
	"github.com/andymboyle/stalewatch/internal/probe"
	"github.com/andymboyle/stalewatch/internal/report"
	"github.com/andymboyle/stalewatch/internal/store"
)

// Canary open reasons stored in canary_streams.reason.
const (
	CanaryReasonStart = "daemon_start"
	CanaryReasonDeaf  = "reopened_deaf"
	CanaryReasonRetry = "retry_after_open_failure"
	// CanaryReasonRestart: the canary was opened under an earlier fseventsd
	// instance; after its first probe under the new instance (which records the
	// cross-restart observation) it is replaced, defensively, whatever that probe
	// showed. See probeCycle.
	CanaryReasonRestart = "reopened_after_restart"
)

// runProbes runs one probe cycle when due (interval elapsed, a restart was just
// detected, or probeSoon is set) and returns the current run of consecutive
// fresh-probe failures from the store (also when no probe ran this poll).
func runProbes(st *store.Store, cfg config.Config, paths config.Paths, logger *slog.Logger, state *pollState, inst store.Instance, isRestart bool, now time.Time) int {
	if cfg.ProbeIntervalSeconds > 0 {
		due := state.lastProbeAt.IsZero() || now.Sub(state.lastProbeAt) >= time.Duration(cfg.ProbeIntervalSeconds)*time.Second || isRestart || state.probeSoon
		if due {
			probeCycle(st, cfg, paths, logger, state, inst, now)
			state.lastProbeAt = now
			state.probeSoon = false
		}
	}
	return consecutiveFreshFailures(st, logger, cfg.ProbeFailureAlertCount)
}

// probeCycle opens the canary if needed, runs the cycle, stores both results and
// re-opens the canary when it is deaf or when it predates the current fseventsd
// instance.
//
// The canary must not be trusted across a restart even though its scheduling
// (a dispatch queue; see internal/probe/fsevents_darwin.go) is the shape that
// survived every measured restart (docs/COMPATIBILITY.md): that survival is a
// measurement on one macOS version, not a guarantee. So the first cycle under a
// new instance probes the old canary (recording what it observed across the
// restart, the evidence status reports) and then replaces it with a stream opened
// under the new instance.
func probeCycle(st *store.Store, cfg config.Config, paths config.Paths, logger *slog.Logger, state *pollState, inst store.Instance, now time.Time) {
	if state.canary == nil {
		reason := CanaryReasonStart
		if state.canaryID != 0 || !state.lastProbeAt.IsZero() {
			reason = CanaryReasonRetry
		}
		openCanary(st, paths, logger, state, inst, reason, now)
	}
	timeout := time.Duration(cfg.ProbeTimeoutSeconds) * time.Second
	c := probe.RunCycle(paths.ProbeDir, state.openStream, state.canary, timeout, 10*time.Millisecond)

	if err := st.InsertProbe(store.ProbeRow{ProbedAt: now.Unix(), Kind: probe.KindFresh, OK: c.Fresh.OK, LatencyMs: c.Fresh.LatencyMs, FseventsdPID: inst.PID, Detail: c.Fresh.Detail}); err != nil {
		logger.Error("store probe failed", "kind", probe.KindFresh, "err", err.Error())
	}
	attrs := []any{"fseventsd_pid", inst.PID, "fresh_ok", c.Fresh.OK, "fresh_latency_ms", c.Fresh.LatencyMs}
	if c.Canary != nil {
		if err := st.InsertProbe(store.ProbeRow{ProbedAt: now.Unix(), Kind: probe.KindCanary, OK: c.Canary.OK, LatencyMs: c.Canary.LatencyMs, FseventsdPID: inst.PID, CanaryID: state.canaryID, Detail: c.Canary.Detail}); err != nil {
			logger.Error("store probe failed", "kind", probe.KindCanary, "err", err.Error())
		}
		attrs = append(attrs, "canary_id", state.canaryID, "canary_ok", c.Canary.OK, "canary_latency_ms", c.Canary.LatencyMs)
	}
	if c.Fresh.OK {
		logger.Info("probe done", attrs...)
	} else {
		logger.Warn("probe failed: fresh FSEvents stream got no event", append(attrs, "detail", c.Fresh.Detail)...)
	}

	if probe.CanaryDeaf(c) {
		logger.Warn("canary stream deaf while a fresh stream works; re-opening it", "canary_id", state.canaryID, "fseventsd_pid", inst.PID)
		closeCanary(st, logger, state, "deaf")
		openCanary(st, paths, logger, state, inst, CanaryReasonDeaf, now)
		return
	}
	if state.canary != nil && state.canaryInstStartedAt < inst.StartedAt {
		logger.Info("canary stream predates the current fseventsd; re-opening it after recording its cross-restart probe",
			"canary_id", state.canaryID, "canary_ok", c.Canary != nil && c.Canary.OK, "fseventsd_pid", inst.PID)
		closeCanary(st, logger, state, "fseventsd restarted")
		openCanary(st, paths, logger, state, inst, CanaryReasonRestart, now)
	}
}

// openCanary opens the long-lived stream and records it. On failure the canary
// stays nil and the next cycle retries.
func openCanary(st *store.Store, paths config.Paths, logger *slog.Logger, state *pollState, inst store.Instance, reason string, now time.Time) {
	w, err := state.openStream(paths.ProbeDir)
	if err != nil {
		logger.Error("open canary stream failed", "err", err.Error())
		return
	}
	id, err := st.InsertCanaryStream(store.CanaryStream{OpenedAt: now.Unix(), FseventsdPID: inst.PID, FseventsdStartedAt: inst.StartedAt, Reason: reason})
	if err != nil {
		logger.Error("record canary stream failed", "err", err.Error())
	}
	state.canary, state.canaryID, state.canaryInstStartedAt = w, id, inst.StartedAt
	logger.Info("canary stream opened", "canary_id", id, "reason", reason, "fseventsd_pid", inst.PID)
}

// closeCanary closes the canary stream, if any, and marks its row closed.
func closeCanary(st *store.Store, logger *slog.Logger, state *pollState, why string) {
	if state.canary == nil {
		return
	}
	state.canary.Close()
	if err := st.CloseCanaryStream(state.canaryID, time.Now().Unix()); err != nil {
		logger.Error("record canary close failed", "err", err.Error())
	}
	logger.Info("canary stream closed", "canary_id", state.canaryID, "why", why)
	state.canary = nil
}

// consecutiveFreshFailures reads the newest fresh results; only `limit` are
// needed to know whether the alert threshold is reached.
func consecutiveFreshFailures(st *store.Store, logger *slog.Logger, limit int) int {
	rows, err := st.RecentProbes(probe.KindFresh, limit)
	if err != nil {
		logger.Error("read recent probes failed", "err", err.Error())
		return 0
	}
	ok := make([]bool, len(rows))
	for i, r := range rows {
		ok[i] = r.OK
	}
	return probe.ConsecutiveFailures(ok)
}

// maybeAutoRestart evaluates the auto-restart rules and acts on them. The helper
// check runs `sudo -n -l`, so it is done only when a trigger has fired: Decide is
// first asked as if the helper were present, and only a non-"none" answer leads
// to the real check and a second, authoritative Decide. The busy snapshot (one ps
// call plus vm.loadavg) is likewise taken only when a restart would otherwise go
// ahead.
//
// Deferral bookkeeping lives in meta (pending since, trigger, busy summary) so a
// daemon restart does not reset the max_defer_seconds clock. A deferral is
// logged once per change of busy summary, not every poll.
func maybeAutoRestart(st *store.Store, cfg config.Config, logger *slog.Logger, notify Notifier, state *pollState, inst store.Instance, live fseventsd.Instance,
	tooLarge, probeFailures int, now time.Time) {
	if !cfg.AutoRestart.Enabled {
		return
	}
	lastStr, _ := st.GetMeta(store.MetaLastAutoRestartAttemptAt)
	lastAttempt, _ := strconv.ParseInt(lastStr, 10, 64)
	pendingStr, _ := st.GetMeta(store.MetaAutoPendingSince)
	pendingSince, _ := strconv.ParseInt(pendingStr, 10, 64)
	in := autorestart.Input{Cfg: cfg.AutoRestart, ProbeFailureThreshold: cfg.ProbeFailureAlertCount, HelperInstalled: true,
		FootprintBytes: state.lastFootprint, TableTooLargeThisInst: tooLarge, ConsecutiveProbeFailures: probeFailures, LastAttemptAt: lastAttempt,
		Now: now.Unix(), PendingSince: pendingSince}
	if autorestart.Decide(in).Action == autorestart.ActionNone {
		if pendingSince != 0 {
			logger.Info("pending auto-restart cleared: no trigger fires any more", "pending_since", time.Unix(pendingSince, 0).Format(time.RFC3339))
			clearPending(st, logger)
		}
		return
	}
	in.HelperInstalled = helper.Installed(helper.ExecRunner)
	if cfg.AutoRestart.DeferWhenBusy && autorestart.Decide(in).Action == autorestart.ActionRestart {
		in.Busy = busyNow(cfg, logger)
	}
	d := autorestart.Decide(in)
	switch d.Action {
	case autorestart.ActionNoHelper:
		raiseAlert(st, logger, notify, inst.ID, AlertAutoRestartBlocked, now,
			"auto-restart blocked: helper not installed",
			fmt.Sprintf("Wanted to restart fseventsd (%s) but the sudoers helper is missing. Run: stalewatch install-helper, or restart by hand: stalewatch restart", d.Reason))
		return
	case autorestart.ActionMinInterval:
		logger.Debug("auto-restart wanted but within min interval", "trigger", d.Trigger, "last_attempt_at", lastAttempt)
		return
	case autorestart.ActionDefer:
		recordDeferral(st, logger, d, in, now)
		return
	case autorestart.ActionRestart:
	default:
		return
	}

	// Record the attempt first: min_interval counts from attempts, so a failing
	// sudo is tried at most once per interval.
	if err := st.SetMeta(store.MetaLastAutoRestartAttemptAt, strconv.FormatInt(now.Unix(), 10)); err != nil {
		logger.Error("record auto-restart attempt failed; not restarting", "err", err.Error())
		return
	}
	groups, affected, err := report.AffectedNow(cfg)
	if err != nil {
		logger.Error("auto-restart snapshot failed", "err", err.Error())
	}
	var snapshot []string
	for _, g := range groups {
		for _, p := range g.Processes {
			snapshot = append(snapshot, fmt.Sprintf("%d %s tty=%s worktree=%s", p.PID, p.Name, p.TTY, p.Worktree))
		}
	}
	reason := d.Trigger + ": " + d.Reason
	if d.DeferredSeconds > 0 {
		reason += fmt.Sprintf("; deferred %s waiting for a quiet moment", time.Duration(d.DeferredSeconds)*time.Second)
	}
	if d.Forced != "" {
		reason += fmt.Sprintf("; forced (%s) while busy: %s", d.Forced, d.BusyReason)
	}
	clearPending(st, logger)
	logger.Warn("auto-restarting fseventsd", "trigger", d.Trigger, "reason", d.Reason, "deferred_s", d.DeferredSeconds, "forced", d.Forced,
		"busy", d.BusyReason, "old_pid", inst.PID, "affected_count", affected, "affected", snapshot)

	deps := autorestart.Deps{
		Kill:            func() error { return helper.Kill(helper.ExecRunner) },
		CurrentInstance: fseventsd.CurrentInstance,
		Sleep:           time.Sleep,
	}
	fresh, err := autorestart.Execute(live, deps, 90*time.Second)
	if err != nil {
		logger.Error("auto-restart failed", "trigger", d.Trigger, "err", err.Error())
		raiseAlert(st, logger, notify, inst.ID, AlertAutoRestartFailed, now,
			"auto-restart of fseventsd failed",
			fmt.Sprintf("Tried to restart fseventsd (%s) and failed: %v. Will not retry for %s. Run: stalewatch restart", d.Reason, err, time.Duration(cfg.AutoRestart.MinIntervalSeconds)*time.Second))
		return
	}
	after := time.Now()
	newInst, _, err := st.RecordInstance(fresh.PID, fresh.StartedAt.Unix(), after.Unix())
	if err != nil {
		logger.Error("record auto-restarted instance failed", "err", err.Error())
		return
	}
	if err := st.MarkRestartSource(fresh.PID, fresh.StartedAt.Unix(), store.SourceAuto, reason); err != nil {
		logger.Error("label auto-restarted instance failed", "err", err.Error())
	}
	logger.Warn("auto-restart done", "old_pid", inst.PID, "new_pid", fresh.PID, "trigger", d.Trigger, "possibly_stale", affected)
	state.probeSoon = true
	state.churnReopen = true
	state.lastFootprint = -1
	bounced := bounceAfterAutoRestart(st, cfg, logger, fresh.StartedAt.Unix())
	if bounced != "" {
		bounced = " Services: " + bounced + "."
	}
	// The auto_restart notification replaces the generic restart one for the new
	// instance; claiming AlertRestart too keeps it from firing later.
	_, _ = st.ClaimAlert(store.Alert{InstanceID: newInst.ID, Kind: AlertRestart, SentAt: after.Unix(), Detail: "auto-restart"})
	raiseAlert(st, logger, notify, newInst.ID, AlertAutoRestart, after,
		"restarted fseventsd",
		fmt.Sprintf("Restarted fseventsd automatically (%s). New pid %d. %d processes are now possibly stale; run `stalewatch stale`.%s", reason, fresh.PID, affected, bounced))
}

// busyNow takes the busy snapshot; on error it logs and reports not busy (the
// restart then proceeds as it would without the quiet-moment rule).
func busyNow(cfg config.Config, logger *slog.Logger) []autorestart.Busy {
	matchers, err := autorestart.CompileBusy(cfg.AutoRestart.BusyPatterns)
	if err != nil {
		logger.Error("busy patterns invalid; not deferring", "err", err.Error())
		return nil
	}
	snap, err := autorestart.Gather()
	if err != nil {
		logger.Error("busy snapshot failed; not deferring", "err", err.Error())
		return nil
	}
	return autorestart.Classify(snap, matchers, cfg.AutoRestart.BusyLoadFraction, os.Getpid())
}

// recordDeferral stores the pending state and logs when the busy summary changed.
func recordDeferral(st *store.Store, logger *slog.Logger, d autorestart.Decision, in autorestart.Input, now time.Time) {
	if in.PendingSince == 0 {
		_ = st.SetMeta(store.MetaAutoPendingSince, strconv.FormatInt(now.Unix(), 10))
	}
	_ = st.SetMeta(store.MetaAutoPendingTrigger, d.Trigger+": "+d.Reason)
	summary := autorestart.Summary(in.Busy)
	prev, _ := st.GetMeta(store.MetaAutoPendingBusy)
	if summary == prev {
		return
	}
	_ = st.SetMeta(store.MetaAutoPendingBusy, summary)
	logger.Warn("auto-restart deferred: machine busy", "trigger", d.Trigger, "reason", d.Reason, "busy", d.BusyReason,
		"deferred_s", d.DeferredSeconds, "max_defer_s", in.Cfg.MaxDeferSeconds)
}

// clearPending forgets a deferred restart.
func clearPending(st *store.Store, logger *slog.Logger) {
	for _, k := range []string{store.MetaAutoPendingSince, store.MetaAutoPendingTrigger, store.MetaAutoPendingBusy} {
		if err := st.SetMeta(k, ""); err != nil {
			logger.Error("clear pending auto-restart failed", "key", k, "err", err.Error())
		}
	}
}
