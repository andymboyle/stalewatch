// Command go-fsnotify is the harness's Go fsnotify watcher (kqueue on macOS, so
// it never talks to fseventsd: a control). It is its own module so the
// stalewatch module does not depend on fsnotify.
//
// Usage: go-fsnotify <dir> <log>
package main

import (
	"fmt"
	"os"

	"github.com/fsnotify/fsnotify"
)

func main() {
	dir, logPath := os.Args[1], os.Args[2]
	logFile, err := os.OpenFile(logPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		fmt.Fprintf(logFile, "ERROR %v\n", err)
		os.Exit(1)
	}
	if err := w.Add(dir); err != nil {
		fmt.Fprintf(logFile, "ERROR %v\n", err)
		os.Exit(1)
	}
	fmt.Fprintln(logFile, "READY")
	for {
		select {
		case ev := <-w.Events:
			fmt.Fprintf(logFile, "%s %s\n", ev.Op, ev.Name)
		case err := <-w.Errors:
			fmt.Fprintf(logFile, "ERROR %v\n", err)
		}
	}
}
