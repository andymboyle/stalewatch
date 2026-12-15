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

The only cure is restarting `fseventsd`. But after a restart, node and bun file
watchers that were already running go permanently deaf: the process stays
alive, receives no more events and reports no error (confirmed by test on
macOS 14). Dev servers stop reloading, language servers miss edits, Claude
Code sessions stop seeing outside changes, and nothing tells you.

## What stalewatch does

- Records `fseventsd`'s pid, start time and memory footprint, and its own state
  records from the unified log, notably `string_table_count`, which grows ahead
  of the memory leak and so works as an early warning.
- Detects every `fseventsd` restart, whoever caused it (you, stalewatch, macOS).
- Tracks your watcher-holding processes (node, bun, deno, vite, tsserver,
  editors' helpers, Claude Code and others; configurable) with their terminal
  and git worktree, and lists the ones that started before the current
  `fseventsd` as possibly stale, grouped so you can walk tab by tab.
- Runs delivery probes: it opens a fresh FSEvents stream and keeps one
  long-lived stream open, writes a file, and checks both get the event.
- Notifies you (macOS notifications) when memory, the string table or probe
  failures cross thresholds, or when `fseventsd` restarts.
- Restarts `fseventsd` on request (`stalewatch restart`) or, if you opt in,
  automatically.
- Optional Claude Code integration: a hook that tells a session when it is
  affected, and a status line.

What it does not do:

- It does not prevent or fix the leak. It makes restarts visible and
  coordinated.
- "Possibly stale" is an inference: the process started before the current
  `fseventsd` and is the kind of process that usually holds a watcher. It does
  not prove that the process has a watcher, or that its watcher is deaf (some
  watchers recover; polling watchers are not affected).
- It does not restart your dev servers or sessions for you.

## Requirements

- macOS on Apple Silicon or Intel. Tested on macOS 14 only; the release build
  targets macOS 14.0 as its minimum. Other versions are untested (see
  "Help test other macOS versions").
- To build from source: Go (the version in `go.mod`) and the Xcode Command Line
  Tools (`xcode-select --install`), because one file uses CoreServices via cgo.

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
```

## Commands

Samples below follow the real output format; they are shortened, some values
are illustrative, and paths and names are changed.

`stalewatch doctor [--json]` - read-only self-check, one line per check with
the fix. Exit 0 when nothing failed, 1 otherwise.

```
pass  macOS            macOS 14.6 (tested)
pass  daemon installed ~/Library/LaunchAgents/dev.stalewatch.daemon.plist runs ~/.local/bin/stalewatch
pass  database         ~/Library/Application Support/stalewatch/stalewatch.db readable, schema current
pass  daemon fresh     last poll 17s ago
pass  fseventsd        pid 65672, memory footprint 5.1 MiB (read with top)
warn  state log        log readable (last query 52s ago), but no fseventsd state record seen yet; they appear irregularly
pass  delivery probe   last probe 17s ago delivered in 11 ms
pass  auto-restart     off (default); sudoers helper not installed (optional: stalewatch install-helper)
pass  Claude Code      not set up (optional: stalewatch setup claude-code)
pass  config           ~/.config/stalewatch/config.json is valid
```

`stalewatch status [--json] [--pid N]` - `fseventsd` health and a verdict.
Exit 0 ok, 1 possibly stale or an alert, 2 error. `--pid N` asks whether
process N is possibly affected.

```
fseventsd   pid 65672, started 2026-12-15 17:49:47 (up 56s)
memory      5.1 MiB footprint (0 B compressed), sampled 1m ago
state log   string_table_count 23476940, num_clients 248 at 2026-12-13 13:17:47 (2d04h ago, previous instance pid 312)
probes      fresh ok 17ms 5m ago (last success 5m ago); canary ok 34ms 5m ago (last success 5m ago)
daemon      pid 17120, last poll 17s ago (fresh)
processes   12 tracked alive, 4 possibly stale (started before fseventsd; run `stalewatch stale`)
verdict     possibly_stale (exit 1)
```

`stalewatch stale [--json]` - tracked processes that started before the
current `fseventsd`, grouped by terminal and git worktree.

```
fseventsd pid 65672 started 2026-12-15 17:49:47. 4 possibly stale tracked processes.

[tty ttys004] ~/src/project
   51234  node           age 3h10m   node ~/src/project/node_modules/.bin/vite --port 5173
```

`stalewatch clients [--json]` - the latest FSEvents client dump `fseventsd`
logged (who is watching what, and how many events are queued).

```
    PID  NAME                      QUEUED       MAX      ALLOC EXCL  PATHS
   6193  Finder                        15       460    2.4 KiB    0  ~/Library/Containers
```

`stalewatch history [--json] [--hours N]` - observed restarts with their
cause, and the memory and `string_table_count` series.

```
  pid 65107   started 2026-12-15 16:48:33  ...  RESTART, source manual: stalewatch restart
  pid 80936   started 2026-12-15 17:44:50  ...  RESTART, source external
```

`stalewatch restart` - asks for confirmation, runs `sudo killall fseventsd`
(sudo prompts unless the helper is installed), waits for the new instance and
prints what to restart.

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

## Claude Code integration

```
stalewatch setup claude-code --dry-run   # show the change as a diff
stalewatch setup claude-code             # apply it
```

This adds to `~/.claude/settings.json`:

- `SessionStart` and `UserPromptSubmit` hooks running `stalewatch hook`
  (timeout 5 s). The hook is silent unless something new applies, and then adds
  one factual note to Claude's context: this session started before the last
  `fseventsd` restart, an alert is active, the daemon is down, or the config is
  invalid. Each note is said once per session per occurrence. It never fails a
  prompt: errors go to a log and the hook prints nothing.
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
terminals. Data older than 30 days (configurable) is pruned. Details and paths
are in [SECURITY.md](SECURITY.md).

## Limitations

- Tested on macOS 14 only, on Apple Silicon.
- "Possibly stale" is an inference from start times, not a measurement of each
  process's watcher. The delivery probes measure stalewatch's own streams.
- `fseventsd` writes its state records to the unified log irregularly, so
  `string_table_count` can be hours old.
- Reading `fseventsd` memory uses `top`, which costs about 0.75 s of CPU per
  sample; reading the log costs 1-2 s of CPU per query. Both run on slower
  intervals than the main 30 s poll.
- Only processes of the current user are tracked.

## Relation to restart-only watchdogs

<!-- OWNER: name two existing restart-only fseventsd watchdog projects here, neutrally. They could not be verified while writing this. -->
Existing scripts and LaunchAgents restart `fseventsd` when it crosses a memory
threshold. stalewatch is complementary: it can do that too, but its main job is
the part they leave out, which is recording what happened and telling you which
running processes were affected by the restart.

## Help test other macOS versions

Only macOS 14 has been tested. If you run another version, the compatibility
harness in `compat/` checks whether this machine shows the same behaviour
(log record format, `top` output, whether running watchers go deaf after a
restart). Run:

```
<!-- PLACEHOLDER: exact compat harness command, to be filled in when compat/ is merged -->
```

and open an issue with the result and your macOS version.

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
