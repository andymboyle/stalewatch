package config

import (
	"strings"
	"testing"
)

func TestValidateRecovery(t *testing.T) {
	if err := validate(Default()); err != nil {
		t.Fatalf("default config invalid: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*Config)
		want   string
	}{
		{"churn interval", func(c *Config) { c.Churn.IntervalSeconds = 10 }, "churn.interval_seconds"},
		{"churn roots empty", func(c *Config) { c.Churn.Roots = nil }, "churn.roots"},
		{"churn roots empty but disabled", func(c *Config) { c.Churn.Roots = nil; c.Churn.Enabled = false }, ""},
		{"queue", func(c *Config) { c.Churn.QueueSize = 10 }, "churn.queue_size"},
		{"force below trigger", func(c *Config) { c.AutoRestart.ForceMemoryBytes = 2 << 30 }, "force_memory_bytes"},
		{"force off", func(c *Config) { c.AutoRestart.ForceMemoryBytes = 0 }, ""},
		{"bad busy regex", func(c *Config) { c.AutoRestart.BusyPatterns = []BusyPattern{{Name: "x", Regex: "("}} }, "busy_patterns"},
		{"busy missing name", func(c *Config) { c.AutoRestart.BusyPatterns = []BusyPattern{{Regex: "x"}} }, "need name and regex"},
		{"service no restart", func(c *Config) { c.Services = []Service{{Name: "a"}} }, "restart command is required"},
		{"service duplicate", func(c *Config) { c.Services = []Service{{Name: "a", Restart: "x"}, {Name: "a", Restart: "y"}} }, "duplicate"},
		{"service bad match", func(c *Config) { c.Services = []Service{{Name: "a", Restart: "x", Match: "["}} }, "bad match regex"},
		{"service timeout", func(c *Config) { c.Services = []Service{{Name: "a", Restart: "x", TimeoutSeconds: 99999}} }, "timeout_seconds"},
		{"service ok", func(c *Config) {
			c.Services = []Service{{Name: "a", Restart: "x", Match: "node .*api", TimeoutSeconds: 30}}
		}, ""},
	}
	for _, c := range cases {
		cfg := Default()
		c.mutate(&cfg)
		err := validate(cfg)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: error %v, want containing %q", c.name, err, c.want)
		}
	}
}

func TestExpandHome(t *testing.T) {
	for in, want := range map[string]string{"~": "/home/u", "~/Library": "/home/u/Library", "/abs/x/": "/abs/x"} {
		if got := ExpandHome(in, "/home/u"); got != want {
			t.Errorf("ExpandHome(%q) = %q, want %q", in, got, want)
		}
	}
}
