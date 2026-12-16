// Command go-fsevents is the harness's Go FSEvents watcher: it uses
// github.com/fsnotify/fsevents, which calls CoreServices through cgo and (as of
// v0.2.0) delivers its stream on a private dispatch queue. It is the measurement
// behind classify's "Go binary that uses FSEvents" case, which stays `unknown`
// until a harness run records it. It is its own module so the stalewatch module
// does not depend on fsevents.
//
// Usage: go-fsevents <dir> <log>
// Writes READY once the stream is started, then one line per event path, and
// ERROR lines for failures (same log format as the other watchers).
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/fsnotify/fsevents"
)

func main() {
	dir, logPath := os.Args[1], os.Args[2]
	logFile, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// FSEvents reports resolved paths (/private/var/... for /var/...), so watch
	// the resolved directory.
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	// Same flags as the native C watcher (FileEvents | NoDefer), since-now.
	es := &fsevents.EventStream{
		Paths:   []string{dir},
		Latency: 50 * time.Millisecond,
		Flags:   fsevents.FileEvents | fsevents.NoDefer,
	}
	if err := es.Start(); err != nil {
		fmt.Fprintf(logFile, "ERROR %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintln(logFile, "READY")
	for msg := range es.Events {
		for _, ev := range msg {
			fmt.Fprintf(logFile, "%08x %s\n", uint32(ev.Flags), ev.Path)
		}
	}
}
