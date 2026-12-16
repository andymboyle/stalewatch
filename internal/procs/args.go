// args.go lists every one of the user's processes with its full command line in
// one ps call. The quiet-moment rule (internal/autorestart/busy.go) and the
// service bouncer (internal/services) match command lines against configured
// patterns, which the name-only ListUser cannot do.
package procs

import (
	"fmt"
	"os/exec"
	"strconv"
)

// ListUserArgs returns pid -> (start time, command line) for every process whose
// real uid is uid.
func ListUserArgs(uid int) (map[int]ArgsLine, error) {
	out, err := exec.Command("/bin/ps", "-x", "-U", strconv.Itoa(uid), "-o", "pid=,lstart=,args=").Output()
	if err != nil {
		return nil, fmt.Errorf("ps args for uid %d: %w", uid, err)
	}
	return ParseArgs(string(out)), nil
}
