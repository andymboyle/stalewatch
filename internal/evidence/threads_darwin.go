// threads_darwin.go lists one process's threads with libproc: each thread's id,
// name (pthread_setname_np) and CPU time. It is the cheap half of watcher
// detection (sample.go is the expensive half) and the whole of the proof-of-life
// check: the daemon calls ListThreads for every pre-restart process of a
// deaf-classed runtime on every poll.
//
// proc_pidinfo(PROC_PIDLISTTHREADIDS) and proc_pidinfo(PROC_PIDTHREADID64INFO)
// work without root and without a task port for the user's own processes,
// hardened ones included (measured on macOS 14.6). One call per thread; a
// process with 30 threads takes well under a millisecond.
//
// Thread ids are the 64-bit ids the kernel assigns system-wide in increasing
// order; `sample` prints the same ids ("Thread_181822459"), which is how a
// thread found in a sample is followed with libproc afterwards.
package evidence

/*
#include <errno.h>
#include <libproc.h>
#include <stdint.h>
#include <string.h>
#include <sys/proc_info.h>

#ifndef PROC_PIDLISTTHREADIDS
#define PROC_PIDLISTTHREADIDS 28
#endif
#ifndef PROC_PIDTHREADID64INFO
#define PROC_PIDTHREADID64INFO 15
#endif

// swThreadIDs fills ids (room for cap entries) and returns how many it wrote,
// or -errno on failure.
static int swThreadIDs(int pid, uint64_t *ids, int cap) {
	int r = proc_pidinfo(pid, PROC_PIDLISTTHREADIDS, 0, ids, cap * (int)sizeof(uint64_t));
	if (r <= 0) {
		return errno != 0 ? -errno : -ESRCH;
	}
	return r / (int)sizeof(uint64_t);
}

// swThreadInfo reads one thread's name (NUL-terminated, at most 63 bytes) and
// user+system CPU time in nanoseconds. Returns 0, or -errno on failure (the
// thread exited between the two calls).
static int swThreadInfo(int pid, uint64_t tid, char *name, uint64_t *cpu) {
	struct proc_threadinfo ti;
	memset(&ti, 0, sizeof(ti));
	int r = proc_pidinfo(pid, PROC_PIDTHREADID64INFO, tid, &ti, sizeof(ti));
	if (r <= 0) {
		return errno != 0 ? -errno : -ESRCH;
	}
	strncpy(name, ti.pth_name, 63);
	name[63] = 0;
	*cpu = ti.pth_user_time + ti.pth_system_time;
	return 0;
}
*/
import "C"

import (
	"fmt"
	"syscall"
	"unsafe"
)

// ListThreads returns pid's threads in kernel order (oldest first). A thread
// that exits between listing and reading is skipped. The error is non-nil when
// the process is gone or not readable.
func ListThreads(pid int) ([]Thread, error) {
	size := 256
	var ids []C.uint64_t
	n := 0
	for {
		ids = make([]C.uint64_t, size)
		n = int(C.swThreadIDs(C.int(pid), &ids[0], C.int(size)))
		if n < 0 {
			return nil, fmt.Errorf("proc_pidinfo list threads of pid %d: %w", pid, syscall.Errno(-n))
		}
		if n < size {
			break
		}
		size *= 2 // the buffer was full: there may be more threads
	}
	out := make([]Thread, 0, n)
	var name [64]C.char
	for i := 0; i < n; i++ {
		var cpu C.uint64_t
		if C.swThreadInfo(C.int(pid), ids[i], &name[0], &cpu) != 0 {
			continue
		}
		out = append(out, Thread{
			ID:    uint64(ids[i]),
			Name:  C.GoString((*C.char)(unsafe.Pointer(&name[0]))),
			CPUNs: uint64(cpu),
		})
	}
	return out, nil
}
