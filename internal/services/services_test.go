package services

import (
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/andymboyle/stalewatch/internal/config"
	"github.com/andymboyle/stalewatch/internal/store"
)

func TestSelect(t *testing.T) {
	const restartAt = int64(1000)
	running := []Proc{
		{PID: 10, StartedAt: 900, Cmdline: "node /work/api/server.js"},
		{PID: 11, StartedAt: 1100, Cmdline: "node /work/web/dev.js"},
		{PID: 12, StartedAt: 950, Cmdline: "node /work/api/worker.js"},
	}
	list := []config.Service{
		{Name: "always", Restart: "true"},
		{Name: "api", Restart: "true", Match: `/work/api/`},
		{Name: "web", Restart: "true", Match: `/work/web/`},
		{Name: "gone", Restart: "true", Match: `nothing-matches`},
		{Name: "bad", Restart: "true", Match: `(`},
	}
	plans := Select(list, running, restartAt)
	want := []struct {
		run    bool
		pids   []int
		reason string
	}{
		{true, nil, ""},
		{true, []int{10, 12}, ""},
		{false, nil, "1 matching processes all started after the restart (already have fresh streams)"},
		{false, nil, "no running process matches"},
		{false, nil, "bad match regex"},
	}
	for i, w := range want {
		p := plans[i]
		if p.Run != w.run || !reflect.DeepEqual(p.MatchedPIDs, w.pids) || !strings.HasPrefix(p.SkipReason, w.reason) {
			t.Errorf("%s: got %+v, want run %v pids %v reason %q", p.Service.Name, p, w.run, w.pids, w.reason)
		}
	}
}

// fakeRunner records commands and answers from a script keyed by command text.
type fakeRunner struct {
	calls   []Command
	results map[string]Result
}

func (f *fakeRunner) run(c Command) Result {
	f.calls = append(f.calls, c)
	return f.results[c.Script]
}

func TestBounceOutcomes(t *testing.T) {
	f := &fakeRunner{results: map[string]Result{
		"restart-ok":      {ExitCode: 0, Output: []byte("restarted"), Duration: 120 * time.Millisecond},
		"verify-ok":       {ExitCode: 0, Duration: 5 * time.Millisecond},
		"restart-fail":    {ExitCode: 2, Output: []byte("no such unit"), Duration: 10 * time.Millisecond},
		"verify-bad":      {ExitCode: 1, Output: []byte("health check 503"), Duration: 7 * time.Millisecond},
		"restart-timeout": {ExitCode: -1, Err: errors.New("timed out after 1s"), Duration: time.Second},
	}}
	plans := []Plan{
		{Service: config.Service{Name: "a", Restart: "restart-ok", Verify: "verify-ok", Dir: "~/proj"}, Run: true},
		{Service: config.Service{Name: "b", Restart: "restart-fail", Verify: "verify-ok"}, Run: true},
		{Service: config.Service{Name: "c", Restart: "restart-ok", Verify: "verify-bad", TimeoutSeconds: 5}, Run: true},
		{Service: config.Service{Name: "d", Restart: "restart-timeout"}, Run: true},
		{Service: config.Service{Name: "e", Restart: "never"}, SkipReason: "no running process matches"},
	}
	env := Env{Home: "/home/u", User: "u", TmpDir: "/tmp/u", EUID: 501}
	now := time.UnixMilli(1_700_000_000_123)
	out, err := Bounce(plans, f.run, env, "manual", now)
	if err != nil {
		t.Fatal(err)
	}
	want := []store.ServiceOutcome{
		{RunAtMs: now.UnixMilli(), Name: "a", Trigger: "manual", Status: StatusOK, ExitCode: 0, DurationMs: 125, OutputTail: "restarted", VerifyStatus: VerifyOK},
		{RunAtMs: now.UnixMilli(), Name: "b", Trigger: "manual", Status: StatusFailed, ExitCode: 2, DurationMs: 10, OutputTail: "no such unit", VerifyStatus: VerifyNotRun},
		{RunAtMs: now.UnixMilli(), Name: "c", Trigger: "manual", Status: StatusVerifyFailed, ExitCode: 0, DurationMs: 127, OutputTail: "restarted\n[verify]\nhealth check 503", VerifyStatus: VerifyFailed, VerifyExit: 1},
		{RunAtMs: now.UnixMilli(), Name: "d", Trigger: "manual", Status: StatusFailed, ExitCode: -1, DurationMs: 1000, OutputTail: "timed out after 1s"},
		{RunAtMs: now.UnixMilli(), Name: "e", Trigger: "manual", Status: StatusSkipped, SkipReason: "no running process matches"},
	}
	if !reflect.DeepEqual(out, want) {
		t.Fatalf("outcomes:\n got %+v\nwant %+v", out, want)
	}

	// Commands: sequential, verify only after a successful restart, skipped never run.
	var scripts []string
	for _, c := range f.calls {
		scripts = append(scripts, c.Script)
	}
	if got := strings.Join(scripts, ","); got != "restart-ok,verify-ok,restart-fail,restart-ok,verify-bad,restart-timeout" {
		t.Errorf("calls = %s", got)
	}
	first := f.calls[0]
	if first.Dir != "/home/u/proj" || first.Timeout != DefaultTimeout {
		t.Errorf("first call dir %q timeout %s", first.Dir, first.Timeout)
	}
	if f.calls[2].Dir != "/home/u" || f.calls[3].Timeout != 5*time.Second {
		t.Errorf("default dir or custom timeout wrong: %+v %+v", f.calls[2], f.calls[3])
	}
	wantEnv := []string{"HOME=/home/u", "USER=u", "LOGNAME=u", "SHELL=/bin/sh", "PATH=" + DefaultPath, "TMPDIR=/tmp/u", "LANG=en_US.UTF-8", "STALEWATCH_SERVICE=a", "STALEWATCH_BOUNCE=1"}
	if !reflect.DeepEqual(first.Env, wantEnv) {
		t.Errorf("env = %v", first.Env)
	}

	if line := SummaryLine(out); line != "bounced 4 services: a ok, b FAILED (exit 2), c VERIFY FAILED (exit 1), d FAILED (exit -1); skipped 1" {
		t.Errorf("summary = %q", line)
	}
}

func TestBounceRefusesRoot(t *testing.T) {
	f := &fakeRunner{}
	_, err := Bounce([]Plan{{Service: config.Service{Name: "a", Restart: "x"}, Run: true}}, f.run, Env{EUID: 0}, "auto", time.Now())
	if err == nil || len(f.calls) != 0 {
		t.Fatalf("err %v calls %d: want refusal and no command run", err, len(f.calls))
	}
}

func TestTailTrims(t *testing.T) {
	long := strings.Repeat("x", outputTailBytes+500) + "END"
	got := tail([]byte(long), nil)
	if !strings.HasPrefix(got, "...") || !strings.HasSuffix(got, "END") || len(got) != outputTailBytes+3 {
		t.Errorf("tail len %d", len(got))
	}
}

func TestMarkerRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "service-outcomes.jsonl")
	if got, problems, err := ReadOutcomes(path); err != nil || got != nil || problems != nil {
		t.Fatalf("missing file: %v %v %v", got, problems, err)
	}
	in := []store.ServiceOutcome{{RunAtMs: 1, Name: "a", Trigger: "manual", Status: StatusOK}, {RunAtMs: 1, Name: "b", Trigger: "manual", Status: StatusSkipped, SkipReason: "x"}}
	if err := AppendOutcomes(path, in); err != nil {
		t.Fatal(err)
	}
	got, problems, err := ReadOutcomes(path)
	if err != nil || len(problems) != 0 || !reflect.DeepEqual(got, in) {
		t.Fatalf("got %+v problems %v err %v", got, problems, err)
	}
}

func TestCheck(t *testing.T) {
	dir := t.TempDir()
	problems := Check([]config.Service{
		{Name: "ok", Restart: "x", Dir: dir, Match: "m"},
		{Name: "missing", Restart: "x", Dir: filepath.Join(dir, "nope"), Match: "m"},
		{Name: "nomatch", Restart: "x"},
	}, "/home/u")
	if len(problems) != 2 || !strings.Contains(problems[0], `"missing"`) || !strings.Contains(problems[1], "note: no match") {
		t.Fatalf("problems = %v", problems)
	}
}
