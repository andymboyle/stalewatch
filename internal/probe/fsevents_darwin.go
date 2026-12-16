// fsevents_darwin.go is the only cgo in stalewatch: a minimal FSEvents stream
// against CoreServices, used by the delivery probes. It deliberately uses the real
// FSEvents API (FSEventStreamCreate) because the point is to test fseventsd; a
// kqueue watcher (what fsnotify uses on macOS) never talks to fseventsd and would
// prove nothing.
//
// Shape: OpenStream starts one stream on a directory with file-level events and
// no coalescing delay, delivered on a private serial dispatch queue (no run loop).
//
// Scheduling and fseventsd restarts: the daemon keeps one of these open for hours
// (the canary), in a long-running process, which is exactly the kind of stream
// that can go deaf when fseventsd restarts. docs/COMPATIBILITY.md measured on
// macOS 14.6 that streams scheduled on a secondary thread's CFRunLoop go
// permanently deaf, while streams delivered on a dispatch queue survive even
// when the main thread never services the main queue (the
// native-fsevents-dispatch-nomain row, which is this shape: the Go runtime never
// runs a CFRunLoop or dispatch_main). So the dispatch queue below is deliberate;
// do not move it to FSEventStreamScheduleWithRunLoop. The daemon still re-opens
// the canary after every restart (internal/daemon/probes.go probeCycle).
// The C callback hands each event path to goStreamEvent, which looks the Stream up
// by id in a package registry (a missing id, e.g. a callback racing Close, is
// ignored rather than panicking as a stale cgo.Handle would) and records the time it first saw each *expected* basename.
// Only expected names are recorded so the map stays bounded no matter how many
// unrelated events arrive (including the delete events of earlier probe files).
package probe

/*
#cgo LDFLAGS: -framework CoreServices
#include <CoreServices/CoreServices.h>
#include <dispatch/dispatch.h>
#include <stdint.h>
#include <stdlib.h>

extern void goStreamEvent(uintptr_t handle, char *path);

static dispatch_queue_t stalewatchQueue = NULL;

static void stalewatchCallback(ConstFSEventStreamRef ref, void *info, size_t n, void *paths,
                               const FSEventStreamEventFlags flags[], const FSEventStreamEventId ids[]) {
	char **p = (char **)paths;
	for (size_t i = 0; i < n; i++) {
		goStreamEvent((uintptr_t)info, p[i]);
	}
}

// stalewatchStart creates and starts a stream; returns NULL on failure.
static FSEventStreamRef stalewatchStart(const char *path, uintptr_t handle) {
	if (stalewatchQueue == NULL) {
		stalewatchQueue = dispatch_queue_create("dev.stalewatch.probe", DISPATCH_QUEUE_SERIAL);
	}
	CFStringRef s = CFStringCreateWithCString(NULL, path, kCFStringEncodingUTF8);
	if (s == NULL) {
		return NULL;
	}
	CFArrayRef arr = CFArrayCreate(NULL, (const void **)&s, 1, &kCFTypeArrayCallBacks);
	FSEventStreamContext ctx = {0, (void *)handle, NULL, NULL, NULL};
	FSEventStreamRef ref = FSEventStreamCreate(NULL, stalewatchCallback, &ctx, arr,
		kFSEventStreamEventIdSinceNow, 0.0,
		kFSEventStreamCreateFlagFileEvents | kFSEventStreamCreateFlagNoDefer);
	CFRelease(arr);
	CFRelease(s);
	if (ref == NULL) {
		return NULL;
	}
	FSEventStreamSetDispatchQueue(ref, stalewatchQueue);
	if (!FSEventStreamStart(ref)) {
		FSEventStreamInvalidate(ref);
		FSEventStreamRelease(ref);
		return NULL;
	}
	return ref;
}

static void stalewatchStop(FSEventStreamRef ref) {
	FSEventStreamStop(ref);
	FSEventStreamInvalidate(ref);
	FSEventStreamRelease(ref);
}
*/
import "C"

import (
	"fmt"
	"path/filepath"
	"sync"
	"time"
	"unsafe"
)

// registry maps the id passed to C as the stream context back to its Stream.
var (
	registryMu sync.Mutex
	registry   = map[uintptr]*Stream{}
	nextID     uintptr
)

// Stream is one live FSEvents stream. It implements Watcher.
type Stream struct {
	id  uintptr
	ref C.FSEventStreamRef

	mu       sync.Mutex
	expected map[string]time.Time // basename -> first event time (zero until seen)
}

// OpenStream starts an FSEvents stream on dir. It matches OpenFunc.
func OpenStream(dir string) (Watcher, error) {
	s := &Stream{expected: map[string]time.Time{}}
	registryMu.Lock()
	nextID++
	s.id = nextID
	registry[s.id] = s
	registryMu.Unlock()
	cpath := C.CString(dir)
	defer C.free(unsafe.Pointer(cpath))
	ref := C.stalewatchStart(cpath, C.uintptr_t(s.id))
	if ref == nil {
		unregister(s.id)
		return nil, fmt.Errorf("FSEventStreamCreate/Start failed for %s", dir)
	}
	s.ref = ref
	return s, nil
}

// Expect starts recording events for a basename.
func (s *Stream) Expect(name string) {
	s.mu.Lock()
	s.expected[name] = time.Time{}
	s.mu.Unlock()
}

// SeenAt returns when the first event for an expected name arrived.
func (s *Stream) SeenAt(name string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.expected[name]
	return t, ok && !t.IsZero()
}

// Forget stops recording a name; later events for it are ignored.
func (s *Stream) Forget(name string) {
	s.mu.Lock()
	delete(s.expected, name)
	s.mu.Unlock()
}

// Close stops and releases the stream and drops it from the registry.
func (s *Stream) Close() {
	if s.ref != nil {
		C.stalewatchStop(s.ref)
		s.ref = nil
		unregister(s.id)
	}
}

func unregister(id uintptr) {
	registryMu.Lock()
	delete(registry, id)
	registryMu.Unlock()
}

func (s *Stream) record(path string) {
	name := filepath.Base(path)
	now := time.Now()
	s.mu.Lock()
	if t, ok := s.expected[name]; ok && t.IsZero() {
		s.expected[name] = now
	}
	s.mu.Unlock()
}

//export goStreamEvent
func goStreamEvent(handle C.uintptr_t, path *C.char) {
	registryMu.Lock()
	s, ok := registry[uintptr(handle)]
	registryMu.Unlock()
	if !ok {
		return
	}
	s.record(C.GoString(path))
}
