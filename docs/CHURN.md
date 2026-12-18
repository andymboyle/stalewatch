# Churn attribution

`stalewatch churn` shows which git worktrees and directories send `fseventsd`
the most file events. The daemon keeps one FSEvents stream open over the
configured roots (default your home directory, minus `~/Library` and
`~/.Trash`), and every 5 minutes stores how many paths each directory created,
removed, renamed and modified.

Whether churn relates to `fseventsd`'s memory growth is not known; see
[LEAK.md](LEAK.md). The report shows `fseventsd`'s memory and
`string_table_count` over the same window as correlation only: stalewatch sees
what was sent to `fseventsd`, not what it keeps.

## Sample

```
churn since 2026-12-17 11:07:06 (1d00h window)
coverage    273 intervals, 23h55m observed, 376334 events (0 excluded)
            LOWER BOUND in 24 intervals: events were lost, so counts are a lower bound (queue dropped 0, FSEvents must-scan/dropped 367 in watched paths; user-dropped 1, kernel-dropped 0)
total       98965 new paths, 82986 removed, 111677 renamed, 108297 modified

 new paths  share  bucket (subtree breakdown)
     15623  15.8%  ~/Code/myapp [worktree]
                   .git +15246/-10121, (other) +377/-152
     13719  13.9%  ~/go [dir]
                   (other) +13567/-1, build +67/-0, coverage +60/-0, dist +25/-0
     13351  13.5%  ~/Code [dir]
                   (other) +13347/-0, dist +4/-0
      8397   8.5%  ~/.cache [dir]
                   .cache +8397/-8799
      7685   7.8%  ~/.npm [dir]
                   tmp +5344/-0, (other) +2341/-1618
                   ... and 57 more buckets (--top N)

fseventsd pid 29420 over the same window (correlation, not proof: these are fseventsd's own numbers over the same window; stalewatch cannot see which paths fseventsd retains):
  memory footprint      7.2 MiB -> 8.3 MiB
  string_table_count    no state records from the current instance in this window

note: 6 git worktrees or clones were created in this window.
```

## Attribution

Each path is assigned to a bucket: the git worktree root it sits in or, outside
any worktree, the top-level directory under its watch root. Within a bucket,
the first path component that names a heavy subtree (`node_modules`, `.git`,
`dist` and so on) is counted separately; everything else goes to `(other)`.

## How exact the counts are

Each interval keeps its total of new paths in a counter of its own, apart from
the per-directory breakdown, so the total stays exact however many directories
a burst touches. The breakdown is capped at `churn.max_buckets` directories per
interval; past the cap, new directories are counted under an `(other)` bucket
and the interval is reported as `truncated` (attribution coarser, totals still
exact).

Counts become a lower bound only when events were really lost: stalewatch's
own queue was full, or FSEvents flagged an event "must scan subdirectories",
"user dropped" or "kernel dropped" for a path that covers the watched,
non-excluded tree (FSEvents then coalesced or dropped the per-file events under
it). Such intervals are reported as `LOWER BOUND`. Loss flags on paths inside
an excluded directory such as `~/Library` are counted
(`must_scan_ignored_events` in `--json`) but do not make an interval a lower
bound. Intervals stored by older versions keep the `overflowed` flag they were
stored with.

## Configuration

Under `churn` in `config.json`: `enabled` (default true), `roots` (default
`["~"]`), `exclude` (default `~/Library` and `~/.Trash`), `heavy_subtrees`
(directory names counted separately), `interval_seconds` (default 300),
`max_buckets` (default 2000 directories per interval) and `queue_size`
(default 65536 events). `"churn": {"enabled": false}` turns it off.

## Cost

Measured with default settings on a busy machine (load average around 20): the
daemon process used 0.51 s of CPU in its first 16 minutes with the churn stream
open, and about 21 MB resident memory. The larger cost of the daemon is the
`log` and `top` subprocesses it runs with or without churn (about 0.75 s of CPU
per `top` sample and 1-2 s per log query, on slower intervals than the 30 s
poll).

## Privacy

Churn stores directory paths (buckets and heavy subtree names) with counts. It
does not store individual file names below those directories and never reads
file contents. See [SECURITY.md](../SECURITY.md).
