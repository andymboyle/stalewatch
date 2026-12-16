// gather.go is the I/O half of the session package: it reads the process table
// result and the daemon's database into Inputs. It never writes anything; the
// database is opened read-only by the caller (store.OpenReader).
package session

import (
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/evidence"
	"github.com/andymboyle/stalewatch/internal/probe"
	"github.com/andymboyle/stalewatch/internal/store"
)

// Locate finds the session and the live fseventsd in table. sessionPID > 0
// overrides the parent walk (the STALEWATCH_SESSION_PID debugging override); the
// pid must still be in the table. A missing session is not an error (Facts just
// never says "stale"); a missing fseventsd is, because nothing can be judged.
func Locate(table ProcTable, parentPID, sessionPID int) (fsev Proc, sess Proc, found bool, err error) {
	fsev, ok := FindFseventsd(table)
	if !ok {
		return Proc{}, Proc{}, false, errors.New("fseventsd not found in the process table")
	}
	if sessionPID > 0 {
		sess, found = table[sessionPID]
		if !found {
			return fsev, Proc{}, false, fmt.Errorf("session pid %d (STALEWATCH_SESSION_PID) is not running", sessionPID)
		}
		return fsev, sess, true, nil
	}
	sess, found = FindSession(table, parentPID)
	return fsev, sess, found, nil
}

// LoadConfig is how every reader (status, doctor, hook, status line) gets its
// config: config.json when valid, else the config the daemon is running with
// (meta daemon_config), else the defaults. The second value is "" when the file
// is valid, else the reason, which callers show as "config invalid: <reason>".
func LoadConfig(st *store.Store, path string) (config.Config, string, error) {
	fallback, err := st.GetMeta(store.MetaDaemonConfig)
	if err != nil {
		return config.Default(), "", err
	}
	cfg, problem := config.LoadWithFallback(path, fallback)
	if problem != nil {
		return cfg, problem.Error(), nil
	}
	return cfg, "", nil
}

// Gather reads the database for the live instance fsev. The instance row is
// matched on (pid, start time) so a database that has not yet seen a fresh
// restart reports no memory sample rather than the previous instance's.
func Gather(st *store.Store, cfg config.Config, now time.Time, fsev, sess Proc, sessFound bool) (Inputs, error) {
	in := Inputs{Now: now, Cfg: cfg, Fseventsd: fsev, Session: sess, SessionFound: sessFound, FootprintBytes: -1, StringTableCount: -1}
	startUnix := fsev.StartedAt.Unix()

	instances, err := st.Instances()
	if err != nil {
		return in, err
	}
	for _, inst := range instances {
		if inst.PID != fsev.PID || inst.StartedAt != startUnix {
			continue
		}
		in.InstanceRecorded = true
		in.RestartSource = inst.RestartSource
		in.RestartReason = inst.RestartReason
		m, err := st.LatestMemorySample(inst.ID)
		if err != nil {
			return in, err
		}
		if m != nil {
			in.FootprintBytes = m.FootprintBytes
		}
	}

	g, err := st.LatestGlobalState()
	if err != nil {
		return in, err
	}
	if g != nil && g.DaemonPID == fsev.PID && g.LoggedAtMs >= startUnix*1000 {
		in.StringTableCount = g.StringTableCount
	}

	if in.TableTooLargeCount, err = st.CountTableTooLarge(fsev.PID, startUnix*1000); err != nil {
		return in, err
	}

	// Watcher evidence for the session (written by the daemon; read only here).
	if sessFound {
		sessStart := sess.StartedAt.Unix()
		if in.SessionEvidence, err = st.ProcessEvidenceFor(sess.PID, sessStart); err != nil {
			return in, err
		}
		present, err := st.ClientPIDsLoggedBy(fsev.PID, startUnix*1000)
		if err != nil {
			return in, err
		}
		complete, completePIDs, err := st.LatestCompleteClientDump(fsev.PID, startUnix*1000)
		if err != nil {
			return in, err
		}
		in.SessionDump, in.SessionDumpAtMs = evidence.DumpFacts(present, complete, completePIDs, sess.PID, sessStart)
	}

	fresh, err := st.RecentProbes(probe.KindFresh, cfg.ProbeFailureAlertCount)
	if err != nil {
		return in, err
	}
	ok := make([]bool, len(fresh))
	for i, r := range fresh {
		ok[i] = r.OK
	}
	in.ConsecutiveProbeFailures = probe.ConsecutiveFailures(ok)

	v, err := st.GetMeta(store.MetaLastPollAt)
	if err != nil {
		return in, err
	}
	if v != "" {
		in.LastPollAt, _ = strconv.ParseInt(v, 10, 64)
	}
	return in, nil
}
