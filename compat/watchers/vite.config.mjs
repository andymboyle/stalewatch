// vite.config.mjs: config for the harness's minimal vite dev server. The plugin
// appends every event vite's own file watcher reports to the log named by
// COMPAT_LOG, which answers "does a running vite dev server notice changes".
import fs from "node:fs";

const log = process.env.COMPAT_LOG;
const append = (line) => fs.appendFileSync(log, line + "\n");

export default {
  logLevel: "silent",
  server: { port: 0, strictPort: false },
  plugins: [
    {
      name: "compat-log",
      configureServer(server) {
        server.watcher.on("all", (ev, p) => append(`${ev} ${p}`));
        server.watcher.on("error", (e) => append(`ERROR ${e.message}`));
        server.httpServer?.once("listening", () => append("READY"));
      },
    },
  ],
};
