# DRAFT, not posted: libuv issue

Target: https://github.com/libuv/libuv/issues/new

Searched first (2026-12-15): no libuv issue covers FSEvents streams not
recovering after an fseventsd restart. Related but different:
https://github.com/libuv/libuv/pull/5296 ("darwin: preserve fsevents watch
continuity", open) is about events lost while libuv rebuilds its stream on
watcher add/remove, not about fseventsd restarts.

---

## Title

macOS: fs_event handles stop receiving events permanently after fseventsd restarts (stream scheduled on a secondary thread's run loop)

## Version

- libuv as bundled in node v24.3.0 (also seen through Bun 1.4.4, see below)
- macOS 14.6 (23G80), arm64 (Apple M3 Max)

## What happens

After `fseventsd` restarts (`sudo killall fseventsd`; macOS also restarts it on
its own, e.g. after it is killed for memory), every `uv_fs_event_t` that was
started before the restart stops receiving events, permanently. The process keeps
running, no error is reported to the callback, and nothing is delivered for any
later change. A handle started after the restart works.

In node this is `fs.watch()`, recursive or not (libuv uses FSEvents for
directory watches), and everything built on it (chokidar 4+, `tsc --watch` on
TypeScript 5.9, the Vite dev server in our measurement). Each went deaf in
every run (two or three runs each): 5 s, 30 s and 90 s after the restart, a
newly created file in the watched directory was not reported within 10 s.

## Minimal native reproduction (no libuv involved)

`fsevents_native.c` (about 100 lines, attached / linked) creates one FSEvents
stream with identical parameters in every variant: `FSEventStreamCreate` with
`kFSEventStreamCreateFlagFileEvents | kFSEventStreamCreateFlagNoDefer` and
`kFSEventStreamEventIdSinceNow`. Only where the stream is scheduled differs.
One command runs all of it (it asks before restarting fseventsd):

```
sh compat/native_repro.sh
```

(`sh compat/native_repro.sh --no-restart` does everything except the restart.)

Results on macOS 14.6 (23G80, arm64), a new file created 5 s, 30 s and 90 s
after the restart (dispatch and main run loop: three runs; dispatch with the
main thread asleep and secondary-thread run loop: one harness run each, plus
one later hand run of three variants with the same binary; every run gave the
same answer):

| variant | scheduling | before | after +5 s / +30 s / +90 s |
|---|---|---|---|
| dispatch | `FSEventStreamSetDispatchQueue`, main thread in `dispatch_main()` | heard | heard / heard / heard |
| dispatch, main asleep | same, main thread never services the main queue | heard | heard / heard / heard |
| main run loop | `FSEventStreamScheduleWithRunLoop` on the main thread's run loop (latency 0.05) | heard | heard / heard / heard |
| secondary-thread run loop | `FSEventStreamScheduleWithRunLoop` on a `pthread_create`d thread's run loop running `CFRunLoopRun()`, main thread only sleeps (latency 0.05) | heard | not heard / not heard / not heard |

The last variant is the shape of `src/unix/fsevents.c`: one stream (latency
0.05, `NoDefer | FileEvents`) scheduled with `FSEventStreamScheduleWithRunLoop`
on the run loop of a thread libuv starts, while the main thread runs the libuv
loop and never a CFRunLoop.

One more observed difference: right after the restart, the surviving streams
receive an event with flags `0x5` (`MustScanSubDirs | KernelDropped`). The
secondary-thread stream does not receive even that; its callback is never called
again. In the hand run, each log after the restart read: dispatch (main asleep)
and main run loop: one `0x5` event, then the new file (`0x18100`);
secondary-thread run loop: nothing after the pre-restart file.

## Expected

A stream (and so an `fs_event` handle) keeps delivering events after fseventsd
restarts, or at least reports an error so the caller can re-create it.

## Suggested fix direction (a suggestion, not tested in libuv)

Schedule the stream with `FSEventStreamSetDispatchQueue` on a private serial
queue instead of `FSEventStreamScheduleWithRunLoop` on libuv's own thread. That
is the configuration that survived every restart above, including when the main
thread never services the main queue, which matches a process whose main thread
runs the libuv loop. It also removes the need for the dedicated CFRunLoop
thread. Callbacks would then arrive on a dispatch queue thread, so they would
have to be handed to the loop the same way the run-loop thread hands them over
now.

Hypothesis, not verified: the FSEvents client library notices the server's death
and re-registers its streams through a mechanism serviced by the main run loop
or by the stream's dispatch queue, so a stream whose only run loop belongs to a
secondary thread is never re-registered. If that is right, detecting the
restart from outside and re-creating the stream would also work (Bun's issue
below reports that creating another watcher, which makes Bun rebuild its shared
stream, brings events back), but it would lose the events in between.

## Related reports

- Bun: https://github.com/oven-sh/bun/issues/49665 "fs.watch on macOS goes
  silent forever after fseventsd restarts" (open); it also notes that a Swift
  FSEventStream keeps working and receives `MustScanSubDirs|KernelDropped`.
- watchman: https://github.com/meta/watchman/pull/1382 "Replace an fsevents
  stream that stops delivering events" (open), describing existing streams going
  silent after fseventsd crashes and is restarted by launchd.

## Caveats

Measured on one Mac, one macOS version (14.6), three runs. "Permanently" means
for at least 90 s after the restart in these runs; whether a deaf stream
recovers later was not measured. Full method and per-runtime results:
docs/COMPATIBILITY.md in the repository the reproduction comes from.
