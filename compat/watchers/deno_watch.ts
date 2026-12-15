// deno_watch.ts: Deno.watchFs on a directory. Usage: deno run -A deno_watch.ts <dir> <log>
const [dir, log] = Deno.args;
const append = (line: string) => Deno.writeTextFileSync(log, line + "\n", { append: true });
const w = Deno.watchFs(dir, { recursive: true });
append("READY");
for await (const e of w) {
  for (const p of e.paths) append(`${e.kind} ${p}`);
}
