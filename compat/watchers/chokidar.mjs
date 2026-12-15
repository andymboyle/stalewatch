// chokidar.mjs: a chokidar watcher. Usage: node chokidar.mjs <dir> <log> <package>
// <package> is "chokidar" (current major, fs.watch based) or "chokidar3" (v3,
// which uses the native `fsevents` module on macOS when it is installed).
import fs from "node:fs";

const [dir, log, pkg] = process.argv.slice(2);
const append = (line) => fs.appendFileSync(log, line + "\n");
const mod = await import(pkg);
const chokidar = mod.default ?? mod;
const w = chokidar.watch(dir, { ignoreInitial: true });
w.on("all", (ev, p) => append(`${ev} ${p}`));
w.on("error", (e) => append(`ERROR ${e.message}`));
w.on("ready", () => append("READY"));
