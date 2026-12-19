package routines

import (
	"strings"
	"time"
)

const (
	dateLayout = "2006-01-02"
	timeLayout = "15:04"
)

// clock splits the schedule into its day ("daily" or a weekday) and its HH:MM.
func (d Definition) clock() (day, at string) {
	day, at, _ = strings.Cut(d.Schedule, " ")
	return day, at
}

func (d Definition) runsOn(t time.Time) bool {
	day, _ := d.clock()
	return day == "daily" || t.Format("Mon") == day
}

// noon of t's local date moved by days: midday exists in every zone, whatever the clock changes do.
func noon(t time.Time, days int) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day()+days, 12, 0, 0, 0, t.Location())
}

// on is the instant of the schedule's time on day's local date: the first one when the clock change repeats it, the first
// valid minute after it when the change skips it.
func (d Definition) on(day time.Time) time.Time {
	_, at := d.clock()
	hm, _ := time.Parse(timeLayout, at)
	wall := time.Date(day.Year(), day.Month(), day.Day(), hm.Hour(), hm.Minute(), 0, 0, time.UTC)
	offset := func(t time.Time) time.Duration {
		_, sec := t.In(day.Location()).Zone()
		return time.Duration(sec) * time.Second
	}
	// The zone's offsets on both sides of a change near wall; the greater one gives the earlier instant
	a, b := offset(wall.Add(-24*time.Hour)), offset(wall.Add(24*time.Hour))
	for _, o := range []time.Duration{max(a, b), min(a, b)} {
		if t := wall.Add(-o); offset(t) == o {
			return t.In(day.Location())
		}
	}
	// Skipped: read with the greater offset it falls before the change
	_, change := wall.Add(-max(a, b)).In(day.Location()).ZoneBounds()
	return change
}

// DueOn is when the schedule's time of now's local date is, and whether it has come. since is the latest approval or
// switching on: one at or after the time waits for the next.
func (d Definition) DueOn(now, since time.Time) (at time.Time, due bool) {
	at = d.on(now)
	return at, d.runsOn(now) && !now.Before(at) && since.Before(at)
}

// previous is the latest scheduled time before now's local date; ok is false when since came at or after it.
func (d Definition) previous(now, since time.Time) (at time.Time, ok bool) {
	for back := 1; back <= 7; back++ {
		if t := noon(now, -back); d.runsOn(t) {
			at = d.on(t)
			return at, since.Before(at)
		}
	}
	return at, false
}

// Next is the next scheduled local date and time after now; today's only while its time is still ahead.
func (d Definition) Next(now time.Time) string {
	for ahead := 0; ; ahead++ {
		if t := noon(now, ahead); d.runsOn(t) && now.Before(d.on(t)) {
			return d.due(t)
		}
	}
}

// due is the schedule's time on day's local date, for people.
func (d Definition) due(day time.Time) string {
	_, at := d.clock()
	return day.Format(dateLayout) + " " + at
}
