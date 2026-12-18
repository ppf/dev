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

// before reports that since, in now's zone, came before the schedule's time on date.
func (d Definition) before(since time.Time, date string, now time.Time) bool {
	_, at := d.clock()
	return wallBefore(since, date+" "+at, now)
}

// wallBefore reports that since, in now's zone, came before due, a local date and time.
func wallBefore(since time.Time, due string, now time.Time) bool {
	return since.In(now.Location()).Format(dateLayout+" "+timeLayout) < due
}

// DueOn reports whether the time of now's local date has come. It compares wall clocks, so an hour the clock change
// skips is due right after it, and a repeated one stays the same date's. since is the latest approval or switching on:
// one at or after the time waits for the next.
func (d Definition) DueOn(now, since time.Time) (date string, due bool) {
	date = now.Format(dateLayout)
	_, at := d.clock()
	return date, d.runsOn(now) && now.Format(timeLayout) >= at && d.before(since, date, now)
}

// previous is the latest scheduled local date before now's, "" when since came after it.
func (d Definition) previous(now, since time.Time) string {
	for back := 1; back <= 7; back++ {
		if t := noon(now, -back); d.runsOn(t) {
			if date := t.Format(dateLayout); d.before(since, date, now) {
				return date
			}
			return ""
		}
	}
	return ""
}

// Next is the next scheduled local date and time after now; today's only while its time is still ahead.
func (d Definition) Next(now time.Time) string {
	_, at := d.clock()
	for ahead := 0; ; ahead++ {
		if t := noon(now, ahead); d.runsOn(t) && (ahead > 0 || now.Format(timeLayout) < at) {
			return t.Format(dateLayout) + " " + at
		}
	}
}
