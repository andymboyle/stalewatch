# Security

## The one privileged thing

stalewatch runs as you, never as root. There is no root daemon, no setuid
binary and no privileged helper process. The only privilege it can use is
optional and is one sudoers line, installed only if you run
`stalewatch install-helper`:

```
<your user> ALL=(root) NOPASSWD: /usr/bin/killall fseventsd
```

It lives in `/etc/sudoers.d/stalewatch` (mode 0440, owner root:wheel). It lets
your user run exactly `/usr/bin/killall fseventsd` as root without a password,
and nothing else: no other command, no other arguments. stalewatch uses it for
`stalewatch restart` and, only if you turn on `auto_restart.enabled` in the
config, for the daemon's unattended restart. Killing fseventsd is safe in the
sense that launchd restarts it immediately, but it does make already-running
file watchers go deaf (that is the problem stalewatch exists to track), which
is why auto-restart is off by default.

How it is installed: `install-helper` prints the rule, asks you to confirm,
checks it with `visudo -cf`, then runs `sudo install` (sudo asks for your
password itself; stalewatch never reads, stores or passes a password and never
uses `sudo -S`). It then checks the rule with `sudo -n -l`, which lists rather
than runs the command.

Why not a root daemon: a root process that parses logs and process tables is a
much larger attack surface than one fixed sudoers rule that a person can read
in one line.

Inspect it:

```
sudo cat /etc/sudoers.d/stalewatch
sudo -n -l /usr/bin/killall fseventsd     # succeeds only if the rule is active
```

Remove it: `stalewatch uninstall-helper`, or `sudo rm /etc/sudoers.d/stalewatch`.

## The daemon samples your processes

To tell whether a process has an FSEvents watcher thread (see
[docs/EVIDENCE.md](docs/EVIDENCE.md)), the daemon reads thread lists of your
own processes through libproc and, for processes where that finds no named
watcher thread (node, for example), runs `/usr/bin/sample <pid> 1` on them at
nice 20. `sample` needs
no root and works only on processes of your own user; it suspends the target
briefly while it reads its stacks. Only processes on a runtime expected to go
deaf that started before the current fseventsd are sampled, at most 4 per poll
and 40 per hour. The sample report is written to a temporary file in `TMPDIR`
and deleted at once; only derived fields are stored (see below). Turn it off
with `"watcher_evidence": {"enabled": false}`.

## Commands you run or declare

`stalewatch run -- <command> [args...]` starts the command you give it as its
own child, directly (no shell), with your environment and your terminal, and
starts it again after each fseventsd restart. It runs nothing else.

If you declare `services` in the config, stalewatch runs their `restart` and
`verify` commands: after `stalewatch restart --bounce`, on `stalewatch services
bounce`, and after an automatic restart only if `auto_restart.bounce_services`
is true (off by default). They are your commands, run as you (stalewatch refuses
to run them as root) through `/bin/sh -c`, in the service's `dir` (default your
home directory), with a fixed minimal environment (`HOME`, `USER`, `LOGNAME`,
`SHELL=/bin/sh`, a standard `PATH`, `TMPDIR`, `LANG`, `STALEWATCH_SERVICE`,
`STALEWATCH_BOUNCE`); nothing from the daemon's or your terminal's environment
is passed on. Each command has a timeout (default 60 s). Anyone who can edit
`~/.config/stalewatch/config.json` can therefore make stalewatch run a command
as you, which is no more than they could already do with your shell startup
files; keep the file writable only by you. `stalewatch services check`
validates the declarations without running anything. No services are declared
by default.

`stalewatch setup claude-code` edits `~/.claude/settings.json` (adding hook
and status line entries that run `stalewatch`), after writing a timestamped
backup next to it; `--dry-run` shows the change first.

## The compatibility harness restarts fseventsd

`python3 compat/run.py` (a separate script, not part of the daemon) runs `sudo
killall fseventsd` once, after printing what it is about to do and asking you to
type `yes`; sudo asks for your password itself. `--no-restart` makes it wait for
you to restart fseventsd yourself instead. It installs its JavaScript test
libraries into a cache directory (default `~/Library/Caches/stalewatch-compat`),
never globally, and its results file contains no user names or home paths.
`compat/native_repro.sh` likewise asks before running `sudo killall fseventsd`.

## What data is stored, and where

Everything stays on your Mac. stalewatch makes no network connections.

| Path | Contents |
| --- | --- |
| `~/Library/Application Support/stalewatch/stalewatch.db` | SQLite database, see below |
| `~/Library/Application Support/stalewatch/hook-state/` | which notes the Claude Code hook already said, per session |
| `~/Library/Application Support/stalewatch/probe/` | small scratch files written by the delivery probe |
| `~/Library/Application Support/stalewatch/restart-requests.jsonl`, `service-outcomes.jsonl` | records handed from the CLI to the daemon (restart requests, service bounce outcomes) |
| `~/Library/Application Support/stalewatch/daemon.lock` | the daemon's single-instance lock |
| `~/.config/stalewatch/config.json` | settings |
| `~/Library/Logs/stalewatch/` | JSON logs of the daemon, hook and status line |

The database holds:

- fseventsd: pids, start times, memory samples, restarts and their source,
  "event table has grown too large" warnings, and state records and client
  lists copied from the unified log (these include the paths FSEvents clients
  watch, for every process on the Mac that watches files, and those processes'
  pids and names);
- your tracked processes: pid, start time, name, command line (truncated to
  `max_cmdline_chars`, default 300), working directory, git worktree root and
  terminal (tty);
- watcher evidence per tracked process: whether a watcher thread was found and
  how (thread listing or `sample`), the thread ids, the time and cost of the
  check, any `sample` error message, and CPU-time baselines of the watcher
  threads;
- delivery probe results and the canary streams stalewatch opened;
- alerts sent;
- churn counts (see below);
- service bounce outcomes (exit status and the last part of each command's
  output).

Churn attribution (`churn.enabled`, on by default) watches the configured roots
(default your home directory, excluding `~/Library` and `~/.Trash`) with one
FSEvents stream. It stores, per 5-minute interval, directory paths (the bucket,
such as a git worktree or a top-level directory under a root, and the name of a
heavy subtree such as `node_modules` or `.git`) with counts of paths created,
removed, renamed and modified. It does not store individual file names below
those directories and never reads file contents. Turn it off with
`"churn": {"enabled": false}`.

Records older than `retention_days` (default 30) are pruned. Command lines can
contain secrets if you pass secrets as command-line arguments. Files are created
with mode 0644 in directories with mode 0755, so they are protected only by
your home directory's permissions.

`stalewatch uninstall --purge` deletes all of the above except the sudoers
line and the Claude Code settings entries (remove those with `stalewatch
uninstall-helper` and `stalewatch setup claude-code --remove`).

## Reporting a vulnerability

Open an issue at https://github.com/andymboyle/stalewatch/issues . Leave out
anything that would let someone else exploit the problem before it is fixed,
and say so in the issue if there are details you would rather share privately.
