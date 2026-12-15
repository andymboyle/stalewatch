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

## What data is stored, and where

Everything stays on your Mac. stalewatch makes no network connections.

| Path | Contents |
| --- | --- |
| `~/Library/Application Support/stalewatch/stalewatch.db` | SQLite database: fseventsd pids, start times and memory samples; fseventsd state records copied from the unified log (including the paths FSEvents clients watch); command lines (truncated to `max_cmdline_chars`, default 300), working directories, git worktree roots and terminals (ttys) of your tracked processes; probe results; alerts sent |
| `~/Library/Application Support/stalewatch/hook-state/` | which notes the Claude Code hook already said, per session |
| `~/Library/Application Support/stalewatch/probe/` | empty scratch files written by the delivery probe |
| `~/.config/stalewatch/config.json` | settings |
| `~/Library/Logs/stalewatch/` | JSON logs of the daemon, hook and status line |

Records older than `retention_days` (default 30) are pruned. Command lines can
contain secrets if you pass secrets as command-line arguments. Files are created
with mode 0644 in directories with mode 0755, so they are protected only by
your home directory's permissions.

`stalewatch uninstall --purge` deletes all of the above except the sudoers
line and the Claude Code settings entries (see the README).

## Reporting a vulnerability

<!-- OWNER: replace this line with a private contact (email or GitHub security advisories link). -->
Please report security issues privately to: **CONTACT TO BE FILLED IN BY THE OWNER**.
Do not open a public issue for a security problem.
