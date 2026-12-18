// state.go is the hook's per-session memory of what it already said, so each
// note reaches Claude once per occurrence instead of on every prompt. One small
// JSON file per session lives in ~/Library/Application Support/stalewatch/hook-state/.
// This is the only thing the hook writes besides its log; the database stays
// read-only for everything but the daemon.
package hook

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// stateMaxAge is how old a state file may get before PruneStates removes it.
const stateMaxAge = 14 * 24 * time.Hour

// sessionIDPattern guards the file name: Claude Code session ids are UUIDs, and
// anything else (slashes, dots) must never become part of a path.
var sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// State maps a note key to the unix time it was said.
type State struct {
	SessionID string           `json:"session_id"`
	Said      map[string]int64 `json:"said"`
}

// statePath returns the state file for sessionID, or an error for an unsafe id.
func statePath(dir, sessionID string) (string, error) {
	if !sessionIDPattern.MatchString(sessionID) {
		return "", fmt.Errorf("unusable session_id %q", sessionID)
	}
	return filepath.Join(dir, sessionID+".json"), nil
}

// LoadState reads the session's state. A missing or unreadable-as-JSON file is
// an empty state: worst case a note is repeated once, never lost.
func LoadState(dir, sessionID string) (State, error) {
	empty := State{SessionID: sessionID, Said: map[string]int64{}}
	path, err := statePath(dir, sessionID)
	if err != nil {
		return empty, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return empty, nil
	}
	if err != nil {
		return empty, fmt.Errorf("read hook state %s: %w", path, err)
	}
	var s State
	if json.Unmarshal(data, &s) != nil || s.Said == nil {
		return empty, nil
	}
	s.SessionID = sessionID
	return s, nil
}

// SaveState writes the state atomically (temp file + rename) so a hook killed by
// its deadline never leaves a half-written file.
func SaveState(dir string, s State) error {
	path, err := statePath(dir, s.SessionID)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create hook state dir: %w", err)
	}
	data, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encode hook state: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-"+s.SessionID+"-*")
	if err != nil {
		return fmt.Errorf("create hook state temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write hook state: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("close hook state: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("rename hook state: %w", err)
	}
	return nil
}

// Filter applies the once-only rule: it returns the notes not yet said and the
// updated state. A daemon-down note that no longer applies is forgotten, so the
// next outage is reported again. changed is true when the state must be saved.
func Filter(notes []Note, s State, now time.Time) (fresh []Note, next State, changed bool) {
	next = State{SessionID: s.SessionID, Said: map[string]int64{}}
	for k, v := range s.Said {
		next.Said[k] = v
	}
	downNow := false
	for _, n := range notes {
		if n.Key == KeyDaemonDown {
			downNow = true
		}
		if _, said := next.Said[n.Key]; said {
			continue
		}
		fresh = append(fresh, n)
		next.Said[n.Key] = now.Unix()
		changed = true
	}
	if _, was := next.Said[KeyDaemonDown]; was && !downNow {
		delete(next.Said, KeyDaemonDown)
		changed = true
	}
	return fresh, next, changed
}

// PruneStates removes state files (and stray temp files) older than
// stateMaxAge. Errors are ignored: pruning is housekeeping.
func PruneStates(dir string, now time.Time) int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !(strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".tmp-")) {
			continue
		}
		info, err := e.Info()
		if err != nil || now.Sub(info.ModTime()) < stateMaxAge {
			continue
		}
		if os.Remove(filepath.Join(dir, name)) == nil {
			removed++
		}
	}
	return removed
}
