//go:build darwin

package vm

import (
	"errors"
	"fmt"
	"strconv"

	"golang.org/x/sys/unix"
)

// statZombie is SZOMB of <sys/proc.h>: the process has exited and is not
// reaped yet. It holds nothing any more, so it counts as gone.
const statZombie = 5

// processIdentity is the start time of the process the kernel keeps in its
// process table (kinfo_proc.p_starttime). It is fixed for the life of a
// process, independent of its name and of later wall-clock steps.
func processIdentity(pid int) (string, error) {
	ki, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		// For a missing PID the kernel answers with no data, which the
		// wrapper reports as EIO or ESRCH.
		if !pidExists(pid) {
			return "", errProcessGone
		}
		return "", fmt.Errorf("sysctl kern.proc.pid: %w", err)
	}
	if int(ki.Proc.P_pid) != pid || ki.Proc.P_stat == statZombie {
		return "", errProcessGone
	}
	tv := ki.Proc.P_starttime
	if tv.Sec == 0 && tv.Usec == 0 {
		return "", errors.New("kernel reported no process start time")
	}
	return "darwin:" + strconv.Itoa(pid) + ":" + strconv.FormatInt(tv.Sec, 10) + "." + strconv.FormatInt(int64(tv.Usec), 10), nil
}
