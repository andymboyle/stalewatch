# stalewatch

A small macOS daemon and CLI that keeps track of `fseventsd`, the system's
file-event daemon, and tells you which of your processes may have stopped
seeing file changes after it restarts.

## The problem

`fseventsd` delivers file-change events to everything that watches files: dev
servers, bundlers in watch mode, test watchers, language servers, editors,
coding agents. Under heavy development workloads (many git worktrees,
dependency installs, coding agents creating and deleting files) it can leak
memory. On one 36 GB Mac it reached 25 GB.

The only cure is restarting `fseventsd`. But after a restart, many file
watchers that were already running go permanently deaf: the process stays
alive, receives no more events and reports no error. Dev servers stop
reloading, language servers miss edits, Claude Code sessions stop seeing
outside changes, and nothing tells you.

Which watchers go deaf was measured on macOS 14.6 with the compatibility
harness in `compat/` (full table: [docs/COMPATIBILITY.md](docs/COMPATIBILITY.md)):

| went deaf after the restart | kept working |
|---|---|
| node `fs.watch` (recursive and not), chokidar 3 and 4+, @parcel/watcher, the Vite dev server, `tsc --watch` on TypeScript 5.9, Bun `fs.watch` (recursive and not), Python watchdog | node `fs.watchFile` (polling), Go fsnotify (kqueue), `tsc --watch` on TypeScript 7 |
| a C FSEvents stream scheduled on a secondary thread's run loop | C FSEvents streams on a dispatch queue or on the main thread's run loop |

The difference is where the FSEvents stream is scheduled, not FSEvents itself:
with identical stream flags, a stream on a secondary thread's run loop (the
shape libuv uses) goes deaf, while streams on a dispatch queue or the main run
loop survive. Deno, fswatch and watchman were not measured. One to three runs
per watcher on one Mac; other macOS versions are untested.

## What stalewatch does

- Records `fseventsd`'s pid, start time and memory footprint, and its own state
  records from the unified log, notably `string_table_count`, which grows ahead
  of the memory leak and so works as an early warning.
- Detects every `fseventsd` restart, whoever caused it (you, stalewatch, macOS).
- Tracks your watcher-holding processes (node, bun, deno, vite, tsserver,
  editors' helpers, Claude Code and others; configurable) with their terminal
  and git worktree. After a restart it lists the ones that started before the
  current `fseventsd`, grouped so you can walk tab by tab, and classifies each
  from its runtime as expected `deaf`, `survives` or `unknown` (see
  "Classification").
- Attributes file-system churn: one FSEvents stream over your home directory
  counts how many paths each git worktree or directory creates, so `stalewatch
  churn` shows what is feeding `fseventsd`.
- Runs delivery probes: it opens a fresh FSEvents stream and keeps one
  long-lived stream (the canary) open, writes a file, and checks both get the
  event.
- Notifies you (macOS notifications) when memory, the string table or probe
  failures cross thresholds, or when `fseventsd` restarts.
- Restarts `fseventsd` on request (`stalewatch restart`) or, if you opt in,
  automatically, waiting for a quiet moment.
- Optionally bounces services you declare (a dev server under tmux, a launchd
  job) after a restart, so they get fresh watchers.
- Optional Claude Code integration: a hook that tells a session when it is
  affected, and a status line.

What it does not do:

- It does not prevent or fix the leak. It makes restarts visible and
  coordinated.
- It does not check each process's watcher. `deaf` means the process started
  before the current `fseventsd` and runs on a runtime whose watchers went deaf
  in the harness; it does not prove the process has a watcher at all.
- It does not restart processes in your terminal tabs for you; only services
  you declare are bounced.

## Requirements

- macOS on Apple Silicon or Intel. Tested on macOS 14 only; the release build
  targets macOS 14.0 as its minimum. Other versions are untested (see
  "Help test other macOS versions").
- To build from source: Go (the version in `go.mod`) and the Xcode Command Line
  Tools (`xcode-select --install`), because two files use CoreServices via cgo.

## Install from source

```
git clone https://github.com/andymboyle/stalewatch
cd stalewatch
make
./bin/stalewatch install
```

Where the binary goes (one rule):

- Built from source or downloaded: `install` copies the binary to
  `~/.local/bin/stalewatch` (change with `--bin-dir`) and the LaunchAgent runs
  that copy, so rebuilding never swaps the binary under the running daemon. If
  `~/.local/bin` is not on your `PATH`, `install` says so; add it, or pass
  `--link-dir <a directory on PATH>` to get a symlink.
- Installed with Homebrew (a future tap; see `packaging/homebrew/`): the
  binary is used in place and the LaunchAgent points at
  `$(brew --prefix)/opt/stalewatch/bin/stalewatch`, which survives
  `brew upgrade`. Nothing is copied.

`install` creates `~/.config/stalewatch/config.json` with the defaults, writes
`~/Library/LaunchAgents/dev.stalewatch.daemon.plist` and loads it. It does not
need root. macOS may then show a "Background Items Added" notification: that
is macOS reporting the new LaunchAgent, and it is expected. You can see or
switch it off in System Settings > General > Login Items.

## Quick start

```
stalewatch install
stalewatch doctor        # after a minute: is everything working?
stalewatch status        # fseventsd health; exit 1 if something needs attention
stalewatch stale         # what to restart after an fseventsd restart
stalewatch churn         # what is creating the most files
```

## Commands

`stalewatch --help` lists every command and flag; `stalewatch <command>
--help` shows one command's flags. Every view takes `--json` (schema-versioned,
for scripts and agents). The samples below are real output from this build,
shortened (`...`), with user names, paths and project names replaced.

`stalewatch doctor [--json]` - read-only self-check, one line per check with
the fix. Exit 0 when nothing failed, 1 otherwise.

```
DOCTOR_SAMPLE
```

`stalewatch status [--json] [--pid N]` - `fseventsd` health and a verdict.
Exit 0 ok, 1 possibly stale or an alert, 2 error. `--pid N` asks whether
process N is possibly affected.

```
STATUS_SAMPLE
```

The `canary` lines are two separate things: `now` is the canary stream open at
this moment; `across` is what the canary that was open when the current
`fseventsd` started observed across that restart, with the restart's time and
the canary it refers to. The daemon replaces the canary after that first probe
under a new instance, so the observation is kept while the stream is fresh.

`stalewatch stale [--json]` - tracked processes that started before the
current `fseventsd`, grouped by terminal and git worktree, each with its
expected behaviour and the signal its runtime was recognised by.

```
STALE_SAMPLE
```

`stalewatch churn [--json] [--since D] [--top N]` - which directories created
the most new paths (default: last 24 hours, top 10), split by heavy subtrees
such as `node_modules` and `.git`, with gaps in coverage and `fseventsd`'s
memory and `string_table_count` change over the same window. The last part is
correlation, not proof: stalewatch sees what was sent to `fseventsd`, not what
it keeps.

```
CHURN_SAMPLE
```

`stalewatch clients [--json]` - the latest FSEvents client dump `fseventsd`
logged (who is watching what, and how many events are queued).

```
CLIENTS_SAMPLE
```

`stalewatch history [--json] [--hours N]` - observed restarts with their
cause, and the memory and `string_table_count` series.

```
HISTORY_SAMPLE
```

`stalewatch restart [--bounce] [--dry-run]` - asks for confirmation, runs
`sudo killall fseventsd` (sudo prompts unless the helper is installed), waits
for the new instance and prints what to restart. `--bounce` then runs the
declared services; `--dry-run` shows what would be affected, whether the
machine looks busy and what would be bounced, and changes nothing:

```
DRYRUN_SAMPLE
```

`stalewatch services [--json]`, `services check`, `services bounce` - see
"Services".

`stalewatch install` / `stalewatch uninstall [--purge]` - the LaunchAgent; see
Install and Uninstall. `--skip-launchctl` writes or removes the files without
loading or unloading the job.

`stalewatch install-helper` / `uninstall-helper` - the optional sudoers line;
see Auto-restart and [SECURITY.md](SECURITY.md).

`stalewatch setup claude-code [--remove] [--dry-run] [--force] [--no-statusline]`
- see Claude Code integration.

`stalewatch config check [--json]` - validates `config.json` (unknown keys are
errors) and prints the effective config. Exit 1 when invalid.

`stalewatch hook [--explain]` and `stalewatch statusline` - run by Claude Code;
`hook --explain` shows what the hook would say in the current session.

`stalewatch daemon` - the poll loop, run by launchd. `stalewatch version`
prints version, commit and build date.

## Classification

For each tracked process that predates the current `fseventsd`, stalewatch
works out its runtime from unprivileged signals (the executable path and name,
and for anything else the Mach-O file: a Bun single-file executable such as
Claude Code's native build has a `__BUN` segment, a Node single-executable
application a `__NODE_SEA` segment, a Go binary Go build info) and looks it up
in one table (`internal/classify`) built from the harness results:

- `deaf`: node, bun, Python (watchdog); their watchers went deaf in the harness.
- `survives`: Go (fsnotify uses kqueue, not `fseventsd`). A Go program that
  uses FSEvents through cgo is misjudged by this rule; when such a process
  appears in `stalewatch clients`, treat its verdict with suspicion.
- `unknown`: anything not measured or not recognised (for example deno, or a
  system process named in `fseventsd`'s client list).

`status`, `stale`, the hook and the status line all use it. It is computed when
you ask, from the live process, so new results apply at once.

## Services

stalewatch cannot restart a dev server that lives in a terminal tab, but it can
run commands you declare, so things managed by tmux, launchd, a process manager
or containers get fresh watchers after a restart. In `config.json`:

```json
"services": [
  {"name": "web dev server", "dir": "~/src/web", "restart": "tmux respawn-pane -k -t web:0",
   "match": "vite", "verify": "curl -fsS http://localhost:5173 >/dev/null"},
  {"name": "api (launchd)", "restart": "launchctl kickstart -k gui/$(id -u)/com.example.api"}
]
```

A service with `match` (a regular expression on command lines) is bounced only
when a matching process started before the restart; one without is bounced
every time. `verify`, if set, must exit 0 afterwards. Commands run as you
through `/bin/sh -c` with a minimal environment and a timeout (`timeout_seconds`,
default 60); see [SECURITY.md](SECURITY.md).

```
$ stalewatch services check
SERVICES_CHECK_SAMPLE

$ stalewatch services
SERVICES_SAMPLE
```

`stalewatch restart --bounce` bounces them after a manual restart, `stalewatch
services bounce` bounces them now (it never restarts `fseventsd`), and
`"auto_restart": {"bounce_services": true}` does it after an automatic restart.
Outcomes are stored and shown by `stalewatch services`.

## Configuration

`~/.config/stalewatch/config.json` holds every threshold and interval;
`stalewatch config check` prints them all. If the file becomes invalid, the
daemon keeps running on its last valid settings (or the defaults), logs the
error and sends one notification, and `status`, `doctor`, the hook and the
status line all say `config invalid: <reason>`. Changes take effect when the
daemon restarts:

```
launchctl kickstart -k gui/$(id -u)/dev.stalewatch.daemon
```

Churn attribution is configured under `churn`: `enabled` (default true),
`roots` (default `["~"]`), `exclude` (default `~/Library` and `~/.Trash`),
`heavy_subtrees` (directory names counted separately, such as `node_modules`
and `.git`), `interval_seconds` (default 300) and limits on buckets and the
event queue.

## Claude Code integration

```
stalewatch setup claude-code --dry-run   # show the change as a diff
stalewatch setup claude-code             # apply it
```

This adds to `~/.claude/settings.json`:

- `SessionStart` and `UserPromptSubmit` hooks running `stalewatch hook`
  (timeout 5 s). The hook is silent unless something new applies, and then adds
  one short factual note to Claude's context: this session started before the
  last `fseventsd` restart (worded from its runtime's classification; Claude
  Code's native build is a Bun executable, so `deaf`), an alert is active, the
  daemon is down, or the config is invalid. Each note is said once per session
  per occurrence. It never fails a prompt: errors go to a log and the hook
  prints nothing.
- A `statusLine` running `stalewatch statusline`, e.g. `fsev 5.1MB ok`,
  `fsev 1.2GB high`, `fsev 5.1MB stale`.

It keeps every other setting and hook, writes a timestamped backup first, does
nothing if an equivalent entry already exists (any path to a `stalewatch`
binary counts), refuses malformed JSON, and will not replace a status line from
another tool unless you pass `--force` (it prints how to chain both instead;
`--no-statusline` adds only the hooks). It never touches `CLAUDE.md`.
`setup claude-code --remove` takes the entries out again.

## Auto-restart (off by default)

The daemon can restart `fseventsd` itself when its footprint reaches
`auto_restart.memory_bytes` (default 4 GiB) or when it logs "event table has
grown too large" (and, if you enable it, after repeated probe failures), at
most once per `auto_restart.min_interval_seconds` (default 6 hours).

It waits for a quiet moment (`defer_when_busy`, default on): while a
short-lived, write-heavy job is running (test runners, builds, package
installs; `busy_patterns`) or the 1-minute load average is above
`busy_load_fraction` (1.5) times the number of cores, a triggered restart is
deferred, for at most `max_defer_seconds` (30 minutes), and at once if the
footprint reaches `force_memory_bytes` (8 GiB). `stalewatch status` shows a
pending restart and `stalewatch restart --dry-run` shows what counts as busy
right now.

It is off by default because every restart deafens the watchers that are
running at that moment. An unattended restart trades a slow leak for broken
dev servers you may not notice; stalewatch then tells you which ones, but you
should choose that trade knowingly.

To turn it on: `stalewatch install-helper` (one sudoers line allowing only
`/usr/bin/killall fseventsd`; see [SECURITY.md](SECURITY.md)), then set
`"auto_restart": {"enabled": true}` in the config and restart the daemon.

## Privacy

Everything stays on your Mac; stalewatch makes no network connections. It
records `fseventsd`'s pid, start time, memory and log state records (which
include the paths FSEvents clients watch), and for tracked processes their
command lines (truncated), working directories, git worktree roots and
terminals. Churn attribution records directory paths (git worktrees, top-level
directories, heavy subtree names such as `node_modules`) with counts of paths
created, removed, renamed and modified per 5-minute interval: no individual
file names below those directories and never file contents. Data older than 30
days (configurable) is pruned. Details and paths are in
[SECURITY.md](SECURITY.md).

## Limitations

- Tested on macOS 14 only, on Apple Silicon.
- `deaf` and `survives` are expectations from the harness for the process's
  runtime, not a measurement of that process's watcher. The delivery probes
  measure stalewatch's own streams.
- `fseventsd` writes its state records to the unified log irregularly, so
  `string_table_count` can be hours old.
- Reading `fseventsd` memory uses `top`, which costs about 0.75 s of CPU per
  sample; reading the log costs 1-2 s of CPU per query (more on a busy machine).
  Both run on slower intervals than the main 30 s poll.
- CHURN_COST_SENTENCE
- Only processes of the current user are tracked.

## Help test other macOS versions

Only macOS 14.6 has been measured. On another version, run from the
repository root:

```
python3 compat/run.py
```

It needs only `python3` (Xcode Command Line Tools); each runtime it can test
(node, bun, deno, uv for Python, go, a C compiler) is optional and skipped when
missing. It installs the JavaScript watcher libraries into
`~/Library/Caches/stalewatch-compat` (never globally), starts one small watcher
per runtime and library on its own temporary directory, and checks that each
hears a change. Then it prints what it is about to do and asks you to type
`yes` before running `sudo killall fseventsd` (sudo may ask for your password;
`--no-restart` waits for you to restart it yourself). It makes new changes 5 s,
30 s and 90 s after the restart, records which watchers heard them, stops every
watcher and deletes its directories. `--check` runs only the before-restart
check and restarts nothing.

It writes one file, `compat/results/macos-<version>-<build>-<arch>-<time>.json`
(no user names or home paths in it), and prints a table. Send that file back in
an issue or pull request. `python3 compat/table.py` merges every results file
in `compat/results/` into [docs/COMPATIBILITY.md](docs/COMPATIBILITY.md).

`sh compat/native_repro.sh` is the minimal version: three C FSEvents streams
that differ only in where they are scheduled, one restart (it asks first).

## Related projects

Other tools that deal with a runaway `fseventsd`, mostly by restarting it:

- [Hixie/contraptions `fseventsd-watchdog`](https://github.com/Hixie/contraptions/tree/main/fseventsd-watchdog)
  restarts `fseventsd` as soon as it logs the warning that precedes the leak,
  with an analysis of the leak's cause.
- [talkstream/fseventsd-runaway](https://github.com/talkstream/fseventsd-runaway):
  a write-up, a read-only check script, a restart script that saves evidence
  first, and a Claude Code plugin.
- [RuslanTar/fseventsd-guard](https://github.com/RuslanTar/fseventsd-guard): a
  LaunchAgent with a root helper that restarts a runaway `fseventsd`, waiting
  for test runs and handling Docker around the restart.
- [dsifry/fseventsd-watchdog](https://github.com/dsifry/fseventsd-watchdog): a
  packaged background watchdog that restarts `fseventsd` on "event table has
  grown too large" or excessive size.
- [MrTin/omp-bad-fseventsd](https://github.com/MrTin/omp-bad-fseventsd): an
  extension for the omp coding agent that warns about a runaway `fseventsd` and
  restarts it after you confirm, listing stream holders before and after.
- [arpwal/leftovers](https://github.com/arpwal/leftovers): a menu-bar app that
  cleans up processes left behind by apps and coding agents, including an
  `fseventsd` watchdog.

stalewatch can restart `fseventsd` too, but its main job is the part these
mostly leave out: recording what happened and telling you which running
processes the restart affected.

## Uninstall

```
stalewatch setup claude-code --remove   # if you set it up
stalewatch uninstall-helper             # if you installed it
stalewatch uninstall                    # LaunchAgent and binary copy; keeps data
stalewatch uninstall --purge            # also deletes database, config, logs, hook state
```

Run the first two before `uninstall`, because `uninstall` removes the binary
copy they need (`uninstall` reminds you if either is still present). For a
Homebrew install, `uninstall` leaves the binary for `brew uninstall stalewatch`.

## License

MIT; see [LICENSE](LICENSE).
