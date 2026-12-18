package stateclean

import (
	"time"

	sysunix "golang.org/x/sys/unix"
)

// Drift is how far the wall clock may move apart from the time since boot before passes stop.
const Drift = time.Hour

// SinceBoot is the time since boot, time asleep included.
func SinceBoot() (time.Duration, error) {
	var ts sysunix.Timespec
	if err := sysunix.ClockGettime(bootClock, &ts); err != nil {
		return 0, err
	}
	return time.Duration(ts.Nano()), nil
}

// Guard holds passes while the wall clock is set apart, by over Drift, from where it was at the first pass against
// the time since boot, so a clock set ahead moves nothing.
type Guard struct {
	offset time.Duration // wall time less time since boot at the first pass
	set    bool
}

// Off is how far the wall clock moved apart at wall and boot (SinceBoot) when that is over Drift, else 0.
func (g *Guard) Off(wall time.Time, boot time.Duration) time.Duration {
	offset := time.Duration(wall.UnixNano()) - boot
	if !g.set {
		g.offset, g.set = offset, true
	}
	if d := offset - g.offset; d > Drift || d < -Drift {
		return d
	}
	return 0
}
