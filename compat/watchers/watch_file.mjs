// watch_file.mjs: fs.watchFile polling control (stat every 500 ms, no FSEvents,
// no kqueue). Usage: node watch_file.mjs <dir> <log>
// It watches <dir>/target.txt, which the harness appends a tag line to at every
// step; on each change the file's last line (the tag) is appended to <log>.
import fs from "node:fs";
import path from "node:path";

const [dir, log] = process.argv.slice(2);
const target = path.join(dir, "target.txt");
const append = (line) => fs.appendFileSync(log, line + "\n");
fs.watchFile(target, { interval: 500 }, () => {
  const lines = fs.readFileSync(target, "utf8").trim().split("\n");
  append(`change ${lines[lines.length - 1]}`);
});
append("READY");
