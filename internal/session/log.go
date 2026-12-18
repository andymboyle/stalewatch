// log.go is the tiny structured log the hook and status line commands write.
// Those commands must never print errors (stdout is read by Claude Code and
// stderr is not shown to anyone), so a JSON line in ~/Library/Logs/stalewatch is
// the only trace of what they did.
package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// maxLogBytes is when AppendLog rotates the file to <path>.1 (one generation).
const maxLogBytes = 1 << 20

// AppendLog writes one JSON object per line to path, adding "time". Failures are
// ignored on purpose: logging must never be the reason a hook misbehaves.
func AppendLog(path string, fields map[string]any) {
	fields["time"] = time.Now().Format(time.RFC3339Nano)
	line, err := json.Marshal(fields)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(path), 0o755)
	if info, err := os.Stat(path); err == nil && info.Size() > maxLogBytes {
		_ = os.Rename(path, path+".1")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = f.Write(append(line, '\n'))
}
