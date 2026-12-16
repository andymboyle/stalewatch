// services.go implements `stalewatch services`: the declared services (config
// key "services") with the last recorded bounce outcome of each. Outcomes are
// written by the daemon, so this works from the database only; when the daemon
// has never run (no database) the services are listed without outcomes.
package report

import (
	"fmt"
	"io"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/store"
)

// ServicesSchema versions the --json shape.
const ServicesSchema = "stalewatch.services.v1"

// ServicesReport is the `stalewatch services` result and its JSON shape.
type ServicesReport struct {
	Schema         string        `json:"schema"`
	GeneratedAt    string        `json:"generated_at"`
	BounceOnAuto   bool          `json:"bounce_after_auto_restart"`
	Services       []ServiceView `json:"services"`
	OutcomesSource string        `json:"outcomes_source"` // database | no_database
}

// ServiceView is one declared service and its last outcome (nil when none).
type ServiceView struct {
	config.Service
	Last *store.ServiceOutcome `json:"last_outcome"`
}

// BuildServices lists cfg.Services with their last outcomes; st may be nil.
func BuildServices(st *store.Store, cfg config.Config, now time.Time) (ServicesReport, error) {
	r := ServicesReport{Schema: ServicesSchema, GeneratedAt: now.Format(time.RFC3339), BounceOnAuto: cfg.AutoRestart.BounceServices,
		Services: []ServiceView{}, OutcomesSource: "no_database"}
	if st != nil {
		r.OutcomesSource = "database"
	}
	for _, s := range cfg.Services {
		v := ServiceView{Service: s}
		if st != nil {
			last, err := st.LatestServiceOutcome(s.Name)
			if err != nil {
				return r, err
			}
			v.Last = last
		}
		r.Services = append(r.Services, v)
	}
	return r, nil
}

// RenderServices prints the human list.
func RenderServices(w io.Writer, r ServicesReport) {
	if len(r.Services) == 0 {
		fmt.Fprintln(w, "no services declared (add them to the \"services\" list in the config; see `stalewatch services check`)")
		return
	}
	fmt.Fprintf(w, "bounce after automatic restarts: %v (auto_restart.bounce_services)\n", r.BounceOnAuto)
	for _, s := range r.Services {
		fmt.Fprintf(w, "%s\n  restart: %s\n", s.Name, s.Restart)
		if s.Dir != "" {
			fmt.Fprintf(w, "  dir:     %s\n", s.Dir)
		}
		if s.Match != "" {
			fmt.Fprintf(w, "  match:   %s\n", s.Match)
		}
		if s.Verify != "" {
			fmt.Fprintf(w, "  verify:  %s\n", s.Verify)
		}
		switch {
		case s.Last == nil:
			fmt.Fprintln(w, "  last:    never bounced")
		case s.Last.Status == "skipped":
			fmt.Fprintf(w, "  last:    %s (%s) skipped: %s\n", time.UnixMilli(s.Last.RunAtMs).Format("2006-01-02 15:04:05"), s.Last.Trigger, s.Last.SkipReason)
		default:
			verify := ""
			if s.Last.VerifyStatus != "" {
				verify = fmt.Sprintf(", verify %s", s.Last.VerifyStatus)
			}
			fmt.Fprintf(w, "  last:    %s (%s) %s, exit %d in %dms%s\n", time.UnixMilli(s.Last.RunAtMs).Format("2006-01-02 15:04:05"), s.Last.Trigger,
				s.Last.Status, s.Last.ExitCode, s.Last.DurationMs, verify)
		}
	}
}
