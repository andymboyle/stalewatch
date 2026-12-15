// Package claudesetup implements `stalewatch setup claude-code [--remove]`: it
// adds or removes stalewatch's entries in Claude Code's user settings file,
// ~/.claude/settings.json, and nothing else. CLAUDE.md is never touched.
//
// What it manages (schema per the Claude Code hooks and status line docs):
//
//	"hooks": {
//	  "SessionStart":     [ ..., {"hooks": [{"type": "command", "command": "<bin> hook", "timeout": 5}]} ],
//	  "UserPromptSubmit": [ ..., {"hooks": [{"type": "command", "command": "<bin> hook", "timeout": 5}]} ]
//	},
//	"statusLine": {"type": "command", "command": "<bin> statusline"}
//
// Rules:
//   - Any existing command whose program is named "stalewatch" (any path, quoted
//     or not) followed by "hook" / "statusline" counts as already set up, so a
//     hand-wired entry is recognised and never duplicated.
//   - Every other key, event, matcher group and handler is kept in its original
//     order with its original values (numbers and strings are copied as written;
//     only whitespace is re-indented to two spaces).
//   - An existing statusLine that is not stalewatch's is never replaced without
//     Force; the error explains how to chain both instead.
//   - Malformed JSON, or a "hooks" or event value of the wrong type, is an error
//     and nothing is written.
//
// Plan is pure (bytes in, bytes out) so tests cover every case without a real
// home directory; Apply adds the file I/O: dry-run diff, timestamped backup,
// atomic write.
package claudesetup

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Events are the hook events stalewatch registers for.
var Events = []string{"SessionStart", "UserPromptSubmit"}

// HookTimeoutSeconds is the timeout written on each hook handler.
const HookTimeoutSeconds = 5

// ErrStatusLineTaken is returned when another tool owns statusLine and Force is off.
var ErrStatusLineTaken = errors.New("statusLine is already set to another command")

// Options select what Plan does.
type Options struct {
	Binary       string // absolute path of the stalewatch binary to run
	Remove       bool   // remove stalewatch's entries instead of adding them
	Force        bool   // replace a different existing statusLine
	NoStatusLine bool   // add only the hooks
}

// Result is what Plan decided.
type Result struct {
	Changed bool
	Output  []byte   // the new file content (valid only when Changed)
	Notes   []string // one line per decision, for the user
}

// field is one key of a JSON object with its raw value, in file order.
type field struct {
	Key   string
	Value json.RawMessage
}

// parseObject decodes a JSON object keeping key order and raw values.
func parseObject(raw []byte) ([]field, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, fmt.Errorf("expected a JSON object")
	}
	var fields []field
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		fields = append(fields, field{Key: key, Value: v})
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, fmt.Errorf("unexpected data after the JSON object")
	}
	return fields, nil
}

// encodeObject writes fields back as compact JSON in the same order.
func encodeObject(fields []field) json.RawMessage {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, f := range fields {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(f.Key)
		b.Write(k)
		b.WriteByte(':')
		b.Write(f.Value)
	}
	b.WriteByte('}')
	return b.Bytes()
}

func lookup(fields []field, key string) (int, bool) {
	for i, f := range fields {
		if f.Key == key {
			return i, true
		}
	}
	return -1, false
}

// marshal encodes a value stalewatch creates, without HTML escaping.
func marshal(v any) json.RawMessage {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return bytes.TrimSpace(b.Bytes())
}

// IsStalewatchCommand reports whether cmd runs a program named stalewatch with
// sub ("hook" or "statusline") as its first argument.
// A program path in single or double quotes may contain spaces.
func IsStalewatchCommand(cmd, sub string) bool {
	cmd = strings.TrimSpace(cmd)
	var prog, rest string
	if cmd != "" && (cmd[0] == '"' || cmd[0] == '\'') {
		end := strings.IndexByte(cmd[1:], cmd[0])
		if end < 0 {
			return false
		}
		prog, rest = cmd[1:end+1], cmd[end+2:]
	} else {
		prog, rest, _ = strings.Cut(cmd, " ")
	}
	args := strings.Fields(rest)
	return filepath.Base(prog) == "stalewatch" && len(args) >= 1 && args[0] == sub
}

// handler is the part of a hook handler Plan inspects.
type handler struct {
	Type    string `json:"type"`
	Command string `json:"command"`
}

// newHook and newHookGroup are the entries Plan writes; structs (not maps) so
// the keys come out in the documented order: type, command, timeout.
type newHook struct {
	Type    string `json:"type"`
	Command string `json:"command"`
	Timeout int    `json:"timeout"`
}

type newHookGroup struct {
	Hooks []newHook `json:"hooks"`
}

// group is the part of a matcher group Plan inspects.
type group struct {
	Hooks []json.RawMessage `json:"hooks"`
}

func isOurHandler(raw json.RawMessage) bool {
	var h handler
	if json.Unmarshal(raw, &h) != nil {
		return false
	}
	return h.Type == "command" && IsStalewatchCommand(h.Command, "hook")
}

// eventHasOurs reports whether any group of an event array already runs the hook.
func eventHasOurs(groups []json.RawMessage) bool {
	for _, g := range groups {
		var gr group
		if json.Unmarshal(g, &gr) != nil {
			continue
		}
		for _, h := range gr.Hooks {
			if isOurHandler(h) {
				return true
			}
		}
	}
	return false
}

// Plan computes the new settings content. data is the current file ("" or
// whitespace when the file is missing or empty).
func Plan(data []byte, opts Options) (Result, error) {
	var res Result
	fields := []field{}
	if len(bytes.TrimSpace(data)) > 0 {
		var err error
		fields, err = parseObject(data)
		if err != nil {
			return res, fmt.Errorf("settings file is not valid JSON (%v); fix it first, nothing was changed", err)
		}
	}
	var changed bool
	var err error
	if opts.Remove {
		fields, changed, err = planRemove(fields, &res)
	} else {
		fields, changed, err = planAdd(fields, opts, &res)
	}
	if err != nil {
		return res, err
	}
	if !changed {
		return res, nil
	}
	var out bytes.Buffer
	if err := json.Indent(&out, encodeObject(fields), "", "  "); err != nil {
		return res, fmt.Errorf("format settings: %w", err)
	}
	out.WriteByte('\n')
	res.Changed, res.Output = true, out.Bytes()
	return res, nil
}

func planAdd(fields []field, opts Options, res *Result) ([]field, bool, error) {
	changed := false
	// Status line first, so a refusal leaves everything untouched.
	statusIdx, hasStatus := lookup(fields, "statusLine")
	addStatus := false
	if !opts.NoStatusLine {
		if hasStatus {
			var h handler
			_ = json.Unmarshal(fields[statusIdx].Value, &h)
			switch {
			case IsStalewatchCommand(h.Command, "statusline"):
				res.Notes = append(res.Notes, "statusLine: already set ("+h.Command+")")
			case !opts.Force:
				return fields, false, fmt.Errorf("%w (%q). Re-run with --force to replace it, with --no-statusline to add only the hooks, or chain both: %s",
					ErrStatusLineTaken, h.Command, chainHint(h.Command, opts.Binary))
			default:
				addStatus = true
				res.Notes = append(res.Notes, "statusLine: replacing "+fmt.Sprintf("%q", h.Command)+" (--force; the old value is in the backup)")
			}
		} else {
			addStatus = true
		}
	}

	hooksIdx, hasHooks := lookup(fields, "hooks")
	hooks := []field{}
	if hasHooks {
		var err error
		hooks, err = parseObject(fields[hooksIdx].Value)
		if err != nil {
			return fields, false, fmt.Errorf("\"hooks\" is not a JSON object (%v); nothing was changed", err)
		}
	}
	command := opts.Binary + " hook"
	newGroup := marshal(newHookGroup{Hooks: []newHook{{Type: "command", Command: command, Timeout: HookTimeoutSeconds}}})
	hooksChanged := false
	for _, event := range Events {
		idx, ok := lookup(hooks, event)
		var groups []json.RawMessage
		if ok {
			if err := json.Unmarshal(hooks[idx].Value, &groups); err != nil {
				return fields, false, fmt.Errorf("hooks.%s is not an array (%v); nothing was changed", event, err)
			}
		}
		if eventHasOurs(groups) {
			res.Notes = append(res.Notes, "hooks."+event+": already set")
			continue
		}
		groups = append(groups, newGroup)
		value := marshal(groups)
		if ok {
			hooks[idx].Value = value
		} else {
			hooks = append(hooks, field{Key: event, Value: value})
		}
		hooksChanged = true
		res.Notes = append(res.Notes, "hooks."+event+": adding "+fmt.Sprintf("%q", command)+" (timeout 5 s)")
	}
	if hooksChanged {
		if hasHooks {
			fields[hooksIdx].Value = encodeObject(hooks)
		} else {
			fields = append(fields, field{Key: "hooks", Value: encodeObject(hooks)})
		}
		changed = true
	}
	if addStatus {
		value := marshal(handler{Type: "command", Command: opts.Binary + " statusline"})
		if hasStatus {
			fields[statusIdx].Value = value
		} else {
			fields = append(fields, field{Key: "statusLine", Value: value})
			res.Notes = append(res.Notes, "statusLine: adding "+fmt.Sprintf("%q", opts.Binary+" statusline"))
		}
		changed = true
	}
	return fields, changed, nil
}

func planRemove(fields []field, res *Result) ([]field, bool, error) {
	changed := false
	if idx, ok := lookup(fields, "statusLine"); ok {
		var h handler
		_ = json.Unmarshal(fields[idx].Value, &h)
		if IsStalewatchCommand(h.Command, "statusline") {
			fields = append(fields[:idx], fields[idx+1:]...)
			changed = true
			res.Notes = append(res.Notes, "statusLine: removed "+fmt.Sprintf("%q", h.Command))
		} else {
			res.Notes = append(res.Notes, "statusLine: not stalewatch's, left alone")
		}
	}
	idx, ok := lookup(fields, "hooks")
	if !ok {
		res.Notes = append(res.Notes, "hooks: none present")
		return fields, changed, nil
	}
	hooks, err := parseObject(fields[idx].Value)
	if err != nil {
		return fields, false, fmt.Errorf("\"hooks\" is not a JSON object (%v); nothing was changed", err)
	}
	var keptEvents []field
	removed := 0
	for _, ev := range hooks {
		var groups []json.RawMessage
		if json.Unmarshal(ev.Value, &groups) != nil {
			keptEvents = append(keptEvents, ev) // not ours to judge; keep as is
			continue
		}
		var keptGroups []json.RawMessage
		evChanged := false
		for _, g := range groups {
			gfields, err := parseObject(g)
			hi, hasH := lookup(gfields, "hooks")
			if err != nil || !hasH {
				keptGroups = append(keptGroups, g)
				continue
			}
			var handlers []json.RawMessage
			if json.Unmarshal(gfields[hi].Value, &handlers) != nil {
				keptGroups = append(keptGroups, g)
				continue
			}
			var keptHandlers []json.RawMessage
			for _, h := range handlers {
				if isOurHandler(h) {
					removed++
					evChanged = true
					continue
				}
				keptHandlers = append(keptHandlers, h)
			}
			if len(keptHandlers) == len(handlers) {
				keptGroups = append(keptGroups, g)
				continue
			}
			if len(keptHandlers) == 0 {
				continue // the group only ran stalewatch
			}
			gfields[hi].Value = marshal(keptHandlers)
			keptGroups = append(keptGroups, encodeObject(gfields))
		}
		if !evChanged {
			keptEvents = append(keptEvents, ev)
			continue
		}
		res.Notes = append(res.Notes, "hooks."+ev.Key+": removed stalewatch hook")
		if len(keptGroups) > 0 {
			keptEvents = append(keptEvents, field{Key: ev.Key, Value: marshal(keptGroups)})
		}
	}
	if removed == 0 {
		res.Notes = append(res.Notes, "hooks: no stalewatch hook present")
		return fields, changed, nil
	}
	if len(keptEvents) == 0 {
		fields = append(fields[:idx], fields[idx+1:]...)
	} else {
		fields[idx].Value = encodeObject(keptEvents)
	}
	return fields, true, nil
}

// chainHint explains how to show both status lines: Claude Code prints every
// line a status line command writes, one row each.
func chainHint(existing, binary string) string {
	return fmt.Sprintf("put this in a script, e.g. ~/.claude/statusline-chain.sh, and set statusLine.command to it:\n"+
		"  #!/bin/sh\n  input=$(cat)\n  printf '%%s' \"$input\" | %s\n  printf '%%s' \"$input\" | %s statusline", existing, binary)
}

// Inspection is what doctor and uninstall need to know about the settings file.
type Inspection struct {
	FileExists bool
	Hooks      map[string]string // event -> stalewatch hook command, for Events present
	StatusLine string            // stalewatch status line command, "" when not ours or absent
	OtherLine  string            // a status line command that is not stalewatch's
}

// Inspect reads the settings file read-only. A missing file is not an error.
func Inspect(path string) (Inspection, error) {
	in := Inspection{Hooks: map[string]string{}}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return in, nil
	}
	if err != nil {
		return in, err
	}
	in.FileExists = true
	if len(bytes.TrimSpace(data)) == 0 {
		return in, nil
	}
	var doc struct {
		Hooks map[string][]struct {
			Hooks []handler `json:"hooks"`
		} `json:"hooks"`
		StatusLine *handler `json:"statusLine"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return in, fmt.Errorf("%s is not valid settings JSON: %w", path, err)
	}
	for _, event := range Events {
		for _, g := range doc.Hooks[event] {
			for _, h := range g.Hooks {
				if h.Type == "command" && IsStalewatchCommand(h.Command, "hook") {
					in.Hooks[event] = h.Command
				}
			}
		}
	}
	if doc.StatusLine != nil {
		if IsStalewatchCommand(doc.StatusLine.Command, "statusline") {
			in.StatusLine = doc.StatusLine.Command
		} else {
			in.OtherLine = doc.StatusLine.Command
		}
	}
	return in, nil
}

// Any reports whether any stalewatch entry is present.
func (in Inspection) Any() bool {
	return len(in.Hooks) > 0 || in.StatusLine != ""
}

// Apply runs Plan against the file at path. With dryRun it prints the diff and
// writes nothing. Otherwise, when something changes, it copies the current file
// to path.stalewatch-backup-<YYYYMMDD-HHMMSS> first, then writes the new content
// through a temp file and rename, keeping the file's permissions.
func Apply(path string, opts Options, dryRun bool, now time.Time, out io.Writer) error {
	data, err := os.ReadFile(path)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", path, err)
	}
	res, err := Plan(data, opts)
	if err != nil {
		return err
	}
	for _, n := range res.Notes {
		fmt.Fprintln(out, n)
	}
	if !res.Changed {
		fmt.Fprintf(out, "%s: nothing to change\n", path)
		return nil
	}
	if dryRun {
		fmt.Fprintf(out, "\n--- %s\n+++ %s (after)\n", path, path)
		fmt.Fprint(out, Diff(string(data), string(res.Output)))
		fmt.Fprintln(out, "\ndry run: nothing was written")
		return nil
	}
	mode := os.FileMode(0o644)
	if exists {
		info, err := os.Stat(path)
		if err != nil {
			return err
		}
		mode = info.Mode().Perm()
		backup := path + ".stalewatch-backup-" + now.Format("20060102-150405")
		if err := os.WriteFile(backup, data, mode); err != nil {
			return fmt.Errorf("write backup %s: %w", backup, err)
		}
		fmt.Fprintf(out, "backup: %s\n", backup)
	} else if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create %s: %w", filepath.Dir(path), err)
	}
	tmp := path + ".stalewatch-tmp"
	if err := os.WriteFile(tmp, res.Output, mode); err != nil {
		return fmt.Errorf("write %s: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("rename %s: %w", tmp, err)
	}
	fmt.Fprintf(out, "wrote %s\n", path)
	return nil
}

// Diff is a minimal line diff (longest common subsequence): unchanged lines
// start with two spaces, removed with "- ", added with "+ "; on a tie removals
// come first, so a changed block reads old-then-new. Settings files are
// small, so the quadratic table is fine.
func Diff(a, b string) string {
	x := strings.Split(strings.TrimRight(a, "\n"), "\n")
	y := strings.Split(strings.TrimRight(b, "\n"), "\n")
	if a == "" {
		x = nil
	}
	lcs := make([][]int, len(x)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(y)+1)
	}
	for i := len(x) - 1; i >= 0; i-- {
		for j := len(y) - 1; j >= 0; j-- {
			if x[i] == y[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	var b2 strings.Builder
	i, j := 0, 0
	for i < len(x) || j < len(y) {
		switch {
		case i < len(x) && j < len(y) && x[i] == y[j]:
			b2.WriteString("  " + x[i] + "\n")
			i++
			j++
		case i < len(x) && (j == len(y) || lcs[i+1][j] >= lcs[i][j+1]):
			b2.WriteString("- " + x[i] + "\n")
			i++
		default:
			b2.WriteString("+ " + y[j] + "\n")
			j++
		}
	}
	return b2.String()
}
