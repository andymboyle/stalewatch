# DRAFT, not posted: comment on oven-sh/bun#49665

Target: https://github.com/oven-sh/bun/issues/49665 ("fs.watch on macOS goes
silent forever after fseventsd restarts", open, checked 2026-12-15).

---

Reproduced on Bun 1.4.4, macOS 14.6 (23G80), arm64, with `sudo killall
fseventsd`: `fs.watch(dir)` and `fs.watch(dir, { recursive: true })` both heard a
change before the restart and nothing at 5 s, 30 s and 90 s after it (three runs
for recursive, two for non-recursive), with no error. A Go fsnotify (kqueue)
watcher and `fs.watchFile` (polling) next to them kept working.

A plain C reproduction suggests the deciding factor is where the FSEvents stream
is scheduled, not FSEvents itself. With identical stream flags (`FileEvents |
NoDefer`, `SinceNow`), a stream delivered on a dispatch queue survived (also with
the main thread never servicing the main queue), a stream on the main thread's
CFRunLoop survived, and a stream on a secondary thread's CFRunLoop, with the main
thread asleep, went deaf and did not even receive the `MustScanSubDirs |
KernelDropped` (0x5) event that the surviving streams got right after the
restart. That matches what this issue reports for the Swift stream.

I have not checked Bun's source to confirm which of these shapes its watcher
uses; if it schedules the stream on its own thread's run loop, moving it to
`FSEventStreamSetDispatchQueue` may be worth trying. The reproduction (one
command, asks before restarting fseventsd) and the full table are in
`compat/native_repro.sh` and `docs/COMPATIBILITY.md` of the repository linked
below; the same shape is reported to libuv separately (draft, link when posted).
