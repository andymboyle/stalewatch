// fsevents_native.c: a CoreServices FSEvents stream, compiled by run.py with the
// system C compiler (Xcode Command Line Tools). Four modes that differ only in
// where the stream is delivered and what the main thread does, so the harness can
// tell which of those decides whether a stream survives an fseventsd restart:
//
//   dispatch         serial dispatch queue, latency 0; main thread runs
//                    dispatch_main() (services the main queue)
//   dispatch-nomain  serial dispatch queue, latency 0; main thread just sleeps
//                    (like stalewatch's own Go probe, internal/probe)
//   runloop          CFRunLoop of the MAIN thread, latency 0.05 s
//   runloop-thread   CFRunLoop of a SECONDARY thread, latency 0.05 s; main thread
//                    just sleeps (the libuv shape: node's main thread runs the
//                    libuv loop, never a CFRunLoop)
//
// All use kFSEventStreamCreateFlagFileEvents | kFSEventStreamCreateFlagNoDefer
// and kFSEventStreamEventIdSinceNow. Every event is appended to <log> as
// "<flags-hex> <path>", so flags the framework sends around a daemon restart
// (MustScanSubDirs, KernelDropped) are visible.
//
// Usage: fsevents_native <dir> <log> <mode>
#include <CoreServices/CoreServices.h>
#include <dispatch/dispatch.h>
#include <pthread.h>
#include <stdio.h>
#include <string.h>
#include <unistd.h>

static FILE *out;
static const char *watchDir;

static void callback(ConstFSEventStreamRef ref, void *info, size_t n, void *paths,
                     const FSEventStreamEventFlags flags[], const FSEventStreamEventId ids[]) {
	char **p = (char **)paths;
	for (size_t i = 0; i < n; i++) {
		fprintf(out, "%08x %s\n", (unsigned)flags[i], p[i]);
	}
	fflush(out);
}

static FSEventStreamRef create(double latency) {
	CFStringRef s = CFStringCreateWithCString(NULL, watchDir, kCFStringEncodingUTF8);
	CFArrayRef arr = CFArrayCreate(NULL, (const void **)&s, 1, &kCFTypeArrayCallBacks);
	FSEventStreamRef ref = FSEventStreamCreate(NULL, callback, NULL, arr, kFSEventStreamEventIdSinceNow,
		latency, kFSEventStreamCreateFlagFileEvents | kFSEventStreamCreateFlagNoDefer);
	if (ref == NULL) {
		fprintf(out, "ERROR FSEventStreamCreate failed\n");
		fflush(out);
		exit(1);
	}
	return ref;
}

static void start(FSEventStreamRef ref, const char *mode) {
	if (!FSEventStreamStart(ref)) {
		fprintf(out, "ERROR FSEventStreamStart failed\n");
		fflush(out);
		exit(1);
	}
	fprintf(out, "READY mode=%s\n", mode);
	fflush(out);
}

// runLoopThread schedules a stream on its own thread's run loop and runs it.
static void *runLoopThread(void *arg) {
	FSEventStreamRef ref = create(0.05);
	FSEventStreamScheduleWithRunLoop(ref, CFRunLoopGetCurrent(), kCFRunLoopDefaultMode);
	start(ref, "runloop-thread");
	CFRunLoopRun();
	return NULL;
}

int main(int argc, char **argv) {
	if (argc != 4) {
		fprintf(stderr, "usage: %s <dir> <log> <dispatch|dispatch-nomain|runloop|runloop-thread>\n", argv[0]);
		return 2;
	}
	out = fopen(argv[2], "a");
	if (out == NULL) {
		perror("open log");
		return 1;
	}
	watchDir = argv[1];
	const char *mode = argv[3];
	if (strcmp(mode, "dispatch") == 0 || strcmp(mode, "dispatch-nomain") == 0) {
		FSEventStreamRef ref = create(0.0);
		FSEventStreamSetDispatchQueue(ref, dispatch_queue_create("compat.fsevents", DISPATCH_QUEUE_SERIAL));
		start(ref, mode);
		if (strcmp(mode, "dispatch") == 0) {
			dispatch_main();
		}
	} else if (strcmp(mode, "runloop") == 0) {
		FSEventStreamRef ref = create(0.05);
		FSEventStreamScheduleWithRunLoop(ref, CFRunLoopGetCurrent(), kCFRunLoopDefaultMode);
		start(ref, mode);
		CFRunLoopRun();
	} else if (strcmp(mode, "runloop-thread") == 0) {
		pthread_t t;
		pthread_create(&t, NULL, runLoopThread, NULL);
	} else {
		fprintf(stderr, "unknown mode %s\n", mode);
		return 2;
	}
	// dispatch-nomain and runloop-thread: the main thread only sleeps.
	for (;;) {
		pause();
	}
}
