// proctable_darwin.go reads the whole process table with one
// sysctl(kern.proc.all) call. Measured on the target Mac (~800 processes):
// about 0.3 ms, versus tens of milliseconds for forking `ps`. This is why the
// hook and status line can afford to run on every prompt.
package session

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// LoadProcTable returns every process on the machine. Names are the kernel's
// p_comm: the executable file name truncated to 16 bytes ("claude.exe",
// "fseventsd"), not argv[0].
func LoadProcTable() (ProcTable, error) {
	list, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return nil, fmt.Errorf("sysctl kern.proc.all: %w", err)
	}
	table := make(ProcTable, len(list))
	for _, k := range list {
		p := Proc{
			PID:       int(k.Proc.P_pid),
			PPID:      int(k.Eproc.Ppid),
			StartedAt: time.Unix(k.Proc.P_starttime.Sec, int64(k.Proc.P_starttime.Usec)*1000),
			Name:      unix.ByteSliceToString(k.Proc.P_comm[:]),
		}
		table[p.PID] = p
	}
	return table, nil
}
