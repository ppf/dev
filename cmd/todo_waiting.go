package cmd

import (
	"cmp"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/serve"
	"github.com/ppf/dev/internal/sidebar"
	"github.com/ppf/dev/internal/tmux"
	"github.com/ppf/dev/internal/todo"
)

// nothingWaits is printed only when every list was read and none holds an item waiting on the user.
const nothingWaits = "Nic na Ciebie nie czeka."

// printWaiting prints, in Polish, each open item of every dev boss's list, closed bosses' too, that waits on the user,
// one line each, then each terminal prompt none of them stands for. What it couldn't read, and asks the manager doesn't see (withoutBotAsks), is a line of its own.
func printWaiting(out, stderr io.Writer, c *tmux.Client) error {
	now := time.Now()
	all, err := todoAll(c, stderr, now, true, false, false)
	if err != nil {
		return err
	}
	shown, err := withoutBotAsks(c, all)
	if err != nil {
		return err
	}
	var lines, warnings []string
	seen := map[string]int{}
	for _, bl := range shown {
		items := waitingItems(bl, now)
		seen[bl.Boss] = len(items)
		for _, it := range items {
			lines = append(lines, waitingLine(bl, it, now))
		}
	}
	n := 0
	for _, bl := range all {
		waiting := len(waitingItems(bl, now))
		n += waiting
		if hidden := waiting - seen[bl.Boss]; hidden > 0 {
			lines = append(lines, fmt.Sprintf("- %s: pytania w OpenBot: %d", bl.Boss, hidden))
		}
		if bl.Error != "" {
			warnings = append(warnings, "⚠ "+bl.Boss+": nie odczytano listy ("+oneLine(bl.Error)+")")
		} else if workersUnread(bl) {
			warnings = append(warnings, "⚠ "+bl.Boss+": nie odczytano stanu workerów, któryś może czekać na Ciebie")
		}
	}
	prompts := newDialogs(c, "")
	prompts.held = heldElsewhere
	dialogs, err := prompts.list()
	if err != nil {
		fmt.Fprintln(stderr, "⚠ dev todo: the terminal prompts not read: "+err.Error())
		warnings = append(warnings, "⚠ nie odczytano pytań z terminala, któreś może czekać na Ciebie")
	}
	for _, d := range loosePrompts(all, dialogs, now) {
		n++
		where := "pytanie z terminala"
		if len(d.Questions) > 0 {
			where = "pytanie na stronie managera"
		}
		lines = append(lines, fmt.Sprintf("- %s: %s: %s", d.Session, where, oneLine(cmp.Or(d.Title, d.Tool))))
	}
	switch {
	case n > 0:
		lines = append([]string{fmt.Sprintf("Czeka na Ciebie: %d", n)}, lines...)
	case len(warnings) == 0:
		lines = []string{nothingWaits}
	}
	_, err = fmt.Fprintln(out, strings.Join(append(lines, warnings...), "\n"))
	return err
}

// waitingItems are bl's open items that wait on the user (todo.Shown.WaitsOnUser).
func waitingItems(bl bossList, now time.Time) []todo.Shown {
	var items []todo.Shown
	for _, it := range bl.Items {
		if it.WaitsOnUser(now) {
			items = append(items, it)
		}
	}
	return items
}

// itemHolds reports item it, waiting on the user, waiting by dialog d, so the two are one matter. manager.js counts by
// the same rule (promptHolds).
func itemHolds(it todo.Shown, d serve.LiveDialog) bool {
	return it.Status == todo.StatusBlocked && it.StatusOn == d.Session ||
		it.Asking && d.Session == sidebar.Manager && d.Tool == agent.AskUserQuestion
}

// loosePrompts are the open dialogs no waiting item of lists stands for.
func loosePrompts(lists []bossList, dialogs []serve.LiveDialog, now time.Time) []serve.LiveDialog {
	return slices.DeleteFunc(slices.Clone(dialogs), func(d serve.LiveDialog) bool {
		return slices.ContainsFunc(lists, func(bl bossList) bool {
			return slices.ContainsFunc(waitingItems(bl, now), func(it todo.Shown) bool { return itemHolds(it, d) })
		})
	})
}

// workersUnread reports an open item of bl with no status: it is on a worker whose state couldn't be read.
func workersUnread(bl bossList) bool {
	for _, it := range bl.Items {
		if !it.Done && !it.Quiet && it.Status == "" {
			return true
		}
	}
	return false
}

func waitingLine(bl bossList, it todo.Shown, now time.Time) string {
	var tags []string
	switch {
	case it.Status == todo.StatusBlocked:
		tags = append(tags, "worker "+it.StatusOn+" czeka na Ciebie")
	case it.StartLate:
		tags = append(tags, "start nieodebrany")
	case len(it.Options) > 0:
		tags = append(tags, "decyzja")
	case it.Doing != nil:
		tags = append(tags, "robisz to")
	}
	if it.StartAt > now.Unix() {
		tags = append(tags, "od "+todo.FormatStart(it.StartAt, now.Location()))
	}
	if it.Overdue {
		tags = append(tags, "po terminie")
	}
	if bl.Closed {
		tags = append(tags, "boss zamknięty")
	}
	line := fmt.Sprintf("- %s #%d: %s", bl.Boss, it.ID, oneLine(it.Text))
	if len(tags) > 0 {
		line += " (" + strings.Join(tags, ", ") + ")"
	}
	return line
}
