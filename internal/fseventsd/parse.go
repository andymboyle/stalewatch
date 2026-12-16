// parse.go turns raw command output about fseventsd into typed values. It never
// executes anything; collect.go runs the commands and hands their output here, so
// every parser is testable against fixtures in testdata/.
//
// Inputs handled:
//   - `top -l 1 -pid N -stats pid,mem,cmprs`   -> MemorySample
//   - `ps -o lstart=`                          -> start time
//   - `/usr/bin/log show --style compact ...`  -> GlobalState / ClientDump records
//     and "event table has grown too large" warnings (TableTooLarge)
package fseventsd

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Instance identifies one running fseventsd process. A different (PID, StartedAt)
// pair than last time means launchd restarted the daemon.
type Instance struct {
	PID       int
	StartedAt time.Time
}

// MemorySample is the footprint Activity Monitor shows (top MEM) plus the part of
// it that is compressed (top CMPRS). Both in bytes.
type MemorySample struct {
	FootprintBytes  int64
	CompressedBytes int64
}

// GlobalState is one "FSEvents Global State" log record.
type GlobalState struct {
	LoggedAt         time.Time
	DaemonPID        int
	NumClients       int64
	StringTableCount int64
	CurrEventID      int64
}

// Client is one entry of an "FSEvents Client State" record. Fields absent from the
// record are zero, except UID which is -1 when the record does not say.
type Client struct {
	PID            int
	Name           string
	UID            int
	Flags          int64
	Paths          []string
	ExclusionCount int
	NumEvents      int64
	MaxEvents      int64
	AllocatedBytes int64
}

// ClientDump is one "FSEvents Client State" log record: a point-in-time list of
// every registered FSEvents client. NumClients is the num_clients of the
// global_state dictionary embedded in the same record (-1 when absent); when it
// equals len(Clients) the dump is complete, so a pid missing from it has no
// stream registered with that fseventsd.
type ClientDump struct {
	LoggedAt   time.Time
	DaemonPID  int
	Clients    []Client
	NumClients int64
}

// TableTooLarge is one fseventsd warning that its event table has grown too large,
// the condition other fseventsd watchdogs restart on. Message keeps the whole
// entry text (first line plus any continuation lines), trimmed.
type TableTooLarge struct {
	LoggedAt  time.Time
	DaemonPID int
	Message   string
}

// TableTooLargePhrase is matched case-insensitively against each log entry. The
// exact wording is unconfirmed on this machine (no such line was logged in the
// 7 days checked), so the match is on the distinctive core of the phrase rather
// than the whole sentence. LogPredicate uses the same phrase.
const TableTooLargePhrase = "grown too large"

// StateLog is everything parsed from one `log show` run. Problems lists records
// that were recognised but could not be parsed (for example a truncated body).
type StateLog struct {
	Globals  []GlobalState
	Dumps    []ClientDump
	TooLarge []TableTooLarge
	Problems []string
}

var topMemValue = regexp.MustCompile(`^(\d+(?:\.\d+)?)([BKMGT]?)[+-]?$`)

// ParseTop extracts the MEM and CMPRS columns for pid from `top` output.
func ParseTop(output string, pid int) (MemorySample, error) {
	want := strconv.Itoa(pid)
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[0] != want {
			continue
		}
		mem, err := parseTopBytes(fields[1])
		if err != nil {
			return MemorySample{}, fmt.Errorf("parse top MEM %q: %w", fields[1], err)
		}
		cmprs, err := parseTopBytes(fields[2])
		if err != nil {
			return MemorySample{}, fmt.Errorf("parse top CMPRS %q: %w", fields[2], err)
		}
		return MemorySample{FootprintBytes: mem, CompressedBytes: cmprs}, nil
	}
	return MemorySample{}, fmt.Errorf("pid %d not found in top output", pid)
}

// parseTopBytes converts values like 5426K, 25G, 1024M+ (binary units) to bytes.
func parseTopBytes(s string) (int64, error) {
	m := topMemValue.FindStringSubmatch(s)
	if m == nil {
		return 0, fmt.Errorf("unrecognised size")
	}
	n, err := strconv.ParseFloat(m[1], 64)
	if err != nil {
		return 0, err
	}
	mult := float64(1)
	switch m[2] {
	case "K":
		mult = 1 << 10
	case "M":
		mult = 1 << 20
	case "G":
		mult = 1 << 30
	case "T":
		mult = 1 << 40
	}
	return int64(n * mult), nil
}

// ParseLstart parses ps's lstart format ("Tue Dec 15 10:59:37 2026") in local
// time. Runs of spaces (single-digit days are space padded) are normalised first.
func ParseLstart(s string) (time.Time, error) {
	norm := strings.Join(strings.Fields(s), " ")
	t, err := time.ParseInLocation("Mon Jan 2 15:04:05 2006", norm, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf("parse lstart %q: %w", s, err)
	}
	return t, nil
}

// logHeader matches the first line of a compact-style log entry, e.g.
// "2026-12-09 14:02:40.372 Sd fseventsd[312:0] FSEvents Global State" or
// "2026-12-15 10:39:03.123 E  fseventsd[312:b4f4] [com.apple.fsevents:daemon] ...".
// State events carry thread id 0; ordinary entries carry a hex thread id.
var logHeader = regexp.MustCompile(`^(\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d{3}) \S+\s+fseventsd\[(\d+):[0-9a-fA-F]+\] (.*)$`)

// ParseStateLog splits compact `log show` output into records and parses the three
// kinds stalewatch understands. Other entries, the column header line and malformed
// headers are skipped silently; recognised records whose body fails to parse are
// reported in Problems and skipped.
func ParseStateLog(output string) StateLog {
	var out StateLog
	type rawRecord struct {
		loggedAt  time.Time
		daemonPID int
		title     string
		body      []string
	}
	var records []*rawRecord
	var current *rawRecord
	for _, line := range strings.Split(output, "\n") {
		m := logHeader.FindStringSubmatch(line)
		if m != nil {
			ts, err := time.ParseInLocation("2006-01-02 15:04:05.000", m[1], time.Local)
			if err != nil {
				current = nil
				continue
			}
			pid, _ := strconv.Atoi(m[2])
			current = &rawRecord{loggedAt: ts, daemonPID: pid, title: strings.TrimSpace(m[3])}
			records = append(records, current)
			continue
		}
		if current != nil {
			current.body = append(current.body, line)
		}
	}

	for _, r := range records {
		switch r.title {
		case "FSEvents Global State":
			g, err := parseGlobalBody(strings.Join(r.body, "\n"))
			if err != nil {
				out.Problems = append(out.Problems, fmt.Sprintf("global state at %s: %v", r.loggedAt.Format(time.RFC3339), err))
				continue
			}
			g.LoggedAt = r.loggedAt
			g.DaemonPID = r.daemonPID
			out.Globals = append(out.Globals, g)
		case "FSEvents Client State":
			clients, numClients, err := parseClientBody(strings.Join(r.body, "\n"))
			if err != nil {
				out.Problems = append(out.Problems, fmt.Sprintf("client state at %s: %v", r.loggedAt.Format(time.RFC3339), err))
				continue
			}
			out.Dumps = append(out.Dumps, ClientDump{LoggedAt: r.loggedAt, DaemonPID: r.daemonPID, Clients: clients, NumClients: numClients})
		default:
			text := strings.TrimSpace(strings.Join(append([]string{r.title}, r.body...), "\n"))
			if strings.Contains(strings.ToLower(text), TableTooLargePhrase) {
				out.TooLarge = append(out.TooLarge, TableTooLarge{LoggedAt: r.loggedAt, DaemonPID: r.daemonPID, Message: text})
			}
		}
	}
	return out
}

func parseGlobalBody(body string) (GlobalState, error) {
	v, err := parsePlist(strings.TrimSpace(body))
	if err != nil {
		return GlobalState{}, err
	}
	d, ok := v.(map[string]any)
	if !ok {
		return GlobalState{}, fmt.Errorf("body is not a dictionary")
	}
	if _, ok := d["string_table_count"]; !ok {
		return GlobalState{}, fmt.Errorf("missing string_table_count")
	}
	return GlobalState{
		NumClients:       dictInt(d, "num_clients", 0),
		StringTableCount: dictInt(d, "string_table_count", 0),
		CurrEventID:      dictInt(d, "curr_event_id", 0),
	}, nil
}

// parseClientBody returns the clients and the num_clients of the embedded
// global_state dictionary (-1 when the record has none).
func parseClientBody(body string) ([]Client, int64, error) {
	v, err := parsePlist(strings.TrimSpace(body))
	if err != nil {
		return nil, -1, err
	}
	d, ok := v.(map[string]any)
	if !ok {
		return nil, -1, fmt.Errorf("body is not a dictionary")
	}
	list, ok := d["clients"].([]any)
	if !ok {
		return nil, -1, fmt.Errorf("missing clients array")
	}
	numClients := int64(-1)
	if g, ok := d["global_state"].(map[string]any); ok {
		numClients = dictInt(g, "num_clients", -1)
	}
	var clients []Client
	for i, item := range list {
		cd, ok := item.(map[string]any)
		if !ok {
			return nil, -1, fmt.Errorf("client %d is not a dictionary", i)
		}
		clients = append(clients, Client{
			PID:            int(dictInt(cd, "client_pid", 0)),
			Name:           dictString(cd, "client_name"),
			UID:            int(dictInt(cd, "client_uid", -1)),
			Flags:          dictInt(cd, "client_flags", 0),
			Paths:          dictStrings(cd, "path_table"),
			ExclusionCount: len(dictStrings(cd, "exclusion_paths")),
			NumEvents:      dictInt(cd, "num_events", 0),
			MaxEvents:      dictInt(cd, "max_events", 0),
			AllocatedBytes: dictInt(cd, "allocated_bytes", 0),
		})
	}
	return clients, numClients, nil
}

// dictInt reads an integer-valued key; a missing or non-numeric value yields def.
// Values above int64 range (start_id is often 2^64-1) are not read by stalewatch.
func dictInt(d map[string]any, key string, def int64) int64 {
	s, ok := d[key].(string)
	if !ok {
		return def
	}
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return def
	}
	return n
}

func dictString(d map[string]any, key string) string {
	s, _ := d[key].(string)
	return s
}

func dictStrings(d map[string]any, key string) []string {
	list, ok := d[key].([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range list {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
