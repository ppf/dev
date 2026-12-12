package desktop

import (
	"time"

	"golang.org/x/sys/unix"
)

// ProcStart is when process pid started, to the second.
func ProcStart(pid int) (time.Time, bool) {
	kp, ok := proc(pid)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(kp.Proc.P_starttime.Sec, 0), true
}

// P_stat values, from sys/proc.h
const (
	stopped = 4
	zombie  = 5
)

// ProcReads is whether process pid gets the keys typed in its terminal: alive, not stopped and in the foreground there.
// started is when it did, to the second.
func ProcReads(pid int) (started time.Time, ok bool) {
	kp, ok := proc(pid)
	if !ok || kp.Proc.P_stat == stopped || kp.Proc.P_stat == zombie || kp.Eproc.Pgid != kp.Eproc.Tpgid {
		return time.Time{}, false
	}
	return time.Unix(kp.Proc.P_starttime.Sec, 0), true
}

func proc(pid int) (*unix.KinfoProc, bool) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(kp.Proc.P_pid) != pid {
		return nil, false
	}
	return kp, true
}
