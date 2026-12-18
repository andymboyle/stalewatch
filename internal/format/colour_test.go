package format

import "testing"

// env builds a lookup function over a fixed map, standing in for os.LookupEnv.
func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestColorEnabled(t *testing.T) {
	cases := []struct {
		name string
		tty  bool
		env  map[string]string
		want bool
	}{
		{"pipe, nothing set", false, nil, false},
		{"terminal, nothing set", true, nil, true},
		{"terminal, NO_COLOR empty", true, map[string]string{"NO_COLOR": ""}, false},
		{"terminal, NO_COLOR=1", true, map[string]string{"NO_COLOR": "1"}, false},
		{"terminal, TERM=dumb", true, map[string]string{"TERM": "dumb"}, false},
		{"pipe, CLICOLOR_FORCE=1", false, map[string]string{"CLICOLOR_FORCE": "1"}, true},
		{"pipe, CLICOLOR_FORCE=0", false, map[string]string{"CLICOLOR_FORCE": "0"}, false},
		{"pipe, CLICOLOR_FORCE empty", false, map[string]string{"CLICOLOR_FORCE": ""}, false},
		{"force beats TERM=dumb", false, map[string]string{"CLICOLOR_FORCE": "1", "TERM": "dumb"}, true},
		{"NO_COLOR beats force", true, map[string]string{"CLICOLOR_FORCE": "1", "NO_COLOR": "1"}, false},
	}
	for _, c := range cases {
		if got := ColorEnabled(c.tty, env(c.env)); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestColorHelpers(t *testing.T) {
	if got := Red(true, "x"); got != "\x1b[31mx\x1b[0m" {
		t.Errorf("Red: %q", got)
	}
	if got := Green(true, "x"); got != "\x1b[32mx\x1b[0m" {
		t.Errorf("Green: %q", got)
	}
	if got := Yellow(true, "x"); got != "\x1b[33mx\x1b[0m" {
		t.Errorf("Yellow: %q", got)
	}
	if got := Dim(true, "x"); got != "\x1b[2mx\x1b[0m" {
		t.Errorf("Dim: %q", got)
	}
	if got := Red(false, "x"); got != "x" {
		t.Errorf("disabled: %q", got)
	}
	if got := StripANSI(Dim(true, "a") + " " + Red(true, "b")); got != "a b" {
		t.Errorf("StripANSI: %q", got)
	}
}
