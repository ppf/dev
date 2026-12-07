package desktop

import (
	"time"

	"golang.org/x/sys/unix"
)

// ProcStart is when process pid started, to the second.
func ProcStart(pid int) (time.Time, bool) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid {
		return time.Time{}, false
	}
	return time.Unix(kp.Proc.P_starttime.Sec, 0), true
}
