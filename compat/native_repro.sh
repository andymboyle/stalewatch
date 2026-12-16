#!/bin/sh
# native_repro.sh: minimal, standalone reproduction of FSEvents streams going
# deaf after an fseventsd restart, depending only on where the stream is
# scheduled. Needs only the Xcode Command Line Tools (cc) and this directory's
# watchers/fsevents_native.c; no node, no stalewatch.
#
# Usage:  sh compat/native_repro.sh              asks, then runs sudo killall fseventsd
#         sh compat/native_repro.sh --no-restart  everything except the restart (sanity check)
#
# It builds fsevents_native.c, starts one process per scheduling variant, each
# watching its own temp directory with identical stream flags
# (FileEvents | NoDefer, SinceNow):
#
#   dispatch        FSEventStreamSetDispatchQueue, main thread in dispatch_main()
#   runloop         FSEventStreamScheduleWithRunLoop on the MAIN thread's run loop
#   runloop-thread  FSEventStreamScheduleWithRunLoop on a SECONDARY thread's run
#                   loop while the main thread only sleeps (libuv's shape)
#
# It creates a file in every directory and checks each stream heard it, restarts
# fseventsd, waits for the new process, creates another file and checks again.
# It prints per variant: heard before, heard after, and whether the stream got
# the MustScanSubDirs notice (flag 0x1) the framework sends after a restart.
# On macOS 14.6 (23G80, arm64) the result was: dispatch and runloop hear the
# change after the restart and get flags 0x5 (MustScanSubDirs | KernelDropped);
# runloop-thread hears nothing after the restart, not even that notice.
set -eu

here=$(cd "$(dirname "$0")" && pwd)
restart=yes
if [ "${1:-}" = "--no-restart" ]; then
	restart=no
fi

work=$(mktemp -d "${TMPDIR:-/tmp}/fsevents-repro.XXXXXX")
pids=""
cleanup() {
	for p in $pids; do kill "$p" 2>/dev/null || true; done
	rm -rf "$work"
}
trap cleanup EXIT INT TERM

echo "macOS $(sw_vers -productVersion) ($(sw_vers -buildVersion), $(uname -m))"
cc -O2 -Wno-deprecated-declarations -o "$work/fsevents_native" "$here/watchers/fsevents_native.c" -framework CoreServices

modes="dispatch runloop runloop-thread"
for m in $modes; do
	mkdir -p "$work/$m"
	"$work/fsevents_native" "$work/$m" "$work/$m.log" "$m" &
	pids="$pids $!"
done
# Wait until every stream reports READY (started).
for m in $modes; do
	i=0
	until grep -q READY "$work/$m.log" 2>/dev/null; do
		i=$((i + 1))
		if [ "$i" -gt 50 ]; then echo "stream $m did not start"; exit 1; fi
		sleep 0.1
	done
done

# heard <mode> <name>: did the stream log an event for that file name?
heard() {
	if grep -q "/$2\$" "$work/$1.log"; then echo yes; else echo no; fi
}

for m in $modes; do touch "$work/$m/before-restart"; done
sleep 3

if [ "$restart" = yes ]; then
	old=$(pgrep -x fseventsd || true)
	echo
	echo "About to run: sudo killall fseventsd (fseventsd pid $old)."
	echo "Running file watchers on this Mac may miss events; some stay deaf until restarted."
	printf 'Type yes to continue: '
	read -r answer
	if [ "$answer" != yes ]; then echo "not restarting"; exit 1; fi
	sudo killall fseventsd
	i=0
	until new=$(pgrep -x fseventsd) && [ -n "$new" ] && [ "$new" != "$old" ]; do
		i=$((i + 1))
		if [ "$i" -gt 300 ]; then echo "no new fseventsd after 30 s"; exit 1; fi
		sleep 0.1
	done
	echo "fseventsd restarted: pid $old -> $new"
	sleep 5
fi

for m in $modes; do touch "$work/$m/after-restart"; done
sleep 10

echo
printf '%-16s %-7s %-7s %s\n' variant before after "MustScanSubDirs notice"
for m in $modes; do
	# Flags are logged as 8 hex digits; an odd last digit means bit 0x1 is set.
	notice=no
	if grep -Eq '^[0-9a-f]{7}[13579bdf] ' "$work/$m.log"; then
		notice=yes
	fi
	printf '%-16s %-7s %-7s %s\n' "$m" "$(heard "$m" before-restart)" "$(heard "$m" after-restart)" "$notice"
done
if [ "$restart" = no ]; then
	echo "(no restart was done: every variant should read yes yes no)"
fi
