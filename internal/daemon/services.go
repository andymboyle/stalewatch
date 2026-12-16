// services.go is the daemon side of service bouncing. The daemon is the single
// database writer, so it stores every outcome: directly for bounces it runs
// itself after an automatic restart, and by ingesting the JSON-lines marker
// file for bounces run by the CLI (`stalewatch restart --bounce`,
// `stalewatch services bounce`). Selection and execution live in
// internal/services.
package daemon

import (
	"log/slog"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/services"
	"github.com/andymboyle/stalewatch/internal/store"
)

// ingestServiceOutcomes stores outcomes the CLI appended to the marker file.
// The file is re-read every poll; duplicates are ignored by the store.
func ingestServiceOutcomes(st *store.Store, paths config.Paths, logger *slog.Logger) {
	outcomes, problems, err := services.ReadOutcomes(services.MarkerPath(paths.DataDir))
	if err != nil {
		logger.Error("read service outcome marker failed", "err", err.Error())
	}
	for _, p := range problems {
		logger.Warn("bad service outcome line", "problem", p)
	}
	for _, o := range outcomes {
		inserted, err := st.InsertServiceOutcome(o)
		if err != nil {
			logger.Error("store service outcome failed", "service", o.Name, "err", err.Error())
			continue
		}
		if inserted {
			logger.Info("service outcome recorded", "service", o.Name, "trigger", o.Trigger, "status", o.Status, "skip_reason", o.SkipReason,
				"exit_code", o.ExitCode, "duration_ms", o.DurationMs, "verify", o.VerifyStatus)
		}
	}
}

// bounceAfterAutoRestart runs the declared services for an automatic restart
// whose new fseventsd started at restartAt, stores the outcomes and returns the
// summary line ("" when nothing was declared or the bounce could not run).
func bounceAfterAutoRestart(st *store.Store, cfg config.Config, logger *slog.Logger, restartAt int64) string {
	if !cfg.AutoRestart.BounceServices || len(cfg.Services) == 0 {
		return ""
	}
	running, err := services.RunningProcs()
	if err != nil {
		logger.Error("service bounce: process list failed", "err", err.Error())
		return ""
	}
	plans := services.Select(cfg.Services, running, restartAt)
	env, err := services.CurrentEnv()
	if err != nil {
		logger.Error("service bounce: user lookup failed", "err", err.Error())
		return ""
	}
	logger.Info("bouncing services after auto-restart", "declared", len(cfg.Services))
	outcomes, err := services.Bounce(plans, services.ExecRunner, env, "auto", time.Now())
	if err != nil {
		logger.Error("service bounce refused", "err", err.Error())
		return ""
	}
	for _, o := range outcomes {
		if _, err := st.InsertServiceOutcome(o); err != nil {
			logger.Error("store service outcome failed", "service", o.Name, "err", err.Error())
		}
		logger.Info("service bounced", "service", o.Name, "status", o.Status, "skip_reason", o.SkipReason, "exit_code", o.ExitCode,
			"duration_ms", o.DurationMs, "verify", o.VerifyStatus)
	}
	return services.SummaryLine(outcomes)
}
