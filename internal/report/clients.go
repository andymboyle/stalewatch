// clients.go implements `stalewatch clients`: the most recent "FSEvents Client State"
// record. fseventsd writes these on its own schedule (a handful per week) and they
// cannot be requested without root, so the output is always a point-in-time record,
// possibly from an earlier fseventsd instance.
package report

import (
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/andymboyle/stalewatch/internal/format"
	"github.com/andymboyle/stalewatch/internal/store"
)

// ClientsSchema versions the --json shape.
const ClientsSchema = "stalewatch.clients.v1"

// ClientsReport is the `stalewatch clients` result and its JSON shape. Dump is nil when no
// client record has been seen.
type ClientsReport struct {
	Schema              string            `json:"schema"`
	GeneratedAt         string            `json:"generated_at"`
	Note                string            `json:"note"`
	LoggedAt            string            `json:"logged_at,omitempty"`
	AgeSeconds          int64             `json:"age_seconds,omitempty"`
	DaemonPID           int               `json:"daemon_pid,omitempty"`
	FromCurrentInstance bool              `json:"from_current_instance"`
	ClientCount         int               `json:"client_count"`
	Clients             []store.ClientRow `json:"clients"`
}

// BuildClients loads the latest dump.
func BuildClients(st *store.Store, live Live) (ClientsReport, error) {
	r := ClientsReport{Schema: ClientsSchema, GeneratedAt: live.Now.Format(time.RFC3339), Clients: []store.ClientRow{},
		Note: "Point-in-time record logged by fseventsd itself; it cannot be refreshed on demand without root."}
	dump, rows, err := st.LatestClientDump()
	if err != nil {
		return r, err
	}
	if dump == nil {
		r.Note = "No FSEvents Client State record seen yet. fseventsd logs one only occasionally; stalewatch backfills 7 days on first start."
		return r, nil
	}
	r.LoggedAt = time.UnixMilli(dump.LoggedAtMs).Format(time.RFC3339)
	r.AgeSeconds = live.Now.Unix() - dump.LoggedAtMs/1000
	r.DaemonPID = dump.DaemonPID
	r.FromCurrentInstance = dump.DaemonPID == live.Instance.PID
	r.ClientCount = len(rows)
	r.Clients = rows
	return r, nil
}

// RenderClients prints one line per client plus its watched paths.
func RenderClients(w io.Writer, r ClientsReport) {
	if r.LoggedAt == "" {
		fmt.Fprintln(w, r.Note)
		return
	}
	owner := "current fseventsd instance"
	if !r.FromCurrentInstance {
		owner = fmt.Sprintf("EARLIER fseventsd instance pid %d", r.DaemonPID)
	}
	fmt.Fprintf(w, "Client state logged %s (%s ago) by %s; %d clients.\n", shortTime(r.LoggedAt), format.HumanDuration(time.Duration(r.AgeSeconds)*time.Second), owner, r.ClientCount)
	fmt.Fprintf(w, "%s\n\n", r.Note)
	fmt.Fprintf(w, "%7s  %-22s %9s %9s %10s %4s  %s\n", "PID", "NAME", "QUEUED", "MAX", "ALLOC", "EXCL", "PATHS")
	for _, c := range r.Clients {
		var shown []string
		for i, p := range c.Paths {
			if i == 2 {
				shown = append(shown, fmt.Sprintf("+%d more", len(c.Paths)-2))
				break
			}
			shown = append(shown, format.ShortPath(p))
		}
		fmt.Fprintf(w, "%7d  %-22s %9d %9d %10s %4d  %s\n", c.PID, truncateName(c.Name, 22), c.NumEvents, c.MaxEvents, format.HumanBytes(c.AllocatedBytes), c.ExclusionCount, strings.Join(shown, ", "))
	}
}
