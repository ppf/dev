package inbox

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// A non-nil plan reserves the review before output, even if no usable item was found.
type morningPlan struct {
	ID            int    `json:"id"`
	Added         int64  `json:"added"`
	Created       int64  `json:"created"`
	DetailsSHA256 string `json:"details_sha256"`
}

func planItem(list todo.List, date string) (todo.Shown, bool) {
	var found todo.Shown
	if list.Moved != "" {
		return found, false
	}
	for _, it := range list.Items {
		if it.Text != "Rano "+date {
			continue
		}
		if found.ID != 0 {
			return todo.Shown{}, false
		}
		found = it
	}
	for _, done := range list.Finished {
		if done.Text != "Rano "+date {
			continue
		}
		if found.ID != 0 {
			return todo.Shown{}, false
		}
		found = done.Shown()
		found.Created, found.Added = done.Created, done.Added
	}
	if found.ID <= 0 || found.Created <= 0 || found.Added <= 0 ||
		found.On != todo.Boss || found.Session != nil || found.Quiet || len(found.Options) != 0 ||
		found.HandOn != nil || found.Origin != nil || strings.TrimSpace(found.Details) == "" {
		return todo.Shown{}, false
	}
	return found, true
}

func planRevision(it todo.Shown) morningPlan {
	return morningPlan{ID: it.ID, Added: it.Added, Created: it.Created, DetailsSHA256: ExactSum(it.Details)}
}

// A later restart or someone else's close cannot undo a same-day manager veto.
func morningVetoes(socket string, now time.Time, records []sidebar.Ended, bad, err error) string {
	const hold = "Closure history uncertain. Do not start any boss automatically."
	if bad != nil || err != nil {
		return hold
	}
	date := now.Format(time.DateOnly)
	var names []string
	for _, r := range records {
		if r.Session == "" || r.At.IsZero() || r.At.After(now) {
			return hold
		}
		if r.ClosedBy != Manager {
			continue
		}
		if r.Socket == "" {
			return hold
		}
		if r.Socket == socket && r.At.In(now.Location()).Format(time.DateOnly) == date {
			names = append(names, r.Session)
		}
	}
	if len(names) == 0 {
		return "Verify closure history before any automatic start. If unsure, hold."
	}
	slices.Sort(names)
	return fmt.Sprintf("Do not restart these bosses automatically today (manager close): %q. Verify current history too. If unsure, hold.", slices.Compact(names))
}

const dayReplay = "[dev] Do not repeat this morning review. Reconcile outcomes manually. No consent was given."

func (t dayTarget) prepareMorning(c *tmux.Client, prompt string, now time.Time) (string, error) {
	date := now.Format(time.DateOnly)
	if !strings.HasPrefix(prompt, dayPrefix+date+" ") {
		return dayReplay, nil
	}
	list, err := todo.CardSnapshot(c, t.pane, now)
	if err != nil {
		return "", err
	}
	it, ok := planItem(list, date)
	var plan morningPlan
	first := "Missing, closed or ambiguous plan. Report it, review lists manually and do not start bosses automatically."
	if ok && !it.Done {
		plan = planRevision(it)
		first = fmt.Sprintf("First read dev todo show --print manager %d --question %q and verify revision %d with dev todo --json. If it changed, stop and reconcile.", it.ID, it.Text, it.Added)
	}
	records, bad, archiveErr := sidebar.Records()
	veto := morningVetoes(t.boss.socket, now, records, bad, archiveErr)
	b := t.boss.Box
	path := b.dayPath(date)
	if _, err := t.checkOwner(c); err != nil {
		return "", err
	}
	lock, err := lockPath(path)
	if err != nil {
		return "", err
	}
	defer lock.Close()
	d, err := readDay(path, date)
	if err != nil {
		return "", err
	}
	if !d.matches(b, t.pane, t.conversation, prompt) || !d.Received {
		return "", errDayOwner
	}
	if d.Plan != nil || d.Effect != "pending" {
		return dayReplay, nil
	}
	d.Plan = &plan
	if err := writeDurableJSON(path, d); err != nil {
		return "", err
	}
	return "[dev] Morning review " + date + ". " + first + " Follow dev agent skill dev-agents-manager. " + veto + " This gives no consent. Report unverified effects.", nil
}

// DoneBy identifies the list owner for agent ticks. It cannot prove who acted or what happened.
func (d managerDay) hasPlanResult(list todo.List) bool {
	it, ok := planItem(list, d.Date)
	return ok && d.Plan != nil && *d.Plan == planRevision(it) && it.Done && it.DoneBy == Manager && strings.TrimSpace(it.Result) != ""
}

func (b Box) priorMorning(c *tmux.Client, pane string, now time.Time, status error) (string, error) {
	if !errors.Is(status, errDayPending) {
		return morningStatus(status)
	}
	date := now.Format(time.DateOnly)
	d, err := readDay(b.dayPath(date), date)
	if err != nil {
		return "", err
	}
	if d.Socket == b.socket && d.Plan != nil && d.Plan.ID != 0 {
		list, err := todo.CardSnapshot(c, pane, now)
		if err != nil {
			return "", errors.Join(status, err)
		}
		if d.hasPlanResult(list) {
			return fmt.Sprintf("manager morning completion pending: result present on #%d, author and effects unverified. Inspect dev todo --json before retrying", d.Plan.ID), nil
		}
	}
	return morningStatus(status)
}
