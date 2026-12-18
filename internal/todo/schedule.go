package todo

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Item priority levels. PriorityNormal is stored as "" so JSON omits the default.
const (
	PriorityHigh   = "high"
	PriorityNormal = "normal"
	PriorityLow    = "low"
)

// ClearDate is a StartAt or Due sentinel for Replace that clears the stored date.
const ClearDate int64 = -1

// ParsePriority validates an explicit --priority value ("high", "normal", "low"), case-insensitively.
func ParsePriority(s string) (string, error) {
	switch p := strings.ToLower(strings.TrimSpace(s)); p {
	case PriorityHigh, PriorityNormal, PriorityLow:
		return p, nil
	default:
		return "", fmt.Errorf("priority %q: want high, normal or low", s)
	}
}

// normalizePriority validates p and maps PriorityNormal to "" for omitempty storage.
func normalizePriority(p string) (string, error) {
	p = strings.ToLower(strings.TrimSpace(p))
	switch p {
	case "", PriorityNormal:
		return "", nil
	case PriorityHigh, PriorityLow:
		return p, nil
	default:
		return "", fmt.Errorf("priority %q: want high, normal or low", p)
	}
}

// priorityRank orders priorities for urgency sorting: high (0) < normal (1) < low (2).
func priorityRank(p string) int {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case PriorityHigh:
		return 0
	case PriorityLow:
		return 2
	default:
		return 1
	}
}

// ParseStart reads a --start date/time in now's location: "15:30" today, "2026-12-15" the start of that day (00:00),
// or "2026-12-15 09:00".
func ParseStart(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	loc := now.Location()
	if t, err := time.ParseInLocation("15:04", s, loc); err == nil {
		y, m, d := now.Date()
		return time.Date(y, m, d, t.Hour(), t.Minute(), 0, 0, loc), nil
	}
	if t, err := time.ParseInLocation(time.DateOnly, s, loc); err == nil {
		return t, nil
	}
	if t, err := time.ParseInLocation(UntilLayout, s, loc); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("start %q: want 15:30, 2026-11-16 or \"2026-11-16 10:00\"", s)
}

// ParseDue reads a --due deadline in now's location: "15:30" today, "2026-12-15" the end of that day,
// or "2026-12-15 10:00".
func ParseDue(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	loc := now.Location()
	if t, err := time.ParseInLocation("15:04", s, loc); err == nil {
		y, m, d := now.Date()
		return time.Date(y, m, d, t.Hour(), t.Minute(), 0, 0, loc), nil
	}
	if t, err := time.ParseInLocation(time.DateOnly, s, loc); err == nil {
		return t.AddDate(0, 0, 1), nil
	}
	if t, err := time.ParseInLocation(UntilLayout, s, loc); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("due %q: want 15:30, 2026-11-16 or \"2026-11-16 10:00\"", s)
}

// FormatStart formats a StartAt unix timestamp in loc (time.Local when nil): date-only when at midnight, else UntilLayout.
func FormatStart(unix int64, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	t := time.Unix(unix, 0).In(loc)
	if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 {
		return t.Format(time.DateOnly)
	}
	return t.Format(UntilLayout)
}

// FormatDue formats a Due unix timestamp in loc (time.Local when nil): previous calendar day when at midnight
// (end-of-day from ParseDue), else UntilLayout.
func FormatDue(unix int64, loc *time.Location) string {
	if loc == nil {
		loc = time.Local
	}
	t := time.Unix(unix, 0).In(loc)
	if t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0 {
		return t.AddDate(0, 0, -1).Format(time.DateOnly)
	}
	return t.Format(UntilLayout)
}

// normalizeSchedule validates and normalizes Priority, StartAt and Due on it.
func (it *Item) normalizeSchedule() error {
	p, err := normalizePriority(it.Priority)
	if err != nil {
		return err
	}
	it.Priority = p
	if it.StartAt < 0 {
		return errors.New("start date must be positive")
	}
	if it.Due < 0 {
		return errors.New("due date must be positive")
	}
	if it.StartAt > 0 && it.Due > 0 && it.StartAt > it.Due {
		return fmt.Errorf("start %s is after due %s", FormatStart(it.StartAt, nil), FormatDue(it.Due, nil))
	}
	if it.StartAt > 0 && it.Until > 0 && it.StartAt > it.Until {
		return fmt.Errorf("start %s is after until %s", FormatStart(it.StartAt, nil), time.Unix(it.Until, 0).Format(UntilLayout))
	}
	return nil
}

// Scheduled reports an open item whose StartAt is still in the future at now.
func (it Shown) Scheduled(now time.Time) bool {
	return !it.Done && it.StartAt != 0 && it.StartAt > now.Unix()
}

// deadline is the item's earliest deadline between Due and Until (0 for none).
func (it Shown) deadline() int64 {
	if it.Due != 0 && it.Until != 0 {
		return min(it.Due, it.Until)
	}
	return cmp.Or(it.Due, it.Until)
}

// compareUrgency orders active items for boss start/reminder lists:
// overdue (earliest deadline first) -> priority (high -> normal -> low) -> nearest upcoming deadline -> stable order.
func compareUrgency(a, b Shown) int {
	if a.Overdue != b.Overdue {
		if a.Overdue {
			return -1
		}
		return 1
	}
	if a.Overdue && b.Overdue {
		if d := cmp.Compare(a.deadline(), b.deadline()); d != 0 {
			return d
		}
	}
	if p := cmp.Compare(priorityRank(a.Priority), priorityRank(b.Priority)); p != 0 {
		return p
	}
	da, db := a.deadline(), b.deadline()
	if (da != 0) != (db != 0) {
		if da != 0 {
			return -1
		}
		return 1
	}
	if da != 0 && db != 0 {
		if d := cmp.Compare(da, db); d != 0 {
			return d
		}
	}
	return 0
}

// Deadline is the item's earliest deadline between Due and Until (0 for none).
func (it Shown) Deadline() int64 { return it.deadline() }

// CompareUrgency orders active items by urgency:
// overdue (earliest deadline first) -> priority (high -> normal -> low) -> nearest upcoming deadline -> 0.
func CompareUrgency(a, b Shown) int { return compareUrgency(a, b) }

// SetSchedule updates priority, start_at and due on open item id while its text still matches text.
// Empty priority leaves priority unchanged; "normal" resets it to default.
// startAt or due == 0 leaves the field unchanged; ClearDate clears it; positive unix seconds sets it.
func (s Store) SetSchedule(id int, text, priority string, startAt, due int64, now time.Time) error {
	return s.SetScheduleFrom(id, text, priority, startAt, due, nil, now)
}

// SetScheduleFrom is SetSchedule, refused unless the start date is still from (0 for none; nil: any) or startAt already.
func (s Store) SetScheduleFrom(id int, text, priority string, startAt, due int64, from *int64, now time.Time) error {
	return s.update(now, refusing(func(f *file) error {
		i := slices.IndexFunc(f.Items, func(it Item) bool { return it.ID == id && it.Done == 0 })
		switch {
		case i < 0:
			return fmt.Errorf("no open item %d", id)
		case f.Items[i].Text != text:
			return fmt.Errorf("item %d is %q now, not %q: look at the list again", id, f.Items[i].Text, text)
		case from != nil && f.Items[i].StartAt != *from && (startAt == 0 || f.Items[i].StartAt != max(startAt, 0)):
			return fmt.Errorf("item %d's start date changed since: look at the list again", id)
		}
		it := f.Items[i]
		if priority != "" {
			p, err := ParsePriority(priority)
			if err != nil {
				return err
			}
			it.Priority = p
		}
		switch {
		case startAt == ClearDate:
			it.StartAt = 0
		case startAt != 0:
			it.StartAt = startAt
		}
		switch {
		case due == ClearDate:
			it.Due = 0
		case due != 0:
			it.Due = due
		}
		if err := it.normalizeSchedule(); err != nil {
			return err
		}
		prevHash := ContentHash(resolveItemPartOf(f.Items, f.Items[i]))
		f.Items[i] = it
		clearStaleBotStart(f.Items, i, prevHash)
		return nil
	}))
}
