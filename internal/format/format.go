// Package format holds the few human-readable formatters shared by the daemon's
// notifications and the report commands. Pure functions, no I/O.
package format

import (
	"fmt"
	"os"
	"strings"
	"time"
)

// HumanBytes formats bytes with binary units, e.g. "1.5 GiB".
func HumanBytes(n int64) string {
	const unit = 1024
	if n < 0 {
		return "-" + HumanBytes(-n)
	}
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// HumanDuration formats a duration compactly: "45s", "12m", "3h05m", "2d04h".
func HumanDuration(d time.Duration) string {
	if d < 0 {
		d = -d
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		days := int(d.Hours()) / 24
		return fmt.Sprintf("%dd%02dh", days, int(d.Hours())%24)
	}
}

// ShortPath strips the APFS data-volume prefix fseventsd reports and replaces the
// home directory with "~" for display.
func ShortPath(p string) string {
	p = strings.TrimPrefix(p, "/System/Volumes/Data")
	if home, err := os.UserHomeDir(); err == nil && home != "" && strings.HasPrefix(p, home) {
		return "~" + strings.TrimPrefix(p, home)
	}
	return p
}

// LocalTime formats a unix timestamp for terminal output.
func LocalTime(unix int64) string {
	return time.Unix(unix, 0).Format("2006-01-02 15:04:05")
}
