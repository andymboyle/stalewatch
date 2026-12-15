package launchd

import (
	"strings"
	"testing"

	"github.com/andymboyle/stalewatch/internal/config"
)

func TestRenderPlist(t *testing.T) {
	data, err := RenderPlist("/Users/user/.local/bin/stalewatch", config.Paths{LogDir: "/Users/user/Library/Logs/stalewatch"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	for _, want := range []string{"<string>dev.stalewatch.daemon</string>", "<string>/Users/user/.local/bin/stalewatch</string>", "<string>daemon</string>",
		"<key>KeepAlive</key>", "<string>Standard</string>", "/Users/user/Library/Logs/stalewatch/launchd.err.log"} {
		if !strings.Contains(s, want) {
			t.Errorf("plist missing %q", want)
		}
	}
}
