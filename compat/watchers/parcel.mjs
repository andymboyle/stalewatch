// parcel.mjs: an @parcel/watcher subscription (its own C++ FSEvents backend on
// macOS). Usage: node parcel.mjs <dir> <log>
import fs from "node:fs";
import watcher from "@parcel/watcher";

const [dir, log] = process.argv.slice(2);
const append = (line) => fs.appendFileSync(log, line + "\n");
await watcher.subscribe(dir, (err, events) => {
  if (err) {
    append(`ERROR ${err.message}`);
    return;
  }
  for (const e of events) append(`${e.type} ${e.path}`);
});
append("READY");
