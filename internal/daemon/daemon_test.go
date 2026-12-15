package daemon

import (
	"io"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/store"
)

func TestRaiseAlertNotifiesOncePerInstance(t *testing.T) {
	st, err := store.OpenWriter(filepath.Join(t.TempDir(), "stalewatch.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	logger := slog.New(slog.NewJSONHandler(io.Discard, nil))
	var sent []string
	notify := func(title, body string) error { sent = append(sent, title); return nil }
	now := time.Unix(1000, 0)
	raiseAlert(st, logger, notify, 1, AlertMemory, now, "a", "b")
	raiseAlert(st, logger, notify, 1, AlertMemory, now, "a", "b")
	raiseAlert(st, logger, notify, 1, AlertRestart, now, "r", "b")
	raiseAlert(st, logger, notify, 2, AlertMemory, now, "a2", "b")
	if len(sent) != 3 || sent[0] != "a" || sent[1] != "r" || sent[2] != "a2" {
		t.Errorf("sent = %v", sent)
	}
}
