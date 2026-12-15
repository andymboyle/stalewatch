// Package classify answers "if this process was watching files when fseventsd
// restarted, should we expect its watchers to have gone deaf?" for one process.
//
// Where it fits: `stalewatch stale` and `status` (via report.LiveTracked) and the
// Claude Code hook (via session) call Classify for live processes that started
// before the current fseventsd instance. The daemon does not store the result:
// classification is recomputed at read time from the live process, so a change to
// the Rules table below applies at once, including to processes already running.
//
// Two steps:
//
//  1. Detect the runtime family from cheap, unprivileged signals: the executable
//     path the process was started from (sysctl kern.procargs2, no exec), its
//     basename (node, bun, deno, python3.x), and for anything else the Mach-O
//     segments of that file (a Bun single-file executable such as Claude Code's
//     native build carries a __BUN segment; a Node single-executable application
//     a __NODE_SEA segment; a Go binary has Go build info). When the file cannot
//     be read (deleted or replaced by an update), a process named like Claude
//     Code is assumed to be a Bun build, because every native Claude Code build
//     is one.
//  2. Look the family up in Rules, the ONE table mapping family to expected
//     behaviour. Every row cites the compatibility-harness evidence
//     (compat/run.py, docs/COMPATIBILITY.md) it rests on; regenerate the rows
//     when new results arrive.
//
// Why the runtime decides (shown on macOS 14.6, see docs/COMPATIBILITY.md): an
// FSEvents stream scheduled on a secondary thread's CFRunLoop, the shape libuv
// uses, goes permanently deaf across a restart; streams on a dispatch queue or the
// main run loop survive; kqueue and polling watchers never depend on fseventsd.
package classify

import (
	"bytes"
	"debug/buildinfo"
	"debug/macho"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// Expectation is what a pre-restart process's file watchers are expected to do.
type Expectation string

const (
	Deaf     Expectation = "deaf"     // observed to go deaf in this runtime
	Survives Expectation = "survives" // observed to keep working in this runtime
	Unknown  Expectation = "unknown"  // not measured, or the runtime is not recognised
)

// Family is a runtime/library family.
type Family string

const (
	FamilyNode   Family = "node"
	FamilyBun    Family = "bun"
	FamilyDeno   Family = "deno"
	FamilyPython Family = "python"
	FamilyGo     Family = "go"
	FamilyOther  Family = "other"
)

// Rule maps a family to its expected behaviour and the evidence for it.
type Rule struct {
	Family   Family
	Expect   Expectation
	Evidence string
}

// Rules is the declarative family -> expectation table. Evidence cites the
// macOS versions and harness runs observed (compat/results). Families without a
// row are Unknown.
var Rules = []Rule{
	{FamilyNode, Deaf, "macOS 14.6 (23G80), 3 harness runs: node fs.watch (recursive and directory), chokidar 6 and 3, @parcel/watcher, vite 8 and tsc 5 all stopped hearing changes; only fs.watchFile polling kept working"},
	{FamilyBun, Deaf, "macOS 14.6 (23G80), 3 harness runs: bun fs.watch (recursive and directory) stopped hearing changes"},
	{FamilyPython, Deaf, "macOS 14.6 (23G80), 2 harness runs: watchdog's FSEvents observer stopped hearing changes"},
	{FamilyGo, Survives, "macOS 14.6 (23G80), 3 harness runs: fsnotify (kqueue) and TypeScript 7 tsc --watch kept working; FSEvents on a dispatch queue (stalewatch's own probe) kept working"},
	{FamilyDeno, Unknown, "not measured yet (deno was not installed on the measuring Mac)"},
	{FamilyOther, Unknown, "native or unrecognised runtime: on macOS 14.6 FSEvents streams on a dispatch queue or the main run loop survived and one on a secondary-thread run loop went deaf, and which one an app uses is not visible from outside"},
}

// sessionNames are the names Claude Code runs under (see session.SessionNames).
var sessionNames = []string{"claude", "claude.exe"}

// Binary is what was learned from a process's executable file.
type Binary struct {
	Path     string // executable path the process was started from ("" if unknown)
	Readable bool   // the file could be parsed as Mach-O
	Bun      bool   // has a __BUN segment (Bun single-file executable)
	NodeSEA  bool   // has a __NODE_SEA segment (Node single-executable application)
	Go       bool   // carries Go build info
}

// Verdict is the classification of one process.
type Verdict struct {
	Family      Family      `json:"runtime"`
	Expectation Expectation `json:"expectation"`
	// Signal says how the family was detected; Evidence is the Rules row's text.
	Signal   string `json:"signal"`
	Evidence string `json:"evidence"`
}

// Basis renders signal and evidence as one line for humans.
func (v Verdict) Basis() string {
	return fmt.Sprintf("%s; %s", v.Signal, v.Evidence)
}

// Classify inspects a live process and classifies it. name is the process name
// the caller already has (ps comm or kernel p_comm). It never fails: a process
// whose executable cannot be found is classified from its name alone.
func Classify(pid int, name string) Verdict {
	path, err := ExecPath(pid)
	if err != nil {
		return FromBinary(name, Binary{})
	}
	return FromBinary(name, Inspect(path))
}

// ExecPath returns the executable path pid was started from, read with
// sysctl(kern.procargs2): no exec, works for the user's own processes.
func ExecPath(pid int) (string, error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return "", fmt.Errorf("sysctl kern.procargs2 for pid %d: %w", pid, err)
	}
	return ParseProcargs(raw)
}

// ParseProcargs extracts the executable path from a kern.procargs2 buffer:
// a 4-byte argc followed by the NUL-terminated exec path.
func ParseProcargs(raw []byte) (string, error) {
	if len(raw) < 5 {
		return "", fmt.Errorf("procargs2 buffer too short (%d bytes)", len(raw))
	}
	rest := raw[4:] // skip argc
	end := bytes.IndexByte(rest, 0)
	if end <= 0 {
		return "", fmt.Errorf("procargs2 buffer has no exec path")
	}
	return string(rest[:end]), nil
}

// Inspect reads the Mach-O load commands of path (not the whole file) to find
// the runtime markers. Symlinks are followed (Homebrew's bin/node is one).
// Runtimes recognised by basename are not opened at all.
func Inspect(path string) Binary {
	b := Binary{Path: path}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		b.Path = real
	}
	if familyFromBase(filepath.Base(b.Path)) != "" {
		b.Readable = true
		return b
	}
	f, closeFile, err := openMachO(b.Path)
	if err != nil {
		return b
	}
	defer closeFile()
	b.Readable = true
	for _, l := range f.Loads {
		seg, ok := l.(*macho.Segment)
		if !ok {
			continue
		}
		switch {
		case strings.HasPrefix(seg.Name, "__BUN"):
			b.Bun = true
		case seg.Name == "__NODE_SEA":
			b.NodeSEA = true
		}
	}
	if !b.Bun && !b.NodeSEA {
		if _, err := buildinfo.ReadFile(b.Path); err == nil {
			b.Go = true
		}
	}
	return b
}

// openMachO opens a thin Mach-O file, or the slice for this machine's CPU of a
// universal ("fat") one, as Apple's own binaries and many apps are.
func openMachO(path string) (*macho.File, func() error, error) {
	if f, err := macho.Open(path); err == nil {
		return f, f.Close, nil
	}
	fat, err := macho.OpenFat(path)
	if err != nil {
		return nil, nil, fmt.Errorf("open %s as Mach-O: %w", path, err)
	}
	want := macho.CpuArm64
	if runtime.GOARCH == "amd64" {
		want = macho.CpuAmd64
	}
	for _, a := range fat.Arches {
		if a.Cpu == want {
			return a.File, fat.Close, nil
		}
	}
	fat.Close()
	return nil, nil, fmt.Errorf("%s has no %s slice", path, runtime.GOARCH)
}

// familyFromBase recognises interpreters by executable basename; "" if not one.
func familyFromBase(base string) Family {
	lb := strings.ToLower(base)
	switch {
	case lb == "node" || lb == "nodejs":
		return FamilyNode
	case lb == "bun":
		return FamilyBun
	case lb == "deno":
		return FamilyDeno
	case lb == "python" || strings.HasPrefix(lb, "python3") || strings.HasPrefix(lb, "python2"):
		return FamilyPython
	}
	return ""
}

// FromBinary is the pure classification step: family from the signals, then the
// Rules row. Tests call it directly.
func FromBinary(name string, b Binary) Verdict {
	family, signal := detectFamily(name, b)
	return lookup(family, signal)
}

// detectFamily applies the signals in order of reliability.
func detectFamily(name string, b Binary) (Family, string) {
	if b.Path != "" {
		base := filepath.Base(b.Path)
		if f := familyFromBase(base); f != "" {
			return f, fmt.Sprintf("executable %s", base)
		}
		switch {
		case b.Bun:
			return FamilyBun, fmt.Sprintf("Bun single-file executable (%s has a __BUN segment)", base)
		case b.NodeSEA:
			return FamilyNode, fmt.Sprintf("Node single-executable application (%s has a __NODE_SEA segment)", base)
		case b.Go:
			return FamilyGo, fmt.Sprintf("Go binary (%s carries Go build info)", base)
		}
	}
	if f := familyFromBase(name); f != "" {
		return f, fmt.Sprintf("process name %s", name)
	}
	if !b.Readable && isSessionName(name) {
		return FamilyBun, fmt.Sprintf("process name %s with its executable unreadable: Claude Code's native builds are Bun single-file executables", name)
	}
	if b.Path != "" && b.Readable {
		return FamilyOther, fmt.Sprintf("executable %s is not a recognised runtime", filepath.Base(b.Path))
	}
	return FamilyOther, fmt.Sprintf("process name %s, executable not readable", name)
}

func isSessionName(name string) bool {
	ln := strings.ToLower(name)
	for _, s := range sessionNames {
		if ln == s {
			return true
		}
	}
	return false
}

// lookup returns the Rules row for family, Unknown when there is none.
func lookup(family Family, signal string) Verdict {
	for _, r := range Rules {
		if r.Family == family {
			return Verdict{Family: family, Expectation: r.Expect, Signal: signal, Evidence: r.Evidence}
		}
	}
	return Verdict{Family: family, Expectation: Unknown, Signal: signal, Evidence: "no rule for this runtime"}
}
