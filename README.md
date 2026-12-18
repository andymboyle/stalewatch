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
loop survive. Deno, fswatch, watchman and Go programs that use FSEvents through
cgo were not measured. One to three runs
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
  from its runtime as expected `deaf`, `survives` or `unknown`. For the
  `deaf` runtimes it then looks for evidence per process (does it have an
  FSEvents watcher thread, has that thread run since the restart, does
  `fseventsd`'s own client list show it) and narrows the verdict to `confirmed
  deaf`, `expected deaf`, `alive` or `no watcher` (see "Classification").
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
- Wraps a dev server (`stalewatch run -- <command>`) and restarts it whenever
  `fseventsd` restarts; no daemon or config needed.
- Optional Claude Code integration: a hook that tells a session when it is
  affected, and a status line.

What it does not do:

- It does not prevent or fix the leak. It makes restarts visible and
  coordinated.
- It cannot test another process's watcher directly. `expected deaf` means the
  process has (or was not yet checked for) a watcher thread and nothing showed
  it alive since the restart; `confirmed deaf` rests on a client list that
  only appears when macOS logs one. See "Classification" for what each
  verdict can and cannot tell.
- It does not restart processes in your terminal tabs for you; only services
  you declare are bounced, and commands you started under `stalewatch run`.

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
stalewatch doctor (stalewatch dev (commit ba64977, built 2026-12-16T00:25:56Z))

pass  macOS            macOS 14.6 (tested)
pass  daemon installed /Users/me/Library/LaunchAgents/dev.stalewatch.daemon.plist runs /Users/me/.local/bin/stalewatch
pass  daemon loaded    gui/501/dev.stalewatch.daemon is loaded
pass  database         /Users/me/Library/Application Support/stalewatch/stalewatch.db readable, schema current
pass  daemon fresh     last poll 4s ago
pass  fseventsd        pid 36245, memory footprint 4.4 MiB (read with top)
pass  state log        log readable (last query 34s ago); last state record 2d05h ago, string_table_count 23476940
pass  delivery probe   last probe 4s ago delivered in 12 ms
pass  churn            stream open for 16m; 3 intervals stored since it opened, last 4s ago (740 events)
pass  services         none declared (optional: services in config.json, see stalewatch services check)
pass  auto-restart     off (default); sudoers helper installed, so stalewatch restart needs no password
pass  Claude Code      SessionStart and UserPromptSubmit hooks and status line set
pass  config           /Users/me/.config/stalewatch/config.json is valid

0 failed, 0 warnings (exit 0)
```

`stalewatch status [--json] [--pid N]` - `fseventsd` health and a verdict.
Exit 0 ok, 1 possibly stale or an alert, 2 error. `--pid N` asks whether
process N is possibly affected.

```
fseventsd   pid 36245, started 2026-12-15 18:23:49 (up 7m)
memory      4.2 MiB footprint (896.0 KiB compressed), sampled 19s ago
growth      n/a over last hour, n/a over last day
state log   string_table_count 23476940, num_clients 248 at 2026-12-13 13:17:47 (2d05h ago, previous instance pid 312)
restart     last at 2026-12-15 18:23:49 (previous pid 65672, source external)
alerts      memory>1.0 GiB: false, string_table>1000000: false, notified this instance: 1
too large   0 "event table has grown too large" warnings this instance (never seen)
probes      fresh ok 7ms 4m ago (last success 4m ago); canary ok 6ms 4m ago (last success 4m ago)
canary      now: stream #12 open since 2026-12-15 18:26:21 under fseventsd pid 36245 (daemon_start)
            across: fseventsd restart at 2026-12-15 18:23:49 (pid 65672 -> 36245): stream #10 (opened 2026-12-15 18:20:07) kept receiving events (first probe after it at 2026-12-15 18:24:07)
auto        helper installed: yes; auto-restart: disabled
churn       top source last hour: ~/Code/myapp (46793 of 47973 new paths; see `stalewatch churn`)
daemon      pid 37722, last poll 19s ago (fresh)
processes   47 tracked alive, 47 started before fseventsd: 37 expected deaf, 9 unknown, 1 expected fine (run `stalewatch stale`)
verdict     possibly_stale (exit 1)
  - 47 tracked processes started before the current fseventsd instance: 37 expected deaf, 9 unknown, 1 expected fine (see `stalewatch stale`)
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
fseventsd pid 36245 started 2026-12-15 18:23:49. 47 tracked processes started before it: 37 expected deaf, 9 unknown, 1 expected fine.
hint: These processes started before the current fseventsd instance. Those expected deaf run on a runtime whose file watchers were observed to stop receiving events after a restart (see docs/COMPATIBILITY.md); restart the ones that rely on file events. Unknown means not measured; survives means observed to keep working.

[expected deaf] [tty ttys002] (no git worktree)
   26478  claude         deaf     bun    age 11d01h  claude
          runtime: Bun single-file executable (claude.exe has a __BUN segment)

[expected deaf] [tty ttys004] (no git worktree)
   13259  node           deaf     node   age 1d20h   node /opt/homebrew/bin/typescript-language-server --stdio
          runtime: executable node
...
[expected unknown] [tty ??] (no git worktree)
    6193  Finder         unknown  other  age 9d00h   /System/Library/CoreServices/Finder.app/Contents/MacOS/Finder
          runtime: executable Finder is not a recognised runtime
...
[expected survives] [tty ttys006] ~/Code/api
    8094  air            survives go     age 5d20h   air -c .air.toml
          runtime: Go binary (air carries Go build info)

evidence by runtime:
  bun     deaf     macOS 14.6 (23G80), 3 harness runs: bun fs.watch (recursive and directory) stopped hearing changes
  go      survives Go binaries with no sign of FSEvents use; macOS 14.6 (23G80), 3 harness runs: fsnotify (kqueue) and TypeScript 7 tsc --watch kept working; FSEvents on a dispatch queue (stalewatch's own probe) kept working
  ...
```

`stalewatch churn [--json] [--since D] [--top N]` - which directories created
the most new paths (default: last 24 hours, top 10), split by heavy subtrees
such as `node_modules` and `.git`, with gaps in coverage and `fseventsd`'s
memory and `string_table_count` change over the same window. The last part is
correlation, not proof: stalewatch sees what was sent to `fseventsd`, not what
it keeps.

How exact the counts are: each interval keeps its total of new paths in a
counter of its own, apart from the per-directory breakdown, so the total stays
exact however many directories a burst touches. The breakdown is capped at
`churn.max_buckets` directories per interval; past the cap, new directories
are counted under an `(other)` bucket and the interval is reported as
`truncated` (attribution coarser, totals still exact). Counts become a lower
bound only when events were really lost: stalewatch's own queue was full, or
FSEvents flagged an event "must scan subdirectories", "user dropped" or
"kernel dropped" for a path that covers the watched, non-excluded tree
(FSEvents then coalesced or dropped the per-file events under it). Such
intervals are reported as `LOWER BOUND`; loss flags on paths inside an
excluded directory such as `~/Library` are counted (`must_scan_ignored_events`
in `--json`) but do not make an interval a lower bound. Intervals stored by
older versions keep the `overflowed` flag they were stored with.

```
churn since 2026-12-15 18:22:25 (20m window)
coverage    4 intervals, 18m observed, 1109 events (0 excluded)
gap         2026-12-15 18:23:49 .. 2026-12-15 18:24:07 (18s): fseventsd restarted; churn stream re-opened
total       395 new paths, 190 removed, 453 renamed, 491 modified

 new paths  share  bucket (subtree breakdown)
       103  26.1%  ~/.npm [dir]
                   tmp +71/-0, (other) +32/-22
        94  23.8%  ~/Code/myapp [worktree]
                   .git +60/-31, node_modules +30/-0, (other) +4/-1
        79  20.0%  ~/Code/myapp.feature-login [worktree]
                   .git +72/-38, dist +4/-2, (other) +3/-1
        56  14.2%  ~ [dir]
                   (other) +56/-27
        50  12.7%  ~/Code/api [worktree]
                   .git +41/-20, (other) +9/-9
         8   2.0%  ~/.cache [dir]
                   (other) +8/-0
         3   0.8%  ~/go [dir]
                   (other) +3/-0
         2   0.5%  ~/.config [dir]
                   (other) +2/-0
         0   0.0%  ~/Code [dir]
         0   0.0%  ~/Code/web [worktree]
                   ... and 1 more buckets (--top N)

fseventsd pid 36245 over the same window (correlation, not proof: these are fseventsd's own numbers over the same window; stalewatch cannot see which paths fseventsd retains):
  1 restarts in this window; figures below cover the current instance only
  memory footprint      3.7 MiB -> 4.3 MiB
  string_table_count    no state records from the current instance in this window
```

`stalewatch leak [--json] [--since D]` - tests, from stalewatch's own data,
the leading hypothesis for the leak: `fseventsd`'s memory footprint and string
table grow with the number of new paths created, not with the number of
watchers. Default window 7 days (`--since 7d` or `48h`). Exit 0.

Method: within each `fseventsd` instance (never across a restart, which resets
memory), time is cut into hourly intervals between memory samples (one hour
holds about 30 samples and 12 churn intervals: long enough to rise above
`top`'s jitter, short enough to give many points per instance), and,
separately, into intervals between consecutive `fseventsd` state records for
`string_table_count`. Each interval gets the new paths churn counted (a churn
interval cut by an edge counts in proportion), the growth, and the average
client count where a state record falls in it. A least-squares line of growth
against new paths gives bytes (or string-table entries) per new path and its
R²; the same against client-hours is the competing explanation. Intervals that
contain an `fseventsd` restart (or are cut short by one), daemon downtime
(memory samples over 15 minutes apart), a churn gap, or less than 90% churn
coverage are dropped and counted by reason.

Lower-bound intervals: an otherwise clean interval that overlaps a churn
interval whose counts are a lower bound (see `stalewatch churn` above) is
neither dropped nor fitted. Those are usually the busiest hours, exactly the
ones the hypothesis is about, so they are listed beside the fit with their
minimum new-path count, their growth, and the fit's prediction at that minimum.
They stay out of the fit because a least-squares line needs exact x values;
feeding it minimums would make busy hours look like more growth per path. The
comparison is one-sided: with a positive slope the prediction at a minimum is
itself a minimum, so an hour that grew less than it grew less than the fit
says whatever its true count (conclusive), while an hour that grew more may
simply have had more paths (not conclusive). With a zero or negative slope
the reverse holds. The report says which side applies.

The `instance` line gives the current `fseventsd` instance's uptime, its
footprint growth since its first sample and that growth per day, so it is
plain whether it is leaking at all right now.

Verdicts, per measure and then combined (two measures that disagree give "not
enough data yet"):

| verdict | rule |
|---|---|
| not enough data yet | footprint: under 24 kept intervals, new paths per interval with a standard deviation under 5000, or under 64 MiB total growth; string table: under 6 intervals, the same spread, or under 100000 entries of growth; or R² between 0.1 and 0.5; or client-hours fit within 0.1 R² of new paths |
| contradicts | enough data, and the slope is zero or negative or new paths explain under 10% of the variance (R² < 0.1) |
| supports | enough data, slope > 0, R² >= 0.5, and, when 6 or more intervals have a client count, new paths beat client-hours by at least 0.1 R² |

The thresholds are deliberately conservative: a few hours after a restart the
answer is "not enough data yet", with what is missing and a rough estimate of
how long until it can say more. `--json` includes every interval with its drop
reason, lower-bound flag and prediction, the thresholds used, per measure
`exact_intervals`, `lower_bound_intervals` and the `lower_bound_*` totals, and
the current instance's numbers under `current_instance`.

```
hypothesis  fseventsd's memory footprint and string table grow with the number of new paths created, not with the number of watchers
window      since 2026-12-08 21:57:11 (7d00h); 5 fseventsd instances with memory samples
instance    fseventsd pid 29420 up 1d23h; footprint 4.6 MiB -> 7.9 MiB since its first sample (+3.4 MiB, +1.7 MiB per day)

footprint (memory footprint from top; hourly intervals between memory samples, within one fseventsd instance)
  intervals   3 exact covering 3h04m; 2 lower bound; 5 dropped (4 fseventsd_restart, 1 churn_not_recorded); 1 in progress
  new paths   14765 in exact intervals (standard deviation 6096 per interval)
  growth      +1.9 MiB in exact intervals
  vs paths    +54.7 bytes per new path, intercept +371.9 KiB per interval, R² 0.42 (n 3)
  vs clients  not compared: 0 kept intervals with a known client count (need 6)
  lower bnd   2 intervals (2h01m) not in the fit: >= 1061037 new paths, growth +400.0 KiB, fit predicts +56.1 MiB at those minimums; 0 grew more, 2 grew less
              the slope is positive, so the prediction at a minimum count is itself a minimum: growth below it is conclusive (grew less than the fit says, whatever the true count), growth above it is not (the true count may be higher)
              2026-12-09 08:56:42  >=   953390 new paths  growth -16.0 KiB, fit +50.1 MiB
              2026-12-09 11:35:42  >=   107647 new paths  growth +416.0 KiB, fit +6.0 MiB
  result      NOT ENOUGH DATA YET
              missing: 3 of 24 kept intervals
              missing: growth over kept intervals 1.9 MiB, need 64.0 MiB

string table (string_table_count from fseventsd's state records; intervals between consecutive state records, within one fseventsd instance)
  intervals   none yet
  result      NOT ENOUGH DATA YET
              missing: 0 of 6 kept intervals
            15 state records in the window came from fseventsd instances stalewatch never sampled (logged before it ran); not usable

verdict     NOT ENOUGH DATA YET
            Not enough data yet to support or contradict the hypothesis.
            when: about 4d06h more at the current rates, if the gaps and workload stay similar

limits
  - churn only sees the watched roots (default: your home directory minus ~/Library and ~/.Trash); fseventsd sees the whole volume, ...
  ...
```

Known limits, also printed with every report: churn sees only the watched
roots while `fseventsd` sees the whole volume; churn counts creation events,
not distinct paths `fseventsd` has never seen; the footprint from `top` is
coarse; `string_table_count` and client counts arrive only when `fseventsd`
logs a state record, which cannot be requested; intervals with lower-bound
new-path counts are kept out of the fit and only their one-sided comparison
with it is evidence; and correlation is not proof.

`stalewatch clients [--json]` - the latest FSEvents client dump `fseventsd`
logged (who is watching what, and how many events are queued).

```
Client state logged 2026-12-15 17:04:57 (1h26m ago) by EARLIER fseventsd instance pid 70658; 37 clients.
Point-in-time record logged by fseventsd itself; it cannot be refreshed on demand without root.

    PID  NAME                      QUEUED       MAX      ALLOC EXCL  PATHS
  70658  fseventsd                   6386      8192    1.0 MiB    0  /
   6193  Finder                        15       460    2.4 KiB    0  ~/Library/Containers
  71047  stalewatch                     5       460      540 B    0  ~/Library/Application Support/stalewatch/probe
    778  Dock                           9       460      345 B    0  Applications
...
```

`stalewatch history [--json] [--hours N]` - observed restarts with their
cause, and the memory and `string_table_count` series.

```
fseventsd instances observed by stalewatch:
  pid 65107   started 2026-12-15 16:48:33  seen 2026-12-15 16:48:42 .. 2026-12-15 16:55:07  RESTART, source manual: stalewatch restart
  pid 80936   started 2026-12-15 17:44:50  seen 2026-12-15 17:45:12 .. 2026-12-15 17:45:42  RESTART, source external
  pid 36245   started 2026-12-15 18:23:49  seen 2026-12-15 18:24:07 .. 2026-12-15 18:25:07  RESTART, source external
...
string_table_count (leak indicator):
  2026-12-09 14:02:40  pid 312     string_table       2030  clients   64
  2026-12-12 06:41:17  pid 312     string_table    6371641  clients  252
  2026-12-13 13:17:47  pid 312     string_table   23476940  clients  248
```

`stalewatch restart [--bounce] [--dry-run]` - asks for confirmation, runs
`sudo killall fseventsd` (sudo prompts unless the helper is installed), waits
for the new instance and prints what to restart. `--bounce` then runs the
declared services; `--dry-run` shows what would be affected, whether the
machine looks busy and what would be bounced, and changes nothing:

```
fseventsd pid 36245, started 2026-12-15 18:23:49 (up 7m)
memory footprint 4.2 MiB (1.0 MiB compressed)

After the restart these 38 tracked processes will be possibly stale:

[expected deaf] [tty ttys002] (no git worktree)
   26478  claude         deaf     bun    age 11d01h  claude
          runtime: Bun single-file executable (claude.exe has a __BUN segment)
...
Nothing looks busy (no build, test or install running; 1-min load 19.4 on 14 cores).
Quiet-moment rule (simulated memory trigger): an automatic restart now would go ahead (nothing busy).

No services declared (config key "services"); nothing would be bounced.

Dry run: fseventsd was not restarted and nothing was run.
```

`stalewatch services [--json]`, `services check`, `services bounce` - see
"Services".

`stalewatch run [--settle D] [--grace D] [--poll D] -- <command> [args...]` -
run a command and restart it whenever `fseventsd` restarts; see "Run a dev
server under stalewatch".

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
- `survives`: Go binaries with no sign of FSEvents use (fsnotify uses kqueue,
  not `fseventsd`).
- `unknown`: anything not measured or not recognised (for example deno, or a
  system process named in `fseventsd`'s client list), and Go binaries that show
  a sign of using FSEvents through cgo: they import `FSEventStream*` symbols, or
  their Go build info lists a module known to wrap FSEvents (such as
  `github.com/fsnotify/fsevents` or `github.com/rjeczalik/notify`). Such
  programs are not measured yet; whether their streams survive depends on where
  they are scheduled (stalewatch itself is one, and its dispatch-queue streams
  survive), so they are `unknown`, not `deaf`.

`status`, `stale`, the hook and the status line all use it. It is computed when
you ask, from the live process, so new results apply at once.

### Evidence per process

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
  arrives, such as an event batch or a rebuilt watcher set), or an "FSEvents
  Client State" record logged by the current `fseventsd` lists it. No CPU on
  the thread proves nothing by itself: the watched files may be quiet.
- `confirmed deaf`: it has the watcher thread, started before the restart, and
  is missing from a complete client list of the current `fseventsd` (complete
  means the record lists as many clients as its own `num_clients`). A missing
  pid has no stream registered with the new daemon. These records appear only
  when something with root makes `fseventsd` log them; stalewatch cannot
  request one, so this verdict is rare.
- `expected deaf`: it has the watcher thread (or was not checked yet) and none
  of the above applies. This is the runtime prediction, as before.
- `unknown` and `expected fine` are unchanged (runtime only, no per-process
  evidence).

Only `confirmed deaf` and `expected deaf` count as stale: in the `status` exit
code, the hook and the status line. `stale` and `status` print how many
processes are in each bucket, and every process line says what its verdict
rests on (`--json`: `verdict`, `verdict_evidence`, `verdict_counts`).

How the watcher thread is found: Bun names it `CFThreadLoop`, so a libproc
thread listing (no root, no task port, microseconds per process) finds it.
libuv's thread is unnamed, so for node (and any process without the name) the
daemon runs `/usr/bin/sample <pid> 1` once and looks for a thread other than
the main thread with a `CFRunLoopRun` frame (libuv's is `uv__cf_loop_runner`).
Any such thread counts, known library or not, so an unrecognised watcher errs
towards `expected deaf`. The result is cached per process.

Cost of `sample`: the target process is suspended briefly while its stacks are
read; measured here at 1.3-1.7 s wall and 0.1-0.2 s CPU per process (the
`sample` process itself, at nice 20). Only the daemon runs it, in the
background, two at a time, at most 4 processes per poll and 40 per hour
(`watcher_evidence` in config.json; `"enabled": false` turns the checks off).
The hook, status line and readers only read the stored result.

Limits: measured on one Mac (macOS 14.6, Apple Silicon) with node 24, Bun
(Claude Code's native build) and the harness programs. Python watchdog's
thread is recognised by the same run-loop rule but was not sampled on a real
watchdog process. Other macOS versions may name or shape these threads
differently; then processes fall back to `expected deaf`, never to `no
watcher` by mistake, as long as the watcher thread still runs a CFRunLoop.

## Run a dev server under stalewatch

`stalewatch run` is the zero-config option for a dev server in a terminal tab:
it starts the command as its child and restarts it whenever `fseventsd`
restarts, so the server's file watchers are always fresh.

```
$ stalewatch run -- bun run dev
  VITE v6.0.0  ready in 412 ms
  ...
stalewatch: fseventsd restarted (pid 412 -> 9031); restarting bun run dev so its file watchers are fresh
  VITE v6.0.0  ready in 398 ms
```

It needs no daemon, database or config: it checks the `fseventsd` pid and start
time once a second (`--poll`), waits `--settle` (default 2 s) after a change so
the new `fseventsd` is up, then sends SIGTERM to the command's process group,
SIGKILL after `--grace` (default 10 s), and starts it again. Several restarts
within the settle window become one. Ctrl-C and other signals reach the
command, and `stalewatch run` exits with its exit code; a command that exits by
itself is not started again.

The command keeps your terminal: it gets the terminal itself as stdin, stdout
and stderr (no pseudo-terminal in between), and its process group is made the
terminal's foreground group, so colours, key shortcuts and Ctrl-C work as if it
ran directly. Ctrl-Z (suspend) is not supported.

`run` versus `services`: `run` wraps one command you start yourself, in the
foreground, and acts on its own. Services are declared once in `config.json`
for things that run elsewhere (tmux, launchd, containers) and are bounced by
`stalewatch restart --bounce`, `services bounce` or the daemon's auto-restart.

## Services

For things managed by tmux, launchd, a process manager or containers,
stalewatch can run commands you declare, so they get fresh watchers after a
restart. In `config.json`:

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
2 services declared; config shape valid (checked when the config loaded)
  services "api (launchd)": note: no match pattern, so it is bounced after every restart

$ stalewatch services
bounce after automatic restarts: false (auto_restart.bounce_services)
web dev server
  restart: tmux respawn-pane -k -t web:0
  dir:     ~/src/web
  match:   vite
  verify:  curl -fsS http://localhost:5173 >/dev/null
  last:    never bounced
api (launchd)
  restart: launchctl kickstart -k gui/$(id -u)/com.example.api
  last:    never bounced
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

Watcher evidence is configured under `watcher_evidence`: `enabled` (default
true), `max_samples_per_poll` (default 4) and `max_samples_per_hour` (default
40); see "Evidence per process".

Churn attribution is configured under `churn`: `enabled` (default true),
`roots` (default `["~"]`), `exclude` (default `~/Library` and `~/.Trash`),
`heavy_subtrees` (directory names counted separately, such as `node_modules`
and `.git`), `interval_seconds` (default 300), `max_buckets` (default 2000
directories per interval, the rest counted under `(other)`) and `queue_size`
(default 65536 events).

## Claude Code integration

```
stalewatch setup claude-code --dry-run   # show the change as a diff
stalewatch setup claude-code             # apply it
```

This adds to `~/.claude/settings.json`:

- `SessionStart` and `UserPromptSubmit` hooks running `stalewatch hook`
  (timeout 5 s). The hook is silent unless something new applies, and then adds
  one short factual note to Claude's context: this session started before the
  last `fseventsd` restart and its verdict is `confirmed deaf` or `expected
  deaf` (Claude Code's native build is a Bun executable; a session with no
  watcher thread, or whose watcher thread ran after the restart, gets no
  note), an alert is active, the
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
- `expected deaf` and `survives` are expectations from the harness for the
  process's runtime; `no watcher`, `alive` and `confirmed deaf` add evidence
  about the process (see "Evidence per process"), but none of them is a test
  of that process's watcher. The delivery probes measure stalewatch's own
  streams.
- `fseventsd` writes its state records to the unified log irregularly, so
  `string_table_count` can be hours old.
- Reading `fseventsd` memory uses `top`, which costs about 0.75 s of CPU per
  sample; reading the log costs 1-2 s of CPU per query (more on a busy machine).
  Both run on slower intervals than the main 30 s poll.
- Churn attribution keeps one FSEvents stream over your home directory open
  all the time. Measured with it on (default settings, a busy machine with a
  load average around 20): the daemon process itself used 0.51 s of CPU in its
  first 16 minutes and about 21 MB resident memory. The larger cost is the
  `log` and `top` subprocesses above, which run with or without churn. When a
  burst outruns the event queue, or FSEvents coalesces or drops events under
  the watched tree (its must-scan-subdirectories and dropped flags), the
  interval's counts are a lower bound; a burst that touches more directories
  than `churn.max_buckets` only coarsens attribution (the `(other)` bucket),
  totals stay exact. Set `"churn": {"enabled": false}` to turn it off.
- Only processes of the current user are tracked.
- `stalewatch leak` measures correlation over stalewatch's own samples, not
  cause. It needs about a day of clean hourly intervals inside long-lived
  `fseventsd` instances; frequent restarts or daemon downtime delay it, and
  the string-table measure needs two state records from the same instance.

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
