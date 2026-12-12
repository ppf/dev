//go:build !darwin

package desktop

import (
	"syscall"
	"time"
)

// ProcStart is unknown off macOS: a live file is checked by its pid alone.
func ProcStart(int) (time.Time, bool) { return time.Time{}, false }

// ProcReads is, off macOS, only whether process pid is alive; when it started isn't known.
func ProcReads(pid int) (started time.Time, ok bool) {
	return time.Time{}, pid > 0 && syscall.Kill(pid, 0) == nil
}
