package format

import (
	"path/filepath"
	"testing"
	"time"
)

func TestHumanBytes(t *testing.T) {
	cases := []struct {
		n    int64
		want string
	}{
		{0, "0 B"},
		{1023, "1023 B"},
		{1024, "1.0 KiB"},
		{1536, "1.5 KiB"},
		{4613734, "4.4 MiB"},
		{25 << 30, "25.0 GiB"},
		{-2048, "-2.0 KiB"},
	}
	for _, c := range cases {
		if got := HumanBytes(c.n); got != c.want {
			t.Errorf("HumanBytes(%d) = %q, want %q", c.n, got, c.want)
		}
	}
}

func TestHumanDuration(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want string
	}{
		{45 * time.Second, "45s"},
		{12*time.Minute + 30*time.Second, "12m"},
		{3*time.Hour + 5*time.Minute, "3h05m"},
		{2*24*time.Hour + 4*time.Hour + 59*time.Minute, "2d04h"},
		{-90 * time.Second, "1m"},
	}
	for _, c := range cases {
		if got := HumanDuration(c.d); got != c.want {
			t.Errorf("HumanDuration(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

func TestShortPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cases := []struct {
		in, want string
	}{
		{filepath.Join(home, "Code", "myapp"), "~/Code/myapp"},
		{"/System/Volumes/Data" + filepath.Join(home, "Code"), "~/Code"},
		{"/System/Volumes/Data/Applications", "/Applications"},
		{"/usr/local/bin", "/usr/local/bin"},
	}
	for _, c := range cases {
		if got := ShortPath(c.in); got != c.want {
			t.Errorf("ShortPath(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestLocalTime(t *testing.T) {
	want := time.Date(2026, 12, 15, 18, 23, 49, 0, time.Local)
	if got := LocalTime(want.Unix()); got != "2026-12-15 18:23:49" {
		t.Fatalf("LocalTime = %q", got)
	}
}
