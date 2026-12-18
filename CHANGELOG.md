# Changelog

What changed in each release, newest first.

## 0.1.1 (2026-12-18)

- **CI now runs a linter.** golangci-lint 2.16 runs on every push, after the
  tests. `make lint` runs it locally, and the rules are in `.golangci.yml`.
- **Three failed writes are no longer silent.** An error closing the restart
  marker file or the service outcome file is now returned by the command, and
  an error closing the daemon's database is logged. The linter found all three.

## 0.1.0 (2026-12-18)

- **Tracks `fseventsd`'s memory and restarts.** By default the daemon checks
  the `fseventsd` pid every 30 s, reads its footprint from `top` every 2
  minutes and its state records from the unified log every 5 minutes. It
  records every restart and what caused it.
- **Notifies you when `fseventsd` is in trouble.** Default thresholds: 1 GiB of
  memory footprint, 1,000,000 string table entries, or 3 delivery probe
  failures in a row. A restart also notifies.
- **Lists the processes a restart left deaf.** `stalewatch stale` groups
  processes that started before the current `fseventsd` by terminal and git
  worktree. Each gets one of five evidence levels: `no watcher`, `alive`,
  `confirmed deaf`, `expected deaf` or `unknown`.
- **Backs every runtime verdict with harness results.** `compat/run.py`
  measured 20 watchers in 3 runs on macOS 14.6. 11 went deaf, 6 survived and 3
  were not measured. `docs/COMPATIBILITY.md` is generated from those results.
- **Finds watcher threads cheaply, and samples only when it has to.** A
  libproc thread listing takes microseconds per process. `sample` costs
  1.3-1.7 s wall and 0.1-0.2 s CPU per process, capped at 4 per poll and 40 per
  hour.
- **Restarts a dev server when `fseventsd` restarts.** `stalewatch run --
  <command>` polls once a second, waits 2 s to settle, sends SIGTERM and then
  SIGKILL after 10 s. No daemon or config needed.
- **Can restart `fseventsd` for you.** `stalewatch restart` runs `sudo killall
  fseventsd` and lists what to restart. One sudoers line removes the password
  prompt.
- **Auto-restart is off by default.** When enabled it fires at a 4 GiB
  footprint, at most once per 6 hours, defers up to 30 minutes for a busy
  machine, and goes at once at 8 GiB.
- **Attributes file churn to directories.** The daemon stores per-directory
  counts every 5 minutes. `stalewatch churn` shows the top 10 over the last
  24 h by default.
- **Tests one hypothesis about the memory growth.** `stalewatch leak` needs at
  least 24 clean hourly intervals and 64 MiB of growth before it gives a
  verdict. On the one measured Mac it says "not enough data yet".
- **Integrates with Claude Code.** A hook tells a session when it started
  before the last restart, and a status line shows `fsev 5.1MB ok`. The hook
  never fails a prompt.
- **Runs as you and stays on your Mac.** No root, no network connections. Data
  is pruned after 30 days.
- **Builds from source only.** Go 1.26 or newer and the Xcode Command Line
  Tools. Targets macOS 14.0, tested on macOS 14.6.
