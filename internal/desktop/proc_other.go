//go:build !darwin

package desktop

import "time"

// ProcStart is unknown off macOS: a live file is checked by its pid alone.
func ProcStart(int) (time.Time, bool) { return time.Time{}, false }
