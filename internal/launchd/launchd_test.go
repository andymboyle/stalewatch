package launchd

import (
	"strings"
	"testing"

	"github.com/andymboyle/fsw/internal/config"
)

func TestRenderPlist(t *testing.T) {
	data, err := RenderPlist("/Users/user/.local/bin/fsw", config.Paths{LogDir: "/Users/user/Library/Logs/fsw"})
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	for _, want := range []string{"<string>dev.fsw.daemon</string>", "<string>/Users/user/.local/bin/fsw</string>", "<string>daemon</string>",
		"<key>KeepAlive</key>", "<string>Background</string>", "/Users/user/Library/Logs/fsw/launchd.err.log"} {
		if !strings.Contains(s, want) {
			t.Errorf("plist missing %q", want)
		}
	}
}
