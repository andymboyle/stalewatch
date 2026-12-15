// fs_watch.mjs: one fs.watch watcher, run under node or bun (same script).
// Usage: <node|bun> fs_watch.mjs <dir> <log> [recursive|flat]
// "recursive" asks for fs.watch(dir, {recursive: true}) (FSEvents-backed in
// node/libuv on macOS); "flat" is a plain directory watch (libuv on macOS also
// uses FSEvents for any directory; kqueue only for single files).
// Every event's filename is appended to <log>; errors are logged as ERROR lines.
// "READY" is logged once the watcher exists. The harness reads the log.
import fs from "node:fs";

const [dir, log, mode] = process.argv.slice(2);
const append = (line) => fs.appendFileSync(log, line + "\n");
try {
  const w = fs.watch(dir, { recursive: mode === "recursive" }, (ev, name) => append(`${ev} ${name}`));
  w.on("error", (e) => append(`ERROR ${e.message}`));
  append("READY");
} catch (e) {
  append(`ERROR ${e.message}`);
  process.exit(1);
}
