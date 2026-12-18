# stalewatch

[![CI](https://github.com/andymboyle/stalewatch/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/andymboyle/stalewatch/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/andymboyle/stalewatch)](https://github.com/andymboyle/stalewatch/releases/latest)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)
[![Go 1.26+](https://img.shields.io/badge/go-1.26%2B-00ADD8.svg?logo=go)](go.mod)
[![macOS 14+](https://img.shields.io/badge/macOS-14%2B-lightgrey.svg?logo=apple)](#requirements)

A macOS daemon 😈 and CLI that keeps an eye on `fseventsd`, the system's
file-event daemon. It tracks its memory and its restarts, and it tells you
which of your processes a restart left silently deaf to file changes.

> **Status: early.** Measured on one Mac (macOS 14.6, Apple Silicon). The
> cause of the memory growth is still unknown. Build from source only for now.

[Compatibility table](docs/COMPATIBILITY.md) · [Evidence levels](docs/EVIDENCE.md) · [Leak test](docs/LEAK.md) · [Security](SECURITY.md)

What `stalewatch stale` tells you after a restart (an illustration of real
output, shortened, with names changed):

<img src="docs/img/stale.svg" width="860" alt="Illustration of stalewatch stale output with names changed. It lists processes that started before the current fseventsd, grouped by terminal and worktree: a Vite server and a claude (Bun) session marked confirmed deaf in red, a tsc --watch marked expected deaf in yellow, and a node process with no watcher, each with an evidence line.">

## What it does

- **Watches `fseventsd` and yells when it's in trouble.** It records
  `fseventsd`'s memory footprint, its state records from the unified log and
  every restart, whoever caused it. You get a macOS notification when memory or
  the string table crosses a threshold, when delivery probes fail, or when
  `fseventsd` restarts.
- **Tells you which processes a restart broke.** Restarting `fseventsd`
  silently breaks FSEvents watchers that were already running in node (libuv),
  Bun and Python watchdog. The process stays alive, gets no more events and
  reports no error. I actually measured this one
  ([docs/COMPATIBILITY.md](docs/COMPATIBILITY.md)). After a restart,
  `stalewatch stale` lists your processes that started before it, grouped by
  terminal and git worktree, each with an evidence level: `no watcher`,
  `alive`, `confirmed deaf`, `expected deaf` or `unknown`
  ([docs/EVIDENCE.md](docs/EVIDENCE.md)).

  <img src="docs/img/restart.svg" width="860" alt="Diagram. Before the restart, fseventsd pid 312 delivers file events to vite (node), tsc --watch (node) and claude (bun); air (Go) gets its events from the kernel through kqueue. After the restart a new fseventsd, pid 9031, is running. The node and bun processes are still running, but their links are broken: they hear nothing and report no error. air keeps working. Anything started after the restart connects to the new fseventsd normally.">

- **Restarts a dev server for you.** `stalewatch run -- <command>` runs a
  command and restarts it whenever `fseventsd` restarts, so its watchers are
  always fresh. No daemon or config needed.
- **Optional safe restart.** `stalewatch restart` restarts `fseventsd` and
  lists what to restart afterwards. With one sudoers line (`stalewatch
  install-helper`) it needs no password, and you can opt in to an automatic
  restart that waits for a quiet moment.
- **Optional Claude Code integration.** A hook that tells a Claude Code session
  when it was started before the last restart, and a status line.

What it won't do: prevent or fix the memory growth. It also can't test another
process's watcher directly, so every verdict comes with an evidence level that
says what it rests on.

## Why the hell did you write this?

Have you ever had too many Claude terminals running for six weeks straight,
and your Mac started using all its swap because a system daemon you'd never
heard of quietly ate 25 GB, and then when you restarted it half your dev
servers silently stopped hot reloading, so you wrote a daemon to keep an eye
on the daemon?

Yeah me too weird we both had this extremely specific, niche problem.

I heard you like daemons bro so I put a daemon in your daemon to watch your
daemon while you daemon.

I keep a lot of long-running terminals open at once. Mostly AI coding agents
(Claude Code), each in its own git worktree with its own dev server, type
checker and test watcher, and I leave them running for days. After 42 days
without a reboot (yes, I know), my 36 GB machine was swapping almost 19 GB and
everything crawled. None of my own processes were the problem. It was
`fseventsd`, a macOS system daemon I had never once thought about, sitting at
about 25 GB.

And if I started Zoom, my computer started levitating with anger. So,
something had to be done.

Restarting `fseventsd` fixed the memory right away. Swap fell from about 18 GB
to 7 GB. But then the second problem showed up. Hot reload and type checking
quietly stopped working in terminals all over the machine. Nothing crashed.
Nothing logged an error. The watchers had stopped being told about file
changes. And I had a dozen tabs open and no way to tell which ones were broken,
short of restarting all of them.

So stalewatch does the two things I wanted that day. It notices when
`fseventsd` is growing before the machine falls over, and after a restart it
tells me (and the agents in those terminals) exactly which processes need
restarting.

## What I know and what I don't

What I know:

- `fseventsd` can grow to tens of GB. One observed case: about 25 GB after 42
  days of uptime on macOS 14.6 (a 36 GB Mac). Other people have written up the
  same growth on macOS 15 and later (see [Why stalewatch](#why-stalewatch-and-when-to-use-something-else)).
  Here is that instance's string table, from the four days of its state
  records that stalewatch has:

  <img src="docs/img/string-table.svg" width="860" alt="Line chart of fseventsd's string table count for one instance (pid 312) on one Mac running macOS 14.6, from 15 state records between December 9 and December 13, 2026. It stays in the low thousands on December 9 and 10 (2,030 at the first point), there are no records on December 11, then it climbs from 6.4 million on December 12 to 23,476,940 on December 13.">

- Restarting `fseventsd` (`sudo killall fseventsd`; launchd starts a new one at
  once) clears it.
- A restart breaks file watching in anything already running on node (Vite,
  chokidar, @parcel/watcher, `tsc --watch` on TypeScript 5), Bun or Python
  watchdog. Polling watchers, Go fsnotify and TypeScript 7 keep working. The
  full table, and a small C program that reproduces it without any of those,
  are in [docs/COMPATIBILITY.md](docs/COMPATIBILITY.md).

What I don't know:

- **Why it grows.** No idea yet. In two days of watching one machine,
  hours with over a million file creations produced almost no memory growth, so
  simple file churn doesn't explain it. My working guess, and it is only a
  guess, is a failure that starts late in an instance's life, after which paths
  pile up. `stalewatch leak` exists to test that from stalewatch's own data,
  and right now it says "not enough data yet". Details:
  [docs/LEAK.md](docs/LEAK.md).
- Whether other macOS versions behave the same.

Everything above was measured on one Mac. That's a sample size of one. If
you're on something else, send me your results: [How you can help](#how-you-can-help).

## Requirements

- macOS on Apple Silicon or Intel. Tested on macOS 14.6 only; builds target
  macOS 14.0 as the minimum.
- Go 1.26 or newer (the `go` line in `go.mod`) and the Xcode Command Line
  Tools (`xcode-select --install`): the build needs cgo, because the FSEvents
  streams use CoreServices.

## Install

Build from source (it's the only way for now):

```
git clone https://github.com/andymboyle/stalewatch
cd stalewatch
make                      # builds ./bin/stalewatch
./bin/stalewatch install
```

No Homebrew and no prebuilt release binaries yet: there's no tap and no signed
release. (`packaging/homebrew/` and `scripts/release.sh` are templates for
later.)

`install` copies the binary to `~/.local/bin/stalewatch` (change with
`--bin-dir`; `--link-dir <dir on PATH>` adds a symlink) and the LaunchAgent
runs that copy, so rebuilding never swaps the binary under the running daemon.
It creates `~/.config/stalewatch/config.json` with the defaults, writes
`~/Library/LaunchAgents/dev.stalewatch.daemon.plist` and loads it. It needs no
root. macOS may show a "Background Items Added" notification for the new
LaunchAgent; that is expected (System Settings > General > Login Items).

Then:

```
stalewatch doctor        # after a minute: is everything working?
stalewatch status        # fseventsd health; exit 1 if something needs attention
stalewatch stale         # what to restart after an fseventsd restart
```

## Sample output

Real output from the current build, shortened (`...`), with user names and
project names replaced.

`stalewatch status`:

```
fseventsd   pid 29420, started 2026-12-16 10:32:01 (up 2d00h)
memory      8.3 MiB footprint (2.9 MiB compressed), sampled 48s ago
growth      -147.8 KiB/h over last hour, +48.1 KiB/h over last day
state log   string_table_count 23476940, num_clients 248 at 2026-12-13 13:17:47 (4d21h ago, previous instance pid 312)
restart     last at 2026-12-16 10:32:01 (previous pid 20517, source external)
alerts      memory>1.0 GiB: false, string_table>1000000: false, notified this instance: 1
too large   0 "event table has grown too large" warnings this instance (never seen)
probes      fresh ok 10ms 1m ago (last success 1m ago); canary ok 32ms 1m ago (last success 1m ago)
canary      now: stream #19 open since 2026-12-18 10:29:11 under fseventsd pid 29420 (daemon_start)
            across: fseventsd restart at 2026-12-16 10:32:01 (pid 20517 -> 29420): stream #16 (opened 2026-12-16 10:30:46) kept receiving events (first probe after it at 2026-12-16 10:32:16)
auto        helper installed: yes; auto-restart: disabled
churn       top source last hour: ~/Code/myapp (4273 of 10532 new paths; see `stalewatch churn`)
daemon      pid 5438, last poll 18s ago (fresh)
processes   68 tracked alive, 40 started before fseventsd, 15 count as stale (run `stalewatch stale`)
            15 confirmed deaf, 0 expected deaf, 0 alive, 25 no watcher, 0 unknown, 0 expected fine
verdict     possibly_stale (exit 1)
  - 40 tracked processes started before the current fseventsd instance, 15 count as stale: ...
```

The canary is a long-lived FSEvents stream stalewatch keeps open; `across`
records whether the one open during the last restart kept receiving events.

`stalewatch stale`:

```
fseventsd pid 29420 started 2026-12-16 10:32:01. 40 tracked processes started before it, 15 count as stale: 15 confirmed deaf, 0 expected deaf, 0 alive, 25 no watcher, 0 unknown, 0 expected fine.
hint: These processes started before the current fseventsd instance. Confirmed deaf: ...

[confirmed deaf] [tty ttys003] ~/Code/myapp
   41210  node           deaf     node   age 2d03h   node /Users/me/Code/myapp/node_modules/.bin/vite
          runtime: executable node
          evidence: has a libuv FSEvents thread (uv__cf_loop_runner), and no stream registered in the complete client dump the current fseventsd logged at 2026-12-17 11:00

[confirmed deaf] [tty ttys005] (no git worktree)
   26478  claude         deaf     bun    age 13d18h  claude
          runtime: Bun single-file executable (claude.exe has a __BUN segment)
          evidence: has a Bun CFThreadLoop thread, and no stream registered in the complete client dump the current fseventsd logged at 2026-12-17 11:00
...
[no watcher] [tty ttys005] (no git worktree)
   26581  node           deaf     node   age 13d18h  node /Users/me/.npm/_npx/0123456789abcdef/node_modules/.bin/some-mcp-server
          runtime: executable node
          evidence: no FSEvents run-loop thread when checked at 2026-12-16 10:38 (sample), so nothing to go deaf then; it could start watching later

evidence by runtime:
  bun     deaf     macOS 14.6 (23G80), 3 harness runs: bun fs.watch (recursive and directory) stopped hearing changes
  node    deaf     macOS 14.6 (23G80), 3 harness runs: node fs.watch (recursive and directory), chokidar 6 and 3, @parcel/watcher, vite 8 and tsc 5 all stopped hearing changes; only fs.watchFile polling kept working
  ...
```

Only `confirmed deaf` and `expected deaf` count as stale (in the exit code, the
hook and the status line). `confirmed deaf` needs a client list that
`fseventsd` logs only now and then; without one, a process with a watcher
thread and no sign of life since the restart is `expected deaf`.

## Commands

`stalewatch --help` lists every command; `stalewatch <command> --help` shows
its flags. Every view takes `--json` (schema-versioned, for scripts).

| command | what it does |
|---|---|
| `status [--json] [--pid N]` | `fseventsd` health and a verdict. Exit 0 ok, 1 possibly stale or an alert, 2 error. `--pid N`: is process N affected? |
| `stale [--json]` | tracked processes that started before the current `fseventsd`, by terminal and worktree, with their evidence level |
| `doctor [--json]` | read-only self-check, one line per check with the fix; exit 1 on a failure |
| `churn [--json] [--since D] [--top N]` | which directories created the most new paths (default 24 h, top 10); see [docs/CHURN.md](docs/CHURN.md) |
| `leak [--json] [--since D]` | tests one hypothesis about the memory growth against stored data; see [docs/LEAK.md](docs/LEAK.md) |
| `clients [--json]` | the latest FSEvents client list `fseventsd` logged (who watches what) |
| `history [--json] [--hours N]` | observed restarts with their cause, memory and `string_table_count` series |
| `restart [--bounce] [--dry-run]` | confirm, run `sudo killall fseventsd`, wait for the new instance, list what to restart. `--dry-run` shows what would be affected and whether the machine looks busy, and changes nothing |
| `run [--settle D] [--grace D] [--poll D] -- <command> [args...]` | run a command and restart it whenever `fseventsd` restarts |
| `services [--json]`, `services check`, `services bounce` | declared services (see [Services](#services)) |
| `install` / `uninstall [--purge]` | the LaunchAgent and binary copy; `--skip-launchctl` writes or removes files only |
| `install-helper` / `uninstall-helper` | the optional sudoers line (see [SECURITY.md](SECURITY.md)) |
| `setup claude-code [--remove] [--dry-run] [--force] [--no-statusline]` | Claude Code hook and status line |
| `config check [--json]` | validate `config.json` (unknown keys are errors) and print the effective config |
| `hook [--explain]`, `statusline` | run by Claude Code; `hook --explain` shows what the hook would say now |
| `daemon`, `version` | the poll loop (run by launchd); build identity |

## Run a dev server under stalewatch

The no-setup option. Wrap your dev server and stop thinking about it
(an illustration, not a capture; the same output as text below):

<img src="docs/img/run.svg" width="860" alt="Illustration of stalewatch run wrapping bun run dev. Vite starts, fseventsd restarts from pid 412 to 9031, stalewatch prints a yellow line saying it is restarting bun run dev so its file watchers are fresh, and Vite starts again.">

```
$ stalewatch run -- bun run dev
  VITE v6.0.0  ready in 412 ms
  ...
stalewatch: fseventsd restarted (pid 412 -> 9031); restarting bun run dev so its file watchers are fresh
  VITE v6.0.0  ready in 398 ms
```

It checks the `fseventsd` pid and start time once a second (`--poll`), waits
`--settle` (default 2 s) after a change, sends SIGTERM to the command's process
group, SIGKILL after `--grace` (default 10 s), and starts it again. The command
gets your terminal directly (no pseudo-terminal), so colours, keys and Ctrl-C
work as usual; Ctrl-Z is not supported. `stalewatch run` exits with the
command's exit code, and a command that exits by itself is not restarted.

## Services

For things managed elsewhere (tmux, launchd, containers), declare commands in
`config.json` that stalewatch runs after a restart so they get fresh watchers:

```json
"services": [
  {"name": "web dev server", "dir": "~/Code/myapp", "restart": "tmux respawn-pane -k -t web:0",
   "match": "vite", "verify": "curl -fsS http://localhost:5173 >/dev/null"},
  {"name": "api (launchd)", "restart": "launchctl kickstart -k gui/$(id -u)/com.example.api"}
]
```

A service with `match` (a regular expression on command lines) is bounced only
when a matching process started before the restart; one without is bounced
every time. `verify`, if set, must exit 0 afterwards. They run on `stalewatch
restart --bounce`, `stalewatch services bounce`, or after an automatic restart
with `"auto_restart": {"bounce_services": true}`. Commands run as you through
`/bin/sh -c` with a minimal environment and a timeout; see
[SECURITY.md](SECURITY.md).

## Auto-restart (off by default)

The daemon can restart `fseventsd` itself when its footprint reaches
`auto_restart.memory_bytes` (default 4 GiB) or when it logs "event table has
grown too large", at most once per 6 hours. It waits for a quiet moment: while
a build, test run or package install is running, or the load is high, it
defers, for at most 30 minutes, or at once if the footprint reaches 8 GiB.

It's off by default because every restart deafens whatever watchers are
running at that moment. Only turn it on if you're fine with that trade. To
turn it on: `stalewatch install-helper`, set `"auto_restart": {"enabled": true}` in the config, and
restart the daemon.

## Configuration

`~/.config/stalewatch/config.json` holds every threshold, interval and the
list of tracked process names; `stalewatch config check` prints them all.
Changes take effect when the daemon restarts:

```
launchctl kickstart -k gui/$(id -u)/dev.stalewatch.daemon
```

If the file becomes invalid, the daemon keeps running on its last valid
settings (or the defaults), and `status`, `doctor`, the hook and the status
line say `config invalid: <reason>`.

## Claude Code integration

```
stalewatch setup claude-code --dry-run   # show the change as a diff
stalewatch setup claude-code             # apply it
```

This adds to `~/.claude/settings.json` a `SessionStart` and `UserPromptSubmit`
hook running `stalewatch hook`, and a `statusLine` running `stalewatch
statusline` (`fsev 5.1MB ok`, `fsev 1.2GB high`, `fsev 5.1MB stale`). The hook
is silent unless something new applies, such as: this session started before
the last restart and is `confirmed deaf` or `expected deaf` (Claude Code's
native build is a Bun executable), an alert is active, or the daemon is down.
It never fails a prompt. Setup keeps every other setting, writes a backup
first, refuses malformed JSON and will not replace another tool's status line
without `--force`. `--remove` takes the entries out.

What it looks like (a mock-up, not a capture). The status line sits at the
bottom of every Claude Code tab, and the last word changes (`ok`, `high`,
`stale`):

<img src="docs/img/claude-code.svg" width="860" alt="Mock-up of a Claude Code session. The stalewatch status line reads fsev 8.5MB stale, and Claude runs stalewatch stale to find a Vite server that went deaf.">

The hook never prints anything you see. It hands Claude a note, once per
session, when there's something worth knowing. This is the real text for a tab
that was open before a restart:

```
stalewatch: fseventsd (the macOS file-event daemon) restarted at 2026-12-16
10:32 CST (restart not caused by stalewatch: macOS, a crash or someone else).
This Claude Code session (pid 41877) started earlier, at 2026-12-15 12:56 CST.
It has a file-watcher thread but fseventsd's client list shows no stream for
it, so this session's own file watchers, and any dev servers, watch-mode
builds, test watchers or language servers started before the restart, are
expected to receive no file events while reporting no error. Restart those if
the task depends on them; `stalewatch stale` lists them by terminal and
worktree. Outside edits to this session's settings may not be picked up until
the user restarts this tab.
```

`stalewatch hook --explain` shows what the hook would say in the current tab.

## Security and privacy

stalewatch runs as you, never as root. The only privilege it can use is
optional: one sudoers line allowing exactly `/usr/bin/killall fseventsd`. The
daemon runs `/usr/bin/sample` on some of your own processes to look for
watcher threads (briefly suspending them; see [docs/EVIDENCE.md](docs/EVIDENCE.md)),
and runs service commands only if you declare them. Everything stays on your
Mac; stalewatch makes no network connections. It stores `fseventsd`'s state
and, for tracked processes, command lines, working directories, worktrees and
terminals, plus directory-level churn counts (no file names below those
directories, never file contents), pruned after 30 days. Details, paths and
how to report a vulnerability: [SECURITY.md](SECURITY.md).

## Help test other macOS versions

Only macOS 14.6 has been measured, which is a thin evidence base. If you're on
another version, run this from the repository root:

```
python3 compat/run.py            # asks before restarting fseventsd
python3 compat/run.py --check    # only checks the watchers start; restarts nothing
```

It needs `python3` (Xcode Command Line Tools); node, bun, deno, uv, go and a C
compiler are each optional. It starts one small watcher per runtime and library
on its own temporary directory, asks you to type `yes`, runs `sudo killall
fseventsd` (`--no-restart` waits for you to do it), checks which watchers still
hear changes 5 s, 30 s and 90 s later, and cleans up. JavaScript libraries go
into `~/Library/Caches/stalewatch-compat`, never globally.

It writes one file, `compat/results/macos-<version>-<build>-<arch>-<time>.json`
(no user names or home paths). Open a pull request adding that file (or attach
it to an issue); `python3 compat/table.py` regenerates
[docs/COMPATIBILITY.md](docs/COMPATIBILITY.md) from all results.
`sh compat/native_repro.sh` is the minimal version: three C FSEvents streams
that differ only in where they are scheduled.

## How you can help

- **Catch the growth in the act.** If your `fseventsd` is already huge,
  install stalewatch before you restart it, let it run, and open an issue with
  the output of `stalewatch leak` and `stalewatch history`. One Mac cannot
  produce this on demand.
- **Run the harness on another Mac.** macOS 15 and later especially, or an
  Intel Mac. Run it as described [above](#help-test-other-macos-versions) and
  send the results file.
- **Test watchers that aren't covered yet.** Deno, watchman, fswatch and Go
  programs that use FSEvents through cgo have harness entries but no measured
  runs. Rust `notify` and editors (VS Code, JetBrains) have none. A watcher is a
  small program in `compat/watchers/` that takes a directory and a log path,
  writes `READY` to the log once it watches and a line with the file name for
  every event, plus an entry in `WATCHERS` and `watcher_argv` in
  `compat/run.py`.
- **Fix it upstream.** In the small C reproduction (`compat/native_repro.sh`)
  the only difference is where the FSEvents stream is scheduled. A stream on a
  secondary thread's run loop goes deaf. One on a dispatch queue or the main
  run loop survives. So the deafness looks fixable in the runtimes themselves.
- **Count distinct new paths.** Churn counts creation events. Counting distinct
  new paths instead would let `stalewatch leak` tell a million new files from
  one file created a million times.
- **Packaging.** A Homebrew tap, and signed, notarized release binaries.

## Why stalewatch (and when to use something else)

If all you want is `fseventsd` restarted when it gets big, the tools below do
that with less machinery. And if the growth takes weeks to matter for you,
rebooting once a month also works.

stalewatch is for when you keep many long-running watchers, dev servers or
agent sessions open and need to know what a restart broke. Or when you want
data on what `fseventsd` is doing before and after a restart.

Other tools for a runaway `fseventsd`, mostly by restarting it:

- [Hixie/contraptions `fseventsd-watchdog`](https://github.com/Hixie/contraptions/tree/main/fseventsd-watchdog):
  restarts `fseventsd` when it logs a warning that comes before the growth,
  with its author's analysis of the cause.
- [talkstream/fseventsd-runaway](https://github.com/talkstream/fseventsd-runaway):
  a write-up, a read-only check script, a restart script that saves evidence
  first, and a Claude Code plugin.
- [RuslanTar/fseventsd-guard](https://github.com/RuslanTar/fseventsd-guard): a
  LaunchAgent with a root helper that restarts a runaway `fseventsd`, waiting
  for test runs and handling Docker.
- [dsifry/fseventsd-watchdog](https://github.com/dsifry/fseventsd-watchdog): a
  background watchdog that restarts `fseventsd` on "event table has grown too
  large" or excessive size.
- [MrTin/omp-bad-fseventsd](https://github.com/MrTin/omp-bad-fseventsd): an
  extension for the omp coding agent that warns about a runaway `fseventsd` and
  restarts it after you confirm.
- [arpwal/leftovers](https://github.com/arpwal/leftovers): a menu-bar app that
  cleans up leftover processes, including an `fseventsd` watchdog.

## Uninstall

```
stalewatch setup claude-code --remove   # if you set it up
stalewatch uninstall-helper             # if you installed it
stalewatch uninstall                    # LaunchAgent and binary copy; keeps data
stalewatch uninstall --purge            # also deletes database, config, logs, hook state
```

Run the first two before `uninstall`, because it removes the binary copy they
need.

## Contributing

`make` builds `./bin/stalewatch`. `make check` runs gofmt, go vet and the
tests. Read [CONTRIBUTING.md](CONTRIBUTING.md) before sending a change.

## License

MIT; see [LICENSE](LICENSE).
