// stream_darwin.go is the FSEvents side of churn attribution: one stream over the
// configured roots with file-level events, delivered on a private serial
// dispatch queue. It only moves events into a bounded Go channel; all counting
// lives in churn.go so it can be tested without FSEvents.
//
// The callback must stay cheap: if it blocked, fseventsd would buffer events for
// this client, growing the very daemon stalewatch is trying to keep small. So a
// full channel drops the event and counts the drop (the interval is then marked
// overflowed, its counts a lower bound) rather than waiting.
//
// Scheduling and fseventsd restarts: this stream lives for the whole life of the
// daemon, the kind of stream that can go deaf when fseventsd restarts (alive, no
// events, no error), which is the whole problem stalewatch exists for.
// docs/COMPATIBILITY.md measured on macOS 14.6 that streams scheduled on a
// secondary thread's CFRunLoop go deaf while streams delivered on a dispatch
// queue survive, also when the main thread never services the main queue (the
// Go runtime never does). So it is delivered on a private serial dispatch queue
// (churnStart below), never a run loop. Because that survival is one measured
// macOS version, the daemon also closes and re-opens the stream whenever it
// detects a new fseventsd instance, and records the gap (internal/daemon/churn.go).
package churn

/*
#cgo LDFLAGS: -framework CoreServices
#include <CoreServices/CoreServices.h>
#include <dispatch/dispatch.h>
#include <stdint.h>
#include <stdlib.h>

extern void goChurnEvents(uintptr_t handle, size_t n, char **paths, uint32_t *flags);

static dispatch_queue_t churnQueue = NULL;

static void churnCallback(ConstFSEventStreamRef ref, void *info, size_t n, void *paths,
                          const FSEventStreamEventFlags flags[], const FSEventStreamEventId ids[]) {
	goChurnEvents((uintptr_t)info, n, (char **)paths, (uint32_t *)flags);
}

// churnStart creates and starts a stream over roots (excluding up to 8 paths,
// the FSEvents limit); returns NULL on failure.
static FSEventStreamRef churnStart(char **roots, int nroots, char **excl, int nexcl, double latency, uintptr_t handle) {
	if (churnQueue == NULL) {
		churnQueue = dispatch_queue_create("dev.stalewatch.churn", DISPATCH_QUEUE_SERIAL);
	}
	CFMutableArrayRef arr = CFArrayCreateMutable(NULL, nroots, &kCFTypeArrayCallBacks);
	for (int i = 0; i < nroots; i++) {
		CFStringRef s = CFStringCreateWithCString(NULL, roots[i], kCFStringEncodingUTF8);
		if (s == NULL) { CFRelease(arr); return NULL; }
		CFArrayAppendValue(arr, s);
		CFRelease(s);
	}
	FSEventStreamContext ctx = {0, (void *)handle, NULL, NULL, NULL};
	FSEventStreamRef ref = FSEventStreamCreate(NULL, churnCallback, &ctx, arr,
		kFSEventStreamEventIdSinceNow, latency, kFSEventStreamCreateFlagFileEvents);
	CFRelease(arr);
	if (ref == NULL) {
		return NULL;
	}
	if (nexcl > 0) {
		CFMutableArrayRef ex = CFArrayCreateMutable(NULL, nexcl, &kCFTypeArrayCallBacks);
		for (int i = 0; i < nexcl; i++) {
			CFStringRef s = CFStringCreateWithCString(NULL, excl[i], kCFStringEncodingUTF8);
			if (s != NULL) { CFArrayAppendValue(ex, s); CFRelease(s); }
		}
		FSEventStreamSetExclusionPaths(ref, ex);
		CFRelease(ex);
	}
	FSEventStreamSetDispatchQueue(ref, churnQueue);
	if (!FSEventStreamStart(ref)) {
		FSEventStreamInvalidate(ref);
		FSEventStreamRelease(ref);
		return NULL;
	}
	return ref;
}

static void churnStop(FSEventStreamRef ref) {
	FSEventStreamStop(ref);
	FSEventStreamInvalidate(ref);
	FSEventStreamRelease(ref);
}
*/
import "C"

import (
	"fmt"
	"sync"
	"sync/atomic"
	"unsafe"
)

// streamRegistry maps the C context id back to the Go stream (a stale id, e.g. a
// callback racing Close, is ignored).
var (
	streamMu       sync.Mutex
	streamRegistry = map[uintptr]*Stream{}
	streamNextID   uintptr
)

// Stream is one open churn stream. Events arrive on Events(); Dropped() counts
// events discarded because the channel was full.
type Stream struct {
	id      uintptr
	ref     C.FSEventStreamRef
	events  chan Event
	dropped atomic.Int64
}

// Open starts a stream over roots. exclude paths beyond the 8th are not passed to
// FSEvents (its limit) but the aggregator still filters them.
func Open(roots, exclude []string, latencySeconds float64, queueSize int) (*Stream, error) {
	if len(roots) == 0 {
		return nil, fmt.Errorf("churn stream: no roots")
	}
	s := &Stream{events: make(chan Event, queueSize)}
	streamMu.Lock()
	streamNextID++
	s.id = streamNextID
	streamRegistry[s.id] = s
	streamMu.Unlock()

	croots := cStrings(roots)
	defer freeCStrings(croots)
	ex := exclude
	if len(ex) > 8 {
		ex = ex[:8]
	}
	cex := cStrings(ex)
	defer freeCStrings(cex)
	var exPtr **C.char
	if len(cex) > 0 {
		exPtr = &cex[0]
	}
	ref := C.churnStart(&croots[0], C.int(len(croots)), exPtr, C.int(len(cex)), C.double(latencySeconds), C.uintptr_t(s.id))
	if ref == nil {
		streamUnregister(s.id)
		return nil, fmt.Errorf("FSEventStreamCreate/Start failed for churn roots %v", roots)
	}
	s.ref = ref
	return s, nil
}

// Events is the channel the aggregator goroutine reads. It is closed by Close.
func (s *Stream) Events() <-chan Event { return s.events }

// TakeDropped returns and resets the number of dropped events.
func (s *Stream) TakeDropped() int64 { return s.dropped.Swap(0) }

// Close stops the stream. It unregisters first: the callback sends only while
// holding streamMu and only for registered ids, so once unregister returns no
// late callback (one already queued on the dispatch queue) can send on the
// channel, and closing it is safe.
func (s *Stream) Close() {
	if s.ref == nil {
		return
	}
	streamUnregister(s.id)
	C.churnStop(s.ref)
	s.ref = nil
	close(s.events)
}

func streamUnregister(id uintptr) {
	streamMu.Lock()
	delete(streamRegistry, id)
	streamMu.Unlock()
}

func cStrings(list []string) []*C.char {
	out := make([]*C.char, len(list))
	for i, v := range list {
		out[i] = C.CString(v)
	}
	return out
}

func freeCStrings(list []*C.char) {
	for _, p := range list {
		C.free(unsafe.Pointer(p))
	}
}

//export goChurnEvents
func goChurnEvents(handle C.uintptr_t, n C.size_t, paths **C.char, flags *C.uint32_t) {
	streamMu.Lock()
	defer streamMu.Unlock()
	s, ok := streamRegistry[uintptr(handle)]
	if !ok {
		return
	}
	count := int(n)
	pathSlice := unsafe.Slice(paths, count)
	flagSlice := unsafe.Slice(flags, count)
	for i := 0; i < count; i++ {
		ev := Event{Path: C.GoString(pathSlice[i]), Flags: uint32(flagSlice[i])}
		select {
		case s.events <- ev:
		default:
			s.dropped.Add(1)
		}
	}
}
