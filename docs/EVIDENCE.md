# Classification and evidence per process

How `stalewatch stale`, `status`, the Claude Code hook and the status line
decide whether a process is affected by an `fseventsd` restart. All of it is
computed from unprivileged signals; stalewatch cannot test another process's
watcher directly.

## Runtime classification

For each tracked process that started before the current `fseventsd`,
stalewatch works out its runtime from the executable path and name and, for
anything else, the Mach-O file: a Bun single-file executable (such as Claude
Code's native build) has a `__BUN` segment, a Node single-executable
application a `__NODE_SEA` segment, a Go binary Go build info. It looks the
runtime up in one table (`internal/classify`) built from the harness results
in [COMPATIBILITY.md](COMPATIBILITY.md):

- `deaf`: node, Bun, Python (watchdog); their watchers went deaf in the
  harness.
- `survives` (shown as `expected fine`): Go binaries with no sign of FSEvents
  use (fsnotify uses kqueue, not `fseventsd`).
- `unknown`: anything not measured or not recognised (for example deno, or a
  system process named in `fseventsd`'s client list), and Go binaries that show
  a sign of using FSEvents through cgo: they import `FSEventStream*` symbols, or
  their build info lists a module known to wrap FSEvents (such as
  `github.com/fsnotify/fsevents` or `github.com/rjeczalik/notify`). Whether such
  streams survive depends on where they are scheduled, so they are `unknown`,
  not `deaf`.

The classification is computed when you ask, from the live process, so new
results in the table apply at once.

## Evidence levels

The runtime only says what a process would do if it watched files. For
processes on a `deaf` runtime that started before the current `fseventsd`, the
daemon gathers evidence per process (`internal/evidence`) and the verdict
becomes one of:

- `no watcher`: the process had no FSEvents run-loop thread when it was
  checked, so it had no stream that could go deaf. node (libuv) and Bun create
  that thread the first time they watch a path and keep it, so most processes
  that never watch (language servers, MCP servers, scripts) land here. It is
  true at the time of the check only: a process can start watching later. The
  daemon re-checks when a new thread has lived for 10 minutes (at most hourly
  per process), and finds Bun's named thread on every poll.
- `alive`: the process heard from the current `fseventsd`. Either its watcher
  thread used CPU after the restart (that thread only runs when a message
  arrives), or an "FSEvents Client State" record logged by the current
  `fseventsd` lists it. No CPU on the thread proves nothing by itself: the
  watched files may be quiet.
- `confirmed deaf`: it has the watcher thread, started before the restart, and
  is missing from a complete client list of the current `fseventsd` (complete
  means the record lists as many clients as its own `num_clients`). A missing
  pid has no stream registered with the new daemon. These records appear only
  when `fseventsd` logs them; stalewatch cannot request one.
- `expected deaf`: it has the watcher thread (or was not checked yet) and none
  of the above applies. This is the runtime prediction.
- `unknown` and `expected fine`: runtime only, no per-process evidence.

Only `confirmed deaf` and `expected deaf` count as stale: in the `status` exit
code, the hook and the status line. Every process line says what its verdict
rests on (`--json`: `verdict`, `verdict_evidence`, `verdict_counts`).

## How the watcher thread is found

Bun names its thread `CFThreadLoop`, so a libproc thread listing (no root, no
task port, microseconds per process) finds it. libuv's thread is unnamed, so
for node (and any process without the name) the daemon runs
`/usr/bin/sample <pid> 1` once and looks for a thread other than the main
thread with a `CFRunLoopRun` frame (libuv's is `uv__cf_loop_runner`). Any such
thread counts, known library or not, so an unrecognised watcher errs towards
`expected deaf`. The result is cached per process; the sample report itself is
written to a temporary file and deleted, and only the derived fields are
stored.

Cost of `sample`: the target process is suspended briefly while its stacks are
read; measured at 1.3-1.7 s wall and 0.1-0.2 s CPU per process (the `sample`
process itself, at nice 20). Only the daemon runs it, in the background, two at
a time, at most 4 processes per poll and 40 per hour. Configure it under
`watcher_evidence` in `config.json`: `enabled` (default true),
`max_samples_per_poll` (4) and `max_samples_per_hour` (40). The hook, status
line and other readers only read the stored result.

## Limits

- Measured on one Mac (macOS 14.6, Apple Silicon) with node 24, Bun (Claude
  Code's native build) and the harness programs. Python watchdog's thread is
  recognised by the same run-loop rule but was not sampled on a real watchdog
  process.
- Other macOS versions may name or shape these threads differently; then
  processes fall back to `expected deaf`, never to `no watcher` by mistake, as
  long as the watcher thread still runs a CFRunLoop.
- None of the verdicts is a test of the process's own watcher. The delivery
  probes measure stalewatch's own streams.
