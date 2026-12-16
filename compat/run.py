#!/usr/bin/env python3
"""Does a file watcher survive an fseventsd restart? Measure it on this Mac.

USAGE (one command, from the repository root):

    python3 compat/run.py

It needs only python3 (Xcode Command Line Tools). Every runtime it can exercise
(node, bun, deno, uv for Python watchdog, go, the C compiler, npm or bun for the
JS libraries) is optional: a watcher whose runtime is missing is reported as
"skipped", not as a failure. It does not need stalewatch installed.

What it does:
  1. Installs the JS watcher libraries (compat/watchers/package.json) into a cache
     directory (default ~/Library/Caches/stalewatch-compat), never globally.
  2. Starts one small watcher per runtime/library, each on its own temp
     directory, each appending what it hears to its own log.
  3. Makes a change in every directory and checks each watcher heard it BEFORE
     the restart. A watcher that fails this is "did not work even before".
  4. Restarts fseventsd: it prints what is about to happen and asks you to type
     "yes" (skip with --yes), then runs `sudo killall fseventsd` (sudo may ask for
     your password). With --no-restart it waits for you to restart fseventsd
     yourself in another terminal. Restarting fseventsd is what macOS does on
     its own now and then; while it restarts, file watchers on the whole Mac may
     miss events, and some (that is what this measures) stay deaf until their
     process is restarted.
  5. Waits for the new fseventsd, makes changes 5 s, 30 s and 90 s later and
     records per watcher whether it heard each one and how fast.
  6. Stops every watcher it started and deletes its temp directories.

Output: a JSON results file in compat/results/ (named after the macOS version and
build; no usernames or home paths in it) and a table on stdout. Send the JSON file
back; `python3 compat/table.py` merges every results file into
docs/COMPATIBILITY.md.

Options: --yes, --no-restart, --delays 5,30,90, --timeout 10,
--cache-dir DIR, --workdir DIR, --only id,id, --keep (keep temp dirs),
--check (start the watchers and run the before check only; restarts nothing).
"""

import argparse
import getpass
import json
import os
import platform
import re
import secrets
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from datetime import datetime, timezone

HERE = os.path.dirname(os.path.abspath(__file__))
WATCHERS_SRC = os.path.join(HERE, "watchers")
RESULTS_DIR = os.path.join(HERE, "results")
SCHEMA = "stalewatch.compat.v1"
READY_TIMEOUT_S = 90
POLL_S = 0.05


def log(msg):
    """Progress lines go to stderr so stdout stays the final table."""
    print(f"[compat {datetime.now().strftime('%H:%M:%S')}] {msg}", file=sys.stderr, flush=True)


def run_text(cmd, cwd=None, timeout=120):
    """Run a command and return its stripped stdout, or "" if it fails or is missing."""
    try:
        out = subprocess.run(cmd, cwd=cwd, capture_output=True, text=True, timeout=timeout)
    except (OSError, subprocess.TimeoutExpired):
        return ""
    if out.returncode != 0:
        return ""
    return out.stdout.strip()


# ---------- watcher catalogue ----------
#
# One row per watcher. "needs" lists executables (or the pseudo-requirements
# "js:<package>" for an installed JS library and "build:<name>" for a helper this
# script compiles). "argv" is built by watcher_argv(). "mechanism" is what the
# watcher uses underneath on macOS, as documented by its source.

WATCHERS = [
    {"id": "node-fs-watch-recursive", "runtime": "node", "library": "fs.watch recursive",
     "mechanism": "FSEvents via libuv (CFRunLoop thread)", "needs": ["node"]},
    {"id": "node-fs-watch-flat", "runtime": "node", "library": "fs.watch (non-recursive)",
     "mechanism": "FSEvents via libuv (libuv uses FSEvents for every directory watch)", "needs": ["node"]},
    {"id": "node-fs-watchfile", "runtime": "node", "library": "fs.watchFile",
     "mechanism": "stat polling (control)", "needs": ["node"]},
    {"id": "node-chokidar", "runtime": "node", "library": "chokidar (current)",
     "mechanism": "node fs.watch per directory", "needs": ["node", "js:chokidar"]},
    {"id": "node-chokidar3", "runtime": "node", "library": "chokidar v3",
     "mechanism": "fsevents native module", "needs": ["node", "js:chokidar3"]},
    {"id": "node-parcel-watcher", "runtime": "node", "library": "@parcel/watcher",
     "mechanism": "FSEvents (own C++ backend)", "needs": ["node", "js:@parcel/watcher"]},
    {"id": "node-vite", "runtime": "node", "library": "vite dev server",
     "mechanism": "vite's bundled watcher", "needs": ["node", "js:vite"]},
    {"id": "node-tsc5-watch", "runtime": "node", "library": "tsc --watch (TypeScript 5)",
     "mechanism": "TypeScript's node watch host", "needs": ["node", "js:typescript5"]},
    {"id": "tsc7-watch", "runtime": "go (tsgo)", "library": "tsc --watch (TypeScript 7)",
     "mechanism": "TypeScript 7 native watcher", "needs": ["node", "js:typescript"]},
    {"id": "bun-fs-watch-recursive", "runtime": "bun", "library": "fs.watch recursive",
     "mechanism": "FSEvents via Bun's watcher", "needs": ["bun"]},
    {"id": "bun-fs-watch-flat", "runtime": "bun", "library": "fs.watch (non-recursive)",
     "mechanism": "Bun's watcher, directory (non-recursive)", "needs": ["bun"]},
    {"id": "deno-watchfs", "runtime": "deno", "library": "Deno.watchFs",
     "mechanism": "notify crate (FSEvents)", "needs": ["deno"]},
    {"id": "python-watchdog", "runtime": "python", "library": "watchdog",
     "mechanism": "FSEvents (watchdog C extension)", "needs": ["uv"]},
    {"id": "go-fsnotify", "runtime": "go", "library": "fsnotify",
     "mechanism": "kqueue (control)", "needs": ["go"]},
    {"id": "go-fsevents", "runtime": "go", "library": "fsnotify/fsevents",
     "mechanism": "FSEvents via cgo, dispatch queue", "needs": ["go-fsevents"]},
    {"id": "native-fsevents-dispatch", "runtime": "native", "library": "CoreServices FSEvents",
     "mechanism": "FSEvents, dispatch queue, main thread in dispatch_main", "needs": ["cc"]},
    {"id": "native-fsevents-dispatch-nomain", "runtime": "native", "library": "CoreServices FSEvents",
     "mechanism": "FSEvents, dispatch queue, main thread asleep (as stalewatch's probe)", "needs": ["cc"]},
    {"id": "native-fsevents-runloop", "runtime": "native", "library": "CoreServices FSEvents",
     "mechanism": "FSEvents, CFRunLoop on the main thread", "needs": ["cc"]},
    {"id": "native-fsevents-runloop-thread", "runtime": "native", "library": "CoreServices FSEvents",
     "mechanism": "FSEvents, CFRunLoop on a second thread, main asleep (libuv shape)", "needs": ["cc"]},
    {"id": "fswatch", "runtime": "native", "library": "fswatch",
     "mechanism": "fswatch default monitor (FSEvents)", "needs": ["fswatch"]},
    {"id": "watchman", "runtime": "native", "library": "watchman",
     "mechanism": "watchman daemon (FSEvents)", "needs": ["watchman"]},
]


def watcher_argv(w, d, logpath, ctx):
    """Command line for watcher w watching directory d and logging to logpath."""
    js = ctx["cache_dir"]
    i = w["id"]
    if i == "node-fs-watch-recursive":
        return ["node", os.path.join(js, "fs_watch.mjs"), d, logpath, "recursive"]
    if i == "node-fs-watch-flat":
        return ["node", os.path.join(js, "fs_watch.mjs"), d, logpath, "flat"]
    if i == "node-fs-watchfile":
        return ["node", os.path.join(js, "watch_file.mjs"), d, logpath]
    if i == "node-chokidar":
        return ["node", os.path.join(js, "chokidar.mjs"), d, logpath, "chokidar"]
    if i == "node-chokidar3":
        return ["node", os.path.join(js, "chokidar.mjs"), d, logpath, "chokidar3"]
    if i == "node-parcel-watcher":
        return ["node", os.path.join(js, "parcel.mjs"), d, logpath]
    if i == "node-vite":
        return ["node", os.path.join(js, "node_modules", "vite", "bin", "vite.js"),
                "--config", os.path.join(js, "vite.config.mjs"), d]
    if i == "node-tsc5-watch":
        return ["node", os.path.join(js, "node_modules", "typescript5", "bin", "tsc"), "--watch", "-p", d]
    if i == "tsc7-watch":
        return ["node", os.path.join(js, "node_modules", "typescript", "bin", "tsc"), "--watch", "-p", d]
    if i == "bun-fs-watch-recursive":
        return ["bun", os.path.join(js, "fs_watch.mjs"), d, logpath, "recursive"]
    if i == "bun-fs-watch-flat":
        return ["bun", os.path.join(js, "fs_watch.mjs"), d, logpath, "flat"]
    if i == "deno-watchfs":
        return ["deno", "run", "-A", os.path.join(js, "deno_watch.ts"), d, logpath]
    if i == "python-watchdog":
        return ["uv", "run", "--quiet", "--no-project", "--with", "watchdog", "python",
                os.path.join(js, "py_watchdog.py"), d, logpath]
    if i == "go-fsnotify":
        return [ctx["builds"]["go-fsnotify"], d, logpath]
    if i == "go-fsevents":
        return [ctx["builds"]["go-fsevents"], d, logpath]
    if i.startswith("native-fsevents-"):
        return [ctx["builds"]["fsevents_native"], d, logpath, i[len("native-fsevents-"):]]
    if i == "fswatch":
        return ["fswatch", d]
    if i == "watchman":
        return ["watchman-wait", "-m", "0", d]
    raise ValueError(f"no command for watcher {i}")


# Watchers that print events on stdout instead of writing their own log, and
# the line that means "now watching".
STDOUT_WATCHERS = {
    "node-tsc5-watch": "Watching for file changes",
    "tsc7-watch": "Watching for file changes",
    "fswatch": None,
    "watchman": None,
}


# ---------- setup ----------

def install_js(cache_dir):
    """Copy the watcher sources into cache_dir and install the JS libraries there.
    Returns the installer used, or "" when neither bun nor npm exists."""
    os.makedirs(cache_dir, exist_ok=True)
    for name in os.listdir(WATCHERS_SRC):
        src = os.path.join(WATCHERS_SRC, name)
        if os.path.isfile(src):
            shutil.copy(src, os.path.join(cache_dir, name))
    installer = "bun" if shutil.which("bun") else ("npm" if shutil.which("npm") else "")
    if installer == "":
        log("neither bun nor npm found: JS library watchers will be skipped")
        return ""
    cmd = ["bun", "install"] if installer == "bun" else ["npm", "install", "--no-audit", "--no-fund"]
    log(f"installing JS watcher libraries with {installer} in the cache dir")
    out = subprocess.run(cmd, cwd=cache_dir, capture_output=True, text=True)
    if out.returncode != 0:
        log(f"{installer} install failed: {out.stderr.strip()[-400:]}")
    return installer


def build_helpers(cache_dir):
    """Compile the native FSEvents helper (cc) and the Go helpers (go): fsnotify,
    and fsnotify/fsevents (cgo, so it also needs the C compiler).
    Returns {name: binary path} for the ones that built."""
    builds = {}
    if shutil.which("cc"):
        out = os.path.join(cache_dir, "fsevents_native")
        r = subprocess.run(["cc", "-O2", "-o", out, os.path.join(WATCHERS_SRC, "fsevents_native.c"),
                            "-framework", "CoreServices", "-Wno-deprecated-declarations"], capture_output=True, text=True)
        if r.returncode == 0:
            builds["fsevents_native"] = out
        else:
            log(f"cc build failed: {r.stderr.strip()[-400:]}")
    if shutil.which("go"):
        out = os.path.join(cache_dir, "go-fsnotify")
        r = subprocess.run(["go", "build", "-o", out, "."], cwd=os.path.join(WATCHERS_SRC, "go-fsnotify"),
                           capture_output=True, text=True)
        if r.returncode == 0:
            builds["go-fsnotify"] = out
        else:
            log(f"go build failed: {r.stderr.strip()[-400:]}")
        out = os.path.join(cache_dir, "go-fsevents")
        r = subprocess.run(["go", "build", "-o", out, "."], cwd=os.path.join(WATCHERS_SRC, "go-fsevents"),
                           env={**os.environ, "CGO_ENABLED": "1", "CGO_CFLAGS": "-Wno-deprecated-declarations"},
                           capture_output=True, text=True)
        if r.returncode == 0:
            builds["go-fsevents"] = out
        else:
            log(f"go build (fsevents, cgo) failed: {r.stderr.strip()[-400:]}")
    return builds


def missing_need(w, ctx):
    """Return why watcher w cannot run here, or "" when it can."""
    for need in w["needs"]:
        if need.startswith("js:"):
            pkg = need[3:]
            if not os.path.isfile(os.path.join(ctx["cache_dir"], "node_modules", pkg, "package.json")):
                return f"JS package {pkg} not installed"
        elif need == "cc":
            if "fsevents_native" not in ctx["builds"]:
                return "no C compiler (install Xcode Command Line Tools)"
        elif need == "go":
            if "go-fsnotify" not in ctx["builds"]:
                return "go not installed"
        elif need == "go-fsevents":
            if "go-fsevents" not in ctx["builds"]:
                return "go with cgo (a C compiler) not available, or the build failed"
        elif shutil.which(need) is None:
            return f"{need} not installed"
    return ""


def js_version(cache_dir, pkg):
    try:
        with open(os.path.join(cache_dir, "node_modules", pkg, "package.json")) as f:
            return json.load(f).get("version", "")
    except OSError:
        return ""


def versions_for(w, ctx):
    """Runtime and library versions for the results file."""
    c = ctx["cache_dir"]
    v = {}
    if "node" in w["needs"]:
        v["node"] = run_text(["node", "--version"])
    for need in w["needs"]:
        if need.startswith("js:"):
            v[need[3:]] = js_version(c, need[3:])
    if w["id"] == "node-chokidar3":
        v["fsevents"] = js_version(c, "fsevents")
    if "bun" in w["needs"]:
        v["bun"] = run_text(["bun", "--version"])
    if "deno" in w["needs"]:
        v["deno"] = run_text(["deno", "--version"]).split("\n")[0]
    if w["id"] == "python-watchdog":
        v["python+watchdog"] = run_text(["uv", "run", "--quiet", "--no-project", "--with", "watchdog", "python", "-c",
                                         "import sys, watchdog.version as w; print(sys.version.split()[0], w.VERSION_STRING)"],
                                        timeout=300)
    if w["id"] == "go-fsnotify":
        v["go"] = run_text(["go", "env", "GOVERSION"])
        with open(os.path.join(WATCHERS_SRC, "go-fsnotify", "go.mod")) as f:
            m = re.search(r"github.com/fsnotify/fsnotify (v\S+)", f.read())
        v["fsnotify"] = m.group(1) if m else ""
    if w["id"] == "go-fsevents":
        v["go"] = run_text(["go", "env", "GOVERSION"])
        with open(os.path.join(WATCHERS_SRC, "go-fsevents", "go.mod")) as f:
            m = re.search(r"github.com/fsnotify/fsevents (v\S+)", f.read())
        v["fsevents"] = m.group(1) if m else ""
    if w["runtime"] == "native" and w["id"].startswith("native-"):
        v["cc"] = run_text(["cc", "--version"]).split("\n")[0]
    if w["id"] == "fswatch":
        v["fswatch"] = run_text(["fswatch", "--version"]).split("\n")[0]
    if w["id"] == "watchman":
        v["watchman"] = run_text(["watchman", "--version"])
    return v


def machine_info():
    return {
        "macos_version": run_text(["sw_vers", "-productVersion"]),
        "macos_build": run_text(["sw_vers", "-buildVersion"]),
        "darwin": platform.release(),
        "arch": platform.machine(),
        "hardware_model": run_text(["sysctl", "-n", "hw.model"]),
        "cpu": run_text(["sysctl", "-n", "machdep.cpu.brand_string"]),
    }


# ---------- running watchers ----------

def prepare_dir(w, d):
    """Create the watched directory. tsc and vite need a minimal project in it."""
    os.makedirs(d)
    with open(os.path.join(d, "target.txt"), "w") as f:
        f.write("start\n")
    if w["id"] in ("node-tsc5-watch", "tsc7-watch"):
        with open(os.path.join(d, "tsconfig.json"), "w") as f:
            json.dump({"compilerOptions": {"outDir": "out", "listEmittedFiles": True, "skipLibCheck": True},
                       "include": ["*.ts"]}, f)
        with open(os.path.join(d, "seed.ts"), "w") as f:
            f.write("export const seed = 1;\n")
    if w["id"] == "node-vite":
        with open(os.path.join(d, "index.html"), "w") as f:
            f.write("<!doctype html><title>compat</title>\n")


def start_watcher(w, ctx, workdir):
    """Start watcher w in its own process group. Returns its runtime state."""
    d = os.path.join(workdir, w["id"])
    prepare_dir(w, d)
    logpath = os.path.join(workdir, w["id"] + ".log")
    open(logpath, "w").close()
    argv = watcher_argv(w, d, logpath, ctx)
    env = dict(os.environ, COMPAT_LOG=logpath, NO_COLOR="1")
    stdout = open(logpath, "a") if w["id"] in STDOUT_WATCHERS else subprocess.DEVNULL
    stderr = open(os.path.join(workdir, w["id"] + ".stderr"), "w")
    proc = subprocess.Popen(argv, cwd=d, env=env, stdout=stdout, stderr=stderr, stdin=subprocess.DEVNULL,
                            start_new_session=True)
    log(f"started {w['id']} pid {proc.pid}")
    return {"w": w, "dir": d, "log": logpath, "proc": proc, "started": time.time()}


def read_log(state):
    with open(state["log"], errors="replace") as f:
        return f.read()


def is_ready(state):
    ready_line = STDOUT_WATCHERS.get(state["w"]["id"], "READY")
    if ready_line is None:
        # fswatch/watchman print nothing until an event: give them a fixed head start.
        return time.time() - state["started"] > 3
    return ready_line in read_log(state)


def make_change(states, tag):
    """Create <tag>.ts in every directory and append tag to its target.txt.
    Returns the wall time just before the first write."""
    t0 = time.time()
    for s in states:
        with open(os.path.join(s["dir"], tag + ".ts"), "w") as f:
            f.write("export const v = 1;\n")
        with open(os.path.join(s["dir"], "target.txt"), "a") as f:
            f.write(tag + "\n")
    return t0


def wait_heard(states, tag, t0, timeout):
    """Poll every log until each watcher has logged tag or timeout passes.
    Returns {watcher id: latency ms or None}."""
    result = {s["w"]["id"]: None for s in states}
    deadline = t0 + timeout
    while time.time() < deadline:
        pending = [s for s in states if result[s["w"]["id"]] is None]
        if not pending:
            break
        for s in pending:
            if tag in read_log(s):
                result[s["w"]["id"]] = int((time.time() - t0) * 1000)
        time.sleep(POLL_S)
    return result


def stop_all(states):
    """Kill every watcher's process group (vite and uv have children)."""
    for s in states:
        p = s["proc"]
        if p.poll() is None:
            try:
                os.killpg(p.pid, signal.SIGTERM)
            except ProcessLookupError:
                pass
    time.sleep(1)
    for s in states:
        p = s["proc"]
        try:
            os.killpg(p.pid, signal.SIGKILL)
        except (ProcessLookupError, PermissionError):
            pass
        p.wait()


# ---------- fseventsd ----------

def fseventsd_pid():
    out = run_text(["pgrep", "-x", "fseventsd"])
    return int(out.split()[0]) if out else 0


def restart_fseventsd(args):
    """Restart fseventsd (or wait for the user to) and return the new pid."""
    old = fseventsd_pid()
    if args.no_restart:
        print(f"\nNow restart fseventsd yourself, in another terminal:\n    sudo killall fseventsd\n"
              f"(current fseventsd pid {old}; waiting up to 10 minutes)\n", file=sys.stderr, flush=True)
        return wait_new_fseventsd(old, 600)
    print("\nAbout to restart fseventsd, the macOS file-event daemon, by running:\n"
          "    sudo killall fseventsd\n"
          "launchd starts a new one within seconds. While it restarts, file watchers\n"
          "on this Mac may miss events, and some stay deaf until their process is\n"
          "restarted (that is what this measures). Nothing else is changed.\n", file=sys.stderr, flush=True)
    if not args.yes:
        answer = input('Type "yes" to continue: ')
        if answer.strip().lower() != "yes":
            raise SystemExit("not confirmed; nothing restarted")
    # Non-interactive first (a sudoers rule may allow exactly this); only when sudo
    # refuses without running killall do we ask for a password.
    r = subprocess.run(["sudo", "-n", "/usr/bin/killall", "fseventsd"], capture_output=True, text=True)
    if r.returncode != 0 and "password" in r.stderr.lower():
        r = subprocess.run(["sudo", "/usr/bin/killall", "fseventsd"])
    if r.returncode != 0:
        raise SystemExit("could not restart fseventsd (sudo killall fseventsd failed)")
    return wait_new_fseventsd(old, 60)


def wait_new_fseventsd(old, timeout):
    deadline = time.time() + timeout
    while time.time() < deadline:
        pid = fseventsd_pid()
        if pid and pid != old:
            log(f"fseventsd restarted: pid {old} -> {pid}")
            return pid
        time.sleep(0.2)
    raise SystemExit(f"no new fseventsd within {timeout} s")


# ---------- results ----------

def sanitize(text, workdir):
    """Strip the temp dir, home directory and username from text bound for the results file."""
    home = os.path.expanduser("~")
    text = text.replace(os.path.realpath(workdir), "<workdir>").replace(workdir, "<workdir>")
    text = text.replace(home, "~")
    user = getpass.getuser()
    if len(user) > 2:
        text = text.replace(user, "<user>")
    return text


def render_table(results):
    """Human table: one row per watcher."""
    delays = results["run"]["delays_s"]
    head = ["watcher", "mechanism", "before"] + [f"+{d}s" for d in delays] + ["alive"]
    rows = []
    for w in results["watchers"]:
        if w["status"] == "skipped":
            rows.append([w["id"], w["mechanism"], "skipped: " + w["skip_reason"]] + [""] * len(delays) + [""])
            continue
        cells = [w["id"], w["mechanism"], cell(w.get("before"))]
        for step in w.get("after", []):
            cells.append(cell(step))
        while len(cells) < len(head) - 1:
            cells.append("-")
        cells.append("yes" if w.get("alive_at_end") else "no")
        rows.append(cells)
    widths = [max(len(str(r[i])) for r in rows + [head]) for i in range(len(head))]
    lines = ["  ".join(str(c).ljust(widths[i]) for i, c in enumerate(r)).rstrip() for r in [head] + rows]
    return "\n".join(lines)


def cell(step):
    if step is None:
        return "-"
    return f"yes {step['latency_ms']}ms" if step["heard"] else "NO"


def main():
    ap = argparse.ArgumentParser(description="Measure which file watchers survive an fseventsd restart.")
    ap.add_argument("--yes", action="store_true", help="do not ask before restarting fseventsd")
    ap.add_argument("--no-restart", action="store_true", help="wait for you to restart fseventsd yourself")
    ap.add_argument("--delays", default="5,30,90", help="seconds after the restart to make changes")
    ap.add_argument("--timeout", type=float, default=10, help="seconds each watcher gets to hear a change")
    ap.add_argument("--cache-dir", default=os.path.expanduser("~/Library/Caches/stalewatch-compat"))
    ap.add_argument("--workdir", default="", help="parent for the temp directories (default: system temp)")
    ap.add_argument("--only", default="", help="comma-separated watcher ids")
    ap.add_argument("--keep", action="store_true", help="keep the temp directories and logs")
    ap.add_argument("--check", action="store_true", help="stop after the before check: no restart, no results file")
    args = ap.parse_args()
    if platform.system() != "Darwin":
        raise SystemExit("macOS only")
    delays = [int(x) for x in args.delays.split(",")]
    only = set(filter(None, args.only.split(",")))

    cache_dir = os.path.abspath(args.cache_dir)
    installer = install_js(cache_dir)
    ctx = {"cache_dir": cache_dir, "builds": build_helpers(cache_dir)}
    workdir = tempfile.mkdtemp(prefix="stalewatch-compat-", dir=args.workdir or None)
    log(f"work dir {workdir}")

    entries = []
    for w in WATCHERS:
        if only and w["id"] not in only:
            continue
        e = {"id": w["id"], "runtime": w["runtime"], "library": w["library"], "mechanism": w["mechanism"]}
        why = missing_need(w, ctx)
        if why:
            e.update(status="skipped", skip_reason=why)
            log(f"skip {w['id']}: {why}")
        else:
            e["versions"] = versions_for(w, ctx)
        entries.append(e)

    states = []
    results = {"schema": SCHEMA, "generated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
               "machine": machine_info(), "run": {"delays_s": delays, "timeout_s": args.timeout,
                                                  "js_installer": installer}, "watchers": entries}
    try:
        by_id = {w["id"]: w for w in WATCHERS}
        for e in entries:
            if e.get("status") != "skipped":
                states.append(start_watcher(by_id[e["id"]], ctx, workdir))

        # Wait for READY; anything not ready in time is dropped from the test.
        deadline = time.time() + READY_TIMEOUT_S
        while time.time() < deadline and not all(is_ready(s) or s["proc"].poll() is not None for s in states):
            time.sleep(0.2)
        time.sleep(2)
        entry_of = {e["id"]: e for e in entries}
        ready = []
        for s in states:
            e = entry_of[s["w"]["id"]]
            if is_ready(s) and s["proc"].poll() is None:
                ready.append(s)
            else:
                e.update(status="failed_start", detail=sanitize(read_stderr(s, workdir), workdir))
                log(f"{s['w']['id']} did not start: {e['detail'][:200]}")

        tag = "before-" + secrets.token_hex(3)
        heard = wait_heard(ready, tag, make_change(ready, tag), args.timeout)
        tested = []
        for s in ready:
            i = s["w"]["id"]
            entry_of[i]["before"] = {"heard": heard[i] is not None, "latency_ms": heard[i]}
            if heard[i] is None:
                entry_of[i]["status"] = "not_working_before"
            else:
                entry_of[i]["status"] = "tested"
                tested.append(s)
            log(f"before: {i} heard={heard[i] is not None} latency={heard[i]}")
        time.sleep(2)
        if args.check:
            print(json.dumps(entries, indent=2))
            return

        old_pid = fseventsd_pid()
        new_pid = restart_fseventsd(args)
        t_restart = time.time()
        results["run"].update(restart_method="none (user)" if args.no_restart else "sudo killall fseventsd",
                              fseventsd_pid_before=old_pid, fseventsd_pid_after=new_pid)

        for e in entries:
            if e.get("status") == "tested":
                e["after"] = []
        for d in delays:
            time.sleep(max(0, t_restart + d - time.time()))
            tag = f"after{d}s-" + secrets.token_hex(3)
            # Every watcher that was alive before gets the change, including those
            # that failed the before check, so a late starter is still visible in logs.
            heard = wait_heard(tested, tag, make_change(tested, tag), args.timeout)
            for s in tested:
                i = s["w"]["id"]
                entry_of[i]["after"].append({"delay_s": d, "heard": heard[i] is not None, "latency_ms": heard[i]})
            log(f"+{d}s: heard by {sum(1 for v in heard.values() if v is not None)}/{len(tested)}")

        for s in states:
            e = entry_of[s["w"]["id"]]
            e["alive_at_end"] = s["proc"].poll() is None
            errors = [ln for ln in read_log(s).splitlines() if ln.startswith("ERROR")]
            if errors:
                e["errors"] = [sanitize(x, workdir) for x in errors[:5]]
    finally:
        stop_all(states)
        if not args.keep:
            shutil.rmtree(workdir, ignore_errors=True)
        log("all watchers stopped" + ("" if args.keep else ", temp dirs removed"))

    m = results["machine"]
    name = f"macos-{m['macos_version']}-{m['macos_build']}-{m['arch']}-{results['generated_at'].replace(':', '')}.json"
    os.makedirs(RESULTS_DIR, exist_ok=True)
    path = os.path.join(RESULTS_DIR, name)
    with open(path, "w") as f:
        json.dump(results, f, indent=2)
        f.write("\n")
    print(f"macOS {m['macos_version']} ({m['macos_build']}), {m['hardware_model']} {m['arch']}")
    print(render_table(results))
    print(f"\nresults: {os.path.relpath(path)}  (send this file back)")


def read_stderr(state, workdir):
    try:
        with open(os.path.join(workdir, state["w"]["id"] + ".stderr"), errors="replace") as f:
            return f.read()[-600:]
    except OSError:
        return ""


if __name__ == "__main__":
    main()
