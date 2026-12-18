# fseventsd's memory growth, and `stalewatch leak`

## What is known

- `fseventsd` can grow to tens of GB. One observed case: about 25 GB after 42
  days of uptime on macOS 14.6, on a 36 GB Mac. At the end of that instance's
  life its `string_table_count` (a figure `fseventsd` writes to the unified log
  in its own state records) was over 23 million; early in the same instance it
  had been in the low thousands.
- Restarting `fseventsd` clears it, and deafens already-running watchers in
  several runtimes ([COMPATIBILITY.md](COMPATIBILITY.md)).

## What is not known

The cause. In two days of observation on one machine, hours with over a
million file creations (as counted by stalewatch's churn stream) produced
almost no memory growth, so simple file churn does not explain it. The working
guess, unverified, is a failure that starts late in an instance's life, after
which paths accumulate. Nothing in this repository establishes it.

## What `stalewatch leak` tests

`stalewatch leak [--json] [--since D]` tests, from stalewatch's own data, one
hypothesis:

> fseventsd's memory footprint and string table grow with the number of new
> paths created, not with the number of watchers.

Under the working guess above, that relation would hold only once an instance
has started to grow, so the command needs data from an instance that grows.
Until then it reports "not enough data yet", which is what it reports today.
Default window 7 days (`--since 7d` or `48h`). Exit 0.

### Method

Within each `fseventsd` instance (never across a restart, which resets memory),
time is cut into hourly intervals between memory samples (one hour holds about
30 samples and 12 churn intervals: long enough to rise above `top`'s jitter,
short enough to give many points per instance), and, separately, into
intervals between consecutive `fseventsd` state records for
`string_table_count`. Each interval gets the new paths churn counted (a churn
interval cut by an edge counts in proportion), the growth, and the average
client count where a state record falls in it. A least-squares line of growth
against new paths gives bytes (or string-table entries) per new path and its
R²; the same against client-hours is the competing explanation. Intervals that
contain an `fseventsd` restart (or are cut short by one), daemon downtime
(memory samples over 15 minutes apart), a churn gap, or less than 90% churn
coverage are dropped and counted by reason.

Lower-bound intervals: an otherwise clean interval that overlaps a churn
interval whose counts are a lower bound (see [CHURN.md](CHURN.md)) is neither
dropped nor fitted. Those are usually the busiest hours, so they are listed
beside the fit with their minimum new-path count, their growth, and the fit's
prediction at that minimum. They stay out of the fit because a least-squares
line needs exact x values; feeding it minimums would make busy hours look like
more growth per path. The comparison is one-sided: with a positive slope the
prediction at a minimum is itself a minimum, so an hour that grew less than it
grew less than the fit says whatever its true count (conclusive), while an
hour that grew more may simply have had more paths (not conclusive). With a
zero or negative slope the reverse holds. The report says which side applies.

The `instance` line gives the current instance's uptime, its footprint growth
since its first sample and that growth per day, so it is plain whether it is
growing at all right now.

### Verdicts

Per measure, then combined (two measures that disagree give "not enough data
yet"):

| verdict | rule |
|---|---|
| not enough data yet | footprint: under 24 kept intervals, new paths per interval with a standard deviation under 5000, or under 64 MiB total growth; string table: under 6 intervals, the same spread, or under 100000 entries of growth; or R² between 0.1 and 0.5; or client-hours fit within 0.1 R² of new paths |
| contradicts | enough data, and the slope is zero or negative or new paths explain under 10% of the variance (R² < 0.1) |
| supports | enough data, slope > 0, R² >= 0.5, and, when 6 or more intervals have a client count, new paths beat client-hours by at least 0.1 R² |

The thresholds are deliberately conservative. `--json` includes every interval
with its drop reason, lower-bound flag and prediction, the thresholds used, and
the current instance's numbers under `current_instance`.

### Sample

From the machine above, two days into an instance that was not growing:

```
hypothesis  fseventsd's memory footprint and string table grow with the number of new paths created, not with the number of watchers
window      since 2026-12-11 11:07:00 (7d00h); 7 fseventsd instances with memory samples
instance    fseventsd pid 29420 up 2d00h; footprint 4.6 MiB -> 8.3 MiB since its first sample (+3.8 MiB, +1.9 MiB per day)

footprint (memory footprint from top; hourly intervals between memory samples, within one fseventsd instance)
  intervals   40 exact covering 1d16h; 22 lower bound; 6 dropped (5 fseventsd_restart, 1 churn_not_recorded); 1 in progress
  new paths   117754 in exact intervals (standard deviation 7009 per interval)
  growth      +2.6 MiB in exact intervals
  vs paths    +4.9 bytes per new path, intercept +53.7 KiB per interval, R² 0.01 (n 40)
  vs clients  not compared: 0 kept intervals with a known client count (need 6)
  lower bnd   22 intervals (22h25m) not in the fit: >= 3547756 new paths, growth +2.7 MiB, fit predicts +17.6 MiB at those minimums; 6 grew more, 16 grew less
              the slope is positive, so the prediction at a minimum count is itself a minimum: growth below it is conclusive (grew less than the fit says, whatever the true count), growth above it is not (the true count may be higher)
              2026-12-17 08:56:42  >=  1404053 new paths  growth +384.0 KiB, fit +6.6 MiB
              2026-12-16 07:40:16  >=   953390 new paths  growth -16.0 KiB, fit +4.5 MiB
              ...
  result      NOT ENOUGH DATA YET
              missing: growth over kept intervals 2.6 MiB, need 64.0 MiB

string table (string_table_count from fseventsd's state records; intervals between consecutive state records, within one fseventsd instance)
  intervals   none yet
  result      NOT ENOUGH DATA YET
              missing: 0 of 6 kept intervals

verdict     NOT ENOUGH DATA YET
            Not enough data yet to support or contradict the hypothesis.
            when: about 39d09h more at the current rates, if the gaps and workload stay similar

limits
  - churn only sees the watched roots (default: your home directory minus ~/Library and ~/.Trash); fseventsd sees the whole volume, ...
  ...
```

The first `lower bnd` row is the observation behind "simple file churn does not
explain it": at least 1.4 million new paths in one hour, 384 KiB of growth.

### Limits

Also printed with every report: churn sees only the watched roots while
`fseventsd` sees the whole volume; churn counts creation events, not distinct
paths `fseventsd` has never seen; the footprint from `top` is coarse;
`string_table_count` and client counts arrive only when `fseventsd` logs a
state record, which cannot be requested; intervals with lower-bound new-path
counts are kept out of the fit and only their one-sided comparison with it is
evidence; and correlation is not proof. The command needs about a day of clean
hourly intervals inside a long-lived, growing instance; frequent restarts or
daemon downtime delay it.
