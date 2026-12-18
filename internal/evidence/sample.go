// sample.go runs /usr/bin/sample on one process and finds its FSEvents
// run-loop threads in the call graph. It is the expensive half of watcher
// detection: about 0.1 s of CPU and 1.2 s of wall time per process (most of it
// symbolication), and the process is briefly suspended while its stacks are
// read. Only the daemon calls RunSample, at most once per process plus rare
// re-checks (internal/daemon/evidence.go); the hook, status line and every
// reader only read the stored result.
//
// `sample <pid> 1 -mayDie -file <out>` needs no root and shows no dialog for the
// user's own processes (macOS 14.6).
package evidence

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// SampleRun is the outcome of one RunSample call.
type SampleRun struct {
	Output string        // the sample report ("" on error)
	Wall   time.Duration // wall time of the sample process
	CPU    time.Duration // user+system CPU of the sample process
	Err    error
}

// sampleTimeout bounds one sample run; a normal run takes about 5 s.
const sampleTimeout = 60 * time.Second

// RunSample samples pid for one second at the lowest CPU priority (nice 20)
// and returns the report text. The report goes to a temporary file, which is
// removed before returning.
func RunSample(pid int) SampleRun {
	f, err := os.CreateTemp("", "stalewatch-sample-*.txt")
	if err != nil {
		return SampleRun{Err: fmt.Errorf("create sample output file: %w", err)}
	}
	path := f.Name()
	_ = f.Close()
	defer func() { _ = os.Remove(path) }()

	ctx, cancel := context.WithTimeout(context.Background(), sampleTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/nice", "-n", "20", "/usr/bin/sample", strconv.Itoa(pid), "1", "-mayDie", "-file", path)
	begin := time.Now()
	out, runErr := cmd.CombinedOutput()
	run := SampleRun{Wall: time.Since(begin)}
	if cmd.ProcessState != nil {
		if ru, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage); ok {
			run.CPU = time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
		}
	}
	if runErr != nil {
		run.Err = fmt.Errorf("sample pid %d: %w: %s", pid, runErr, strings.TrimSpace(lastLine(string(out))))
		return run
	}
	data, err := os.ReadFile(path)
	if err != nil {
		run.Err = fmt.Errorf("read sample output for pid %d: %w", pid, err)
		return run
	}
	run.Output = string(data)
	return run
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// SampledThread is one thread of a sample report's call graph.
type SampledThread struct {
	ID   uint64
	Name string // pthread name, "" when unnamed
	Main bool   // the main thread (runs com.apple.main-thread)
	// RunLoop: a CFRunLoopRun* frame is on this thread's stack.
	RunLoop bool
	// Frames holds the symbol part of every frame line, for marker matching.
	Frames []string
}

// threadHeader matches a call-graph thread line, e.g.
// "    841 Thread_181822459", "    841 Thread_181822321: V8Worker" or
// "    841 Thread_181822240   DispatchQueue_1: com.apple.main-thread  (serial)".
var threadHeader = regexp.MustCompile(`^ {4}\d+ Thread_(\d+)(.*)$`)

// ParseSample returns the threads of the report's "Call graph:" section, in
// report order. Unrecognised lines are ignored, so a report from another macOS
// version degrades to fewer threads rather than an error.
func ParseSample(report string) []SampledThread {
	var out []SampledThread
	inGraph := false
	var cur *SampledThread
	for _, line := range strings.Split(report, "\n") {
		if !inGraph {
			if strings.TrimSpace(line) == "Call graph:" {
				inGraph = true
			}
			continue
		}
		if strings.TrimSpace(line) == "" {
			break // the call graph ends at the first blank line
		}
		if m := threadHeader.FindStringSubmatch(line); m != nil {
			id, _ := strconv.ParseUint(m[1], 10, 64)
			rest := m[2]
			t := SampledThread{ID: id, Main: strings.Contains(rest, "com.apple.main-thread")}
			if strings.HasPrefix(rest, ":") {
				name := strings.TrimSpace(rest[1:])
				if i := strings.Index(name, "  "); i >= 0 {
					name = name[:i]
				}
				t.Name = name
			}
			out = append(out, t)
			cur = &out[len(out)-1]
			continue
		}
		if cur == nil {
			continue
		}
		frame := strings.TrimLeft(line, " +!:|")
		// Strip the sample count: "841 uv__cf_loop_runner  (in libuv.1.dylib) + 88  [0x...]".
		if i := strings.IndexByte(frame, ' '); i > 0 {
			if _, err := strconv.Atoi(frame[:i]); err == nil {
				frame = frame[i+1:]
			}
		}
		cur.Frames = append(cur.Frames, frame)
		if strings.Contains(frame, "CFRunLoopRun") {
			cur.RunLoop = true
		}
	}
	return out
}

// FromSample decides from a parsed sample whether the process has an FSEvents
// run-loop thread. A watcher thread is any thread other than the main thread
// with a CFRunLoopRun frame on its stack: that is the shape measured to go deaf
// (an FSEvents stream scheduled on a secondary thread's run loop; streams on the
// main run loop or a dispatch queue survived). It is deliberately broader than
// the known markers, so a watcher library stalewatch has not seen is still
// counted; a secondary run loop used for something else is counted too, which
// errs towards "expected deaf". Kind names the known marker when there is one:
//
//   - uv__cf_loop_runner frame: libuv's FSEvents thread (node fs.watch, chokidar
//     on node, vite, tsc --watch)
//   - thread named CFThreadLoop: Bun's FSEvents thread
//   - a frame mentioning watchdog: Python watchdog's FSEvents observer (not
//     measured with sample yet)
func FromSample(threads []SampledThread) Detection {
	d := Detection{Method: MethodSample}
	var kinds []string
	for _, t := range threads {
		d.MaxTID = max(d.MaxTID, t.ID)
		if t.Main || !t.RunLoop {
			continue
		}
		d.HasWatcher = true
		d.TIDs = append(d.TIDs, t.ID)
		kinds = appendUnique(kinds, threadKind(t))
	}
	d.Kind = strings.Join(kinds, ", ")
	return d
}

// threadKind names a watcher thread by its known marker.
func threadKind(t SampledThread) string {
	if t.Name == BunWatcherThreadName {
		return "Bun CFThreadLoop thread"
	}
	for _, f := range t.Frames {
		switch {
		case strings.Contains(f, "uv__cf_loop_runner"):
			return "libuv FSEvents thread (uv__cf_loop_runner)"
		case strings.Contains(strings.ToLower(f), "watchdog"):
			return "Python watchdog FSEvents thread"
		}
	}
	if t.Name != "" {
		return fmt.Sprintf("secondary run-loop thread %q", t.Name)
	}
	return "secondary run-loop thread"
}

func appendUnique(list []string, s string) []string {
	for _, v := range list {
		if v == s {
			return list
		}
	}
	return append(list, s)
}
