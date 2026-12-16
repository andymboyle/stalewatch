# DRAFT note: other affected projects and existing upstream issues

Checked 2026-12-15 by searching each project's GitHub issues for "fseventsd",
"killall fseventsd", "fseventsd restart", "FSEvents stops working" and similar.
Not posted anywhere.

Measured deaf after an fseventsd restart on macOS 14.6 (docs/COMPATIBILITY.md):
node `fs.watch` (nodejs/node, through libuv; no node issue found, and a node
issue would most likely be closed in favour of libuv, see the libuv draft);
chokidar 4+ (paulmillr/chokidar, built on `fs.watch`, so fixed by a libuv fix;
no issue found) and chokidar 3 through the `fsevents` module (fsevents/fsevents;
no restart issue found, but https://github.com/fsevents/fsevents/issues/414
reports the same silent failure, no events and no error, when fseventsd refuses
a stream, a different cause); @parcel/watcher (parcel-bundler/watcher, its own
FSEvents backend; no issue found); the Vite dev server (vitejs/vite; no issue
found; it goes deaf through its watcher dependency, so the fix belongs there);
`tsc --watch` on TypeScript 5.9 (microsoft/TypeScript, node's watch host, so
fixed by libuv; TypeScript 7's native watcher survived; no issue found); Bun
`fs.watch` (oven-sh/bun, https://github.com/oven-sh/bun/issues/49665 exists and
is open; see bun-49665-comment.md); Python watchdog (gorakhargosh/watchdog, its
FSEvents C extension; no issue found). That these libraries share the
secondary-thread run-loop shape is a hypothesis for all but libuv, not checked
against their source. Outside this list, watchman has an open fix,
https://github.com/meta/watchman/pull/1382, that replaces a stream once it stops
delivering events after fseventsd is restarted.
