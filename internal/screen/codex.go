package screen

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
)

// CodexIdle reports Codex's empty input box at the bottom of its captured screen (capture-pane -e), whatever
// height its footer has: the last "›" line holds only Codex's placeholder, drawn dim (SGR 2). A draft, a working
// Codex or a dialog (trust, login) shows other text there, a draft in the normal intensity.
func CodexIdle(capture string) bool {
	lines := strings.Split(capture, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		plain := strings.TrimSpace(ansi.Strip(lines[i]))
		if !strings.HasPrefix(plain, "›") {
			continue
		}
		_, after, _ := strings.Cut(lines[i], "›")
		// The prompt may be bold-wrapped before it; the placeholder text is what follows
		text := strings.TrimSpace(ansi.Strip(after))
		// A menu's picked row may end in a dim description
		return strings.Contains(after, "\x1b[2m") && text != "" && !startsNumbered(text)
	}
	return false
}

// CodexInputEmpty reports Codex's empty input box without a user draft (undimmed typing) or paste/image chip.
func CodexInputEmpty(capture string) bool {
	if !CodexIdle(capture) {
		return false
	}
	lines := strings.Split(capture, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		plain := strings.TrimSpace(ansi.Strip(lines[i]))
		if !strings.HasPrefix(plain, "›") {
			continue
		}
		_, after, _ := strings.Cut(lines[i], "›")
		if strings.TrimSpace(undimmed(after)) != "" {
			return false
		}
		text := strings.TrimSpace(ansi.Strip(after))
		return !strings.HasPrefix(text, "[Pasted text") && !strings.HasPrefix(text, "[Image")
	}
	return false
}

// CodexWorking reports Codex actively working while its input box is still shown
// (e.g. "• Working (12s • esc to interrupt)" above the input box or "esc to interrupt" in its footer).
func CodexWorking(capture string) bool {
	if !CodexBox(capture) {
		return false
	}
	lines := codexLines(capture)
	boxIdx, ok := codexInputBoxStart(lines)
	if !ok {
		return false
	}
	isCodexInterruptHint := func(l string) bool {
		return strings.Contains(l, "• esc to interrupt") ||
			strings.Contains(l, "· esc to interrupt") ||
			strings.Contains(l, "(esc to interrupt)")
	}
	for _, l := range lines[boxIdx+1:] {
		if strings.Contains(l, "esc to interrupt") {
			return true
		}
	}
	seen := 0
	for i := boxIdx - 1; i >= 0 && seen < 5; i-- {
		l := lines[i]
		if l == "" || strings.Trim(l, "─") == "" {
			continue
		}
		if strings.HasPrefix(l, "› ") || strings.HasPrefix(l, "■ ") {
			break
		}
		if isCodexInterruptHint(l) {
			return true
		}
		seen++
	}
	return false
}

// CodexBox reports Codex's input box at the bottom of its captured screen (capture-pane -e), empty, with a draft of any
// height or while it works: no menu in its place. A menu marks its picked row with the box's own "›" ("› 1. Update now"),
// but in one style with the row's number, where the box ends its bold after the "›". Below the box only its draft and
// footer follow, all indented: a "›" with other text below is a prompt sent earlier.
func CodexBox(capture string) bool {
	raw := strings.Split(capture, "\n")
	for i := len(raw) - 1; i >= 0; i-- {
		plain := ansi.Strip(raw[i])
		text, box := strings.CutPrefix(plain, "›")
		if box {
			_, after, _ := strings.Cut(raw[i], "›")
			return !startsNumbered(strings.TrimSpace(text)) || strings.HasPrefix(after, "\x1b[0")
		}
		if strings.Trim(plain, "─\r ") != "" && !strings.HasPrefix(plain, " ") {
			return false
		}
		// A question's menu is indented, its picked row coloured; a draft's row like it is plain
		before, after, _ := strings.Cut(raw[i], "›")
		if ansi.Strip(before) != before && strings.TrimSpace(ansi.Strip(before)) == "" && startsNumbered(strings.TrimSpace(ansi.Strip(after))) {
			return false
		}
	}
	return false
}

// CodexRateLimitDialog reports Codex's "Approaching rate limits / Switch to <model>?" menu at the bottom of capture.
func CodexRateLimitDialog(capture string) bool {
	_, ok := codexRateLimitDialogStart(codexLines(capture))
	return ok
}

// CodexRateLimit reports Codex's own usage-limit notice ("■ You've hit your usage limit...") directly above its
// input box or rate-limit switch dialog, so the same words in a worker's own output, test, or brief never match.
// msg is the notice's text on one line, hasDialog whether the switch dialog is below it.
func CodexRateLimit(capture string) (msg string, hasDialog bool, ok bool) {
	lines := codexLines(capture)
	if len(lines) == 0 {
		return "", false, false
	}
	var end int
	if start, dlg := codexRateLimitDialogStart(lines); dlg {
		end, hasDialog = start, true
	} else if start, box := codexInputBoxStart(lines); box {
		end = start
	} else {
		return "", false, false
	}
	last := codexBlockEnd(lines, end)
	// Codex writes its model change below the notice: the dialog's pick, or /model
	for last >= 0 {
		start := last
		for start > 0 && lines[start-1] != "" {
			start--
		}
		if !strings.HasPrefix(lines[start], "• Model changed to ") {
			break
		}
		last = codexBlockEnd(lines, start)
	}
	if last < 0 {
		return "", false, false
	}
	// Walk back through the last non-blank block (up to 20 lines for 30-column wrapping) looking for Codex's column-0 "■ ".
	start := -1
	for i := last; i >= 0 && i >= last-20; i-- {
		l := lines[i]
		if l == "" {
			break
		}
		if strings.HasPrefix(l, "■ ") {
			start = i
			break
		}
		// Another column-0 Codex bullet ("• ", "◦ ", "› ") means the last block is conversation output, not an error notice.
		if strings.HasPrefix(l, "• ") || strings.HasPrefix(l, "◦ ") || strings.HasPrefix(l, "› ") {
			break
		}
	}
	if start < 0 {
		return "", false, false
	}
	joined := strings.Join(strings.Fields(strings.Join(lines[start:last+1], " ")), " ")
	joined = strings.TrimPrefix(joined, "■ ")
	norm := strings.ReplaceAll(joined, "\u2019", "'")
	if !strings.Contains(strings.ToLower(norm), "you've hit your usage limit") {
		return "", false, false
	}
	return norm, hasDialog, true
}

// codexBlockEnd is the last line above end with text: not blank, nor the rule Codex draws above its input box. -1: none.
func codexBlockEnd(lines []string, end int) int {
	last := end - 1
	for last >= 0 && strings.Trim(lines[last], "─") == "" {
		last--
	}
	return last
}

// codexLines is capture without ANSI escapes and trailing blanks; indentation stays, as only Codex's own notices start at column 0.
func codexLines(capture string) []string {
	raw := strings.Split(capture, "\n")
	lines := make([]string, len(raw))
	for i, l := range raw {
		lines[i] = strings.TrimRight(ansi.Strip(l), " \t\r")
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// codexRateLimitDialogStart is the first line of the rate-limit switch dialog at the bottom of lines.
func codexRateLimitDialogStart(lines []string) (int, bool) {
	n := len(lines)
	if n < 3 {
		return 0, false
	}
	// Dialog footer sits at the bottom (within last 3 lines if wrapped).
	foot := strings.ToLower(strings.Join(lines[max(0, n-3):], " "))
	if !strings.Contains(foot, "esc back") && !strings.Contains(foot, "enter select") {
		return 0, false
	}
	// Scan upward (up to 30 lines for narrow 30-column wrapping) for the header and numbered choices.
	limit := max(0, n-30)
	var has1, has2, hasSwitch bool
	headerIdx := -1
	switchIdx := -1
	for i := n - 1; i >= limit; i-- {
		if strings.HasPrefix(lines[i], "■ ") {
			break
		}
		trimmed := strings.TrimSpace(lines[i])
		unmarked := strings.TrimSpace(strings.TrimPrefix(trimmed, "›"))
		if strings.HasPrefix(unmarked, "1.") {
			has1 = true
		}
		if strings.HasPrefix(unmarked, "2.") {
			has2 = true
		}
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "approaching rate limits") {
			headerIdx = i
		}
		if strings.HasPrefix(lower, "switch to ") {
			hasSwitch = true
			if switchIdx < 0 || i < switchIdx {
				switchIdx = i
			}
		}
	}
	if !has1 || !has2 || (!hasSwitch && headerIdx < 0) {
		return 0, false
	}
	if headerIdx >= 0 {
		return headerIdx, true
	}
	return switchIdx, true
}

// codexInputBoxStart returns the line index of Codex's input prompt ("›") near the bottom of lines.
func codexInputBoxStart(lines []string) (int, bool) {
	n := len(lines)
	limit := max(0, n-12)
	for i := n - 1; i >= limit; i-- {
		trimmed := strings.TrimSpace(lines[i])
		if !strings.HasPrefix(trimmed, "›") {
			continue
		}
		after := strings.TrimSpace(strings.TrimPrefix(trimmed, "›"))
		if startsNumbered(after) {
			return 0, false
		}
		return i, true
	}
	return 0, false
}

// codexTryAgain matches "try again at Dec 7th, 2026 2:29 AM", "try again at Dec 7th 2:29 AM", "try again at 2:29 AM", "try again at 14:29".
var codexTryAgain = regexp.MustCompile(`(?i)try again at\s+(?:([A-Z][a-z]{2})\s+(\d{1,2})(?:st|nd|rd|th)?(?:,?\s+(\d{4}))?(?:,|\s+at)?\s+)?(\d{1,2})(?::(\d{2}))?\s*([ap]m)?`)

// CodexResetTime parses the reset time from Codex's usage-limit notice in now's location.
func CodexResetTime(msg string, now time.Time) (time.Time, bool) {
	all := codexTryAgain.FindAllStringSubmatch(msg, -1)
	if all == nil {
		return time.Time{}, false
	}
	m := all[len(all)-1]
	hour, err := strconv.Atoi(m[4])
	if err != nil {
		return time.Time{}, false
	}
	minute := 0
	if m[5] != "" {
		minute, err = strconv.Atoi(m[5])
		if err != nil {
			return time.Time{}, false
		}
	}
	ampm := strings.ToLower(m[6])
	switch ampm {
	case "am", "pm":
		if hour < 1 || hour > 12 || minute > 59 {
			return time.Time{}, false
		}
		hour %= 12
		if ampm == "pm" {
			hour += 12
		}
	case "":
		// Without am/pm, require explicit :MM (24-hour clock) so bare numbers aren't misread as times.
		if m[5] == "" || hour > 23 || minute > 59 {
			return time.Time{}, false
		}
	}
	loc := now.Location()
	from := now.Add(-time.Hour)
	local := from.In(loc)
	if m[1] == "" {
		t := time.Date(local.Year(), local.Month(), local.Day(), hour, minute, 0, 0, loc)
		if t.Before(from) {
			t = t.AddDate(0, 0, 1)
		}
		return t, true
	}
	month, err := time.Parse("Jan", strings.ToUpper(m[1][:1])+strings.ToLower(m[1][1:]))
	day, derr := strconv.Atoi(m[2])
	if err != nil || derr != nil || day < 1 || day > 31 {
		return time.Time{}, false
	}
	if m[3] != "" {
		year, yerr := strconv.Atoi(m[3])
		if yerr != nil {
			return time.Time{}, false
		}
		return time.Date(year, month.Month(), day, hour, minute, 0, 0, loc), true
	}
	t := time.Date(local.Year(), month.Month(), day, hour, minute, 0, 0, loc)
	if t.Before(from) {
		t = t.AddDate(1, 0, 0)
	}
	return t, true
}
