package screen

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

// agyBelowBox is how many lines agy draws under its input box: its footer ("? for shortcuts", mode, model, effort).
const agyBelowBox = 1

// AgyInput finds agy's input box at the bottom of a screen's Plain lines: a > prompt row between two ─ rules,
// its footer under it; top and bottom are its rules. ok=false without it, or while its footer says "esc to
// cancel": working, or a dialog drawn in its place.
func AgyInput(plain []string) (top, bottom int, ok bool) {
	top, bottom, ok = AgyBoxAt(plain)
	if !ok || slices.ContainsFunc(plain[bottom+1:], func(l string) bool { return strings.HasPrefix(l, "esc to cancel") }) {
		return 0, 0, false
	}
	return top, bottom, true
}

// AgyBoxAt is AgyInput whatever its footer says: also while agy works.
func AgyBoxAt(plain []string) (top, bottom int, ok bool) {
	bottom = lastRule(plain, len(plain)-1, agyBelowBox+1, isRule)
	if bottom < 0 {
		return 0, 0, false
	}
	// The rule over its > row: a draft may hold a rule of its own
	for top = bottom - 2; top >= 0 && top > bottom-MaxBoxLines-2; top-- {
		if isRule(plain[top]) && strings.HasPrefix(plain[top+1], ">") {
			return top, bottom, true
		}
	}
	return 0, 0, false
}

// AgyBoxBottom reports agy's input box's bottom rule right above its footer, at the bottom of its captured screen,
// idle or working: a draft of any height above it. A dialog draws its own footer in the box's place.
func AgyBoxBottom(capture string) bool {
	plain := plainScreen(capture)
	n := len(plain)
	return n > 1 && isRule(plain[n-2])
}

// AgyBox reports agy's input box at the bottom of its captured screen, idle or working: no dialog in its place.
func AgyBox(capture string) bool {
	_, _, ok := AgyBoxAt(plainScreen(capture))
	return ok
}

// AgyIdle reports agy's input box at the bottom of its captured screen, idle: not working, no dialog open.
func AgyIdle(capture string) bool {
	_, _, ok := AgyInput(plainScreen(capture))
	return ok
}

// AgyWorking reports agy's input box while agy is actively processing a turn ("esc to cancel" in its footer).
func AgyWorking(capture string) bool {
	plain := plainScreen(capture)
	if _, bottom, ok := AgyBoxAt(plain); ok {
		return slices.ContainsFunc(plain[bottom+1:], func(l string) bool { return strings.HasPrefix(l, "esc to cancel") })
	}
	return len(plain) > 1 && isRule(plain[len(plain)-2]) && strings.HasPrefix(plain[len(plain)-1], "esc to cancel")
}

// AgyModel reads the active model (and effort, when shown) from agy's bottom footer line
// (e.g. "? for shortcuts ... auto · Gemini 3.8 Flash · low" -> "Gemini 3.8 Flash · low"); "" when absent.
func AgyModel(capture string) string {
	plain := plainScreen(capture)
	if len(plain) == 0 {
		return ""
	}
	footer := plain[len(plain)-1]
	hasBox := len(plain) > 1 && (isRule(plain[len(plain)-2]) || strings.Contains(plain[len(plain)-2], "↑/↓"))
	rest := footer
	hasLeft := false
	for _, prefix := range []string{"? for shortcuts", "esc to cancel"} {
		if trimmed, ok := strings.CutPrefix(footer, prefix); ok {
			rest, hasLeft = strings.TrimSpace(trimmed), true
			break
		}
	}
	if !hasBox && !hasLeft {
		return ""
	}
	// If another left-side hint remained before 2+ spaces, keep only the right-side status segment.
	if i := strings.LastIndex(rest, "  "); i >= 0 {
		rest = strings.TrimSpace(rest[i:])
	}
	parts := strings.Split(rest, " · ")
	if len(parts) < 2 {
		return ""
	}
	// First segment is agy's approval/plan mode (e.g. auto, accept-edits, plan, ask, default).
	mode := strings.TrimSpace(parts[0])
	if mode == "" || strings.ContainsAny(mode, " \t") {
		return ""
	}
	var out []string
	for _, p := range parts[1:] {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " · ")
}

// AgyInputEmpty reports whether agy's input box in capture (capture-pane -p -e) is idle and empty (holding nothing
// but optional gray/dim placeholder text, never a user draft, paste chip, or attached media tray above the box).
func AgyInputEmpty(capture string) bool {
	plain := plainScreen(capture)
	top, bottom, ok := AgyInput(plain)
	if !ok || agyMediaAttached(plain, top) {
		return false
	}
	lines := strings.Split(strings.TrimRight(capture, "\n"), "\n")
	if bottom > len(lines) || top+1 >= bottom {
		return false
	}
	typed := promptRow.FindStringSubmatch(stripSGR(lines[top+1], "2", "90"))
	all := promptRow.FindStringSubmatch(plainLine(lines[top+1]))
	if typed == nil || all == nil {
		return false
	}
	wraps := strings.TrimSpace(typed[1]) == "" && strings.TrimSpace(all[1]) != ""
	text, shown := []string{typed[1]}, []string{all[1]}
	for _, l := range lines[top+2 : bottom] {
		row := plainLine(l)
		if wraps {
			row = stripSGR(l, "2", "90")
		}
		text, shown = append(text, row), append(shown, plainLine(l))
	}
	if box(text) != "" {
		return false
	}
	dim := box(shown)
	return !strings.HasPrefix(dim, "[Pasted text") && !strings.HasPrefix(dim, "[Image")
}

var agyPendingMediaHeaderRe = regexp.MustCompile(`^[▸▾]\s*📎\s+\d+\s+media(?:\(s\))?\s+attached(?:\b|$)`)

// agyMediaAttached reports agy's pending media attachment bar directly above plain[top]:
// collapsed ("▸ 📎 N media attached ... (ctrl+o to expand)") or expanded
// ("▾ 📎 N Media(s) attached ... (ctrl+o to collapse)"). Submitted-turn summaries
// ("▸ 📎 N image(s) ...") and prose never match because the anchored header requires a count +
// "media[(s)] attached" and the matching trailing shortcut.
func agyMediaAttached(plain []string, top int) bool {
	if top <= 0 {
		return false
	}
	lo := max(0, top-agyDialogLines)
	start := -1
	for i := top - 1; i >= lo; i-- {
		l := plain[i]
		if l == "" || isRule(l) || isAgyTurnStop(l) {
			break
		}
		if strings.HasPrefix(l, "▸ 📎") || strings.HasPrefix(l, "▾ 📎") {
			start = i
			break
		}
	}
	if start < 0 {
		return false
	}
	joined := strings.ToLower(strings.Join(strings.Fields(strings.Join(plain[start:top], " ")), " "))
	if !agyPendingMediaHeaderRe.MatchString(joined) {
		return false
	}
	if strings.HasPrefix(plain[start], "▾") {
		return strings.HasSuffix(joined, "(ctrl+o to collapse)")
	}
	return strings.HasSuffix(joined, "(ctrl+o to expand)")
}

// AgyInterrupted reports agy's screen after a turn ended without a Stop hook (a declined permission prompt, Esc):
// its input box right under "⎿  Interrupted · What should Antigravity CLI do instead?". A prompt sent since
// sits between them instead.
func AgyInterrupted(capture string) bool {
	plain := plainScreen(capture)
	top, _, ok := AgyInput(plain)
	if !ok {
		return false
	}
	for i := top - 1; i >= 0; i-- {
		if l := plain[i]; l != "" {
			return strings.HasPrefix(l, "⎿") && strings.Contains(l, "Interrupted")
		}
	}
	return false
}

// AgyTrust reads agy's trust dialog, its texts maybe wrapped in a narrow pane: the folder it asks about (the path
// under "Accessing workspace:") and whether its cursor is on "Yes, I trust this folder", which Enter confirms.
// ok=false without the dialog.
func AgyTrust(capture string) (dir string, yes, ok bool) {
	plain := plainScreen(capture)
	at := slices.Index(plain, "Accessing workspace:")
	if at < 0 {
		return "", false, false
	}
	path, rest := block(plain[at+1:])
	ask, rest := block(rest)
	if strings.Join(ask, " ") != "Do you trust the contents of this project?" {
		return "", false, false
	}
	return strings.Join(path, ""), strings.Contains(strings.Join(rest, " "), "> Yes, I trust this folder"), true
}

// block is the first run of lines with text in plain, and the lines after it.
func block(plain []string) (lines, rest []string) {
	from := slices.IndexFunc(plain, func(l string) bool { return l != "" })
	if from < 0 {
		return nil, nil
	}
	plain = plain[from:]
	n := slices.Index(plain, "")
	if n < 0 {
		n = len(plain)
	}
	return plain[:n], plain[n:]
}

// agyDialogLines bounds how far above its footer agy's permission prompt may start.
const agyDialogLines = 40

// AgyPermission reads an agy permission or decision dialog at the bottom of its captured screen: command
// permission prompts ("Requesting permission for:"), file access prompts ("File access" / "Read:" / path), and
// general agy numbered-option menus ("> 1. ..." with "↑/↓ navigate", confirm/esc hints, or "esc to cancel"),
// excluding agy's ask_question dialog (which has its own PreToolUse hook). ok=false without one, or when the
// input box is shown.
func AgyPermission(capture string) (tool, what, title string, ok bool) {
	plain := plainScreen(capture)
	if len(plain) == 0 || AgyBox(capture) || AgyBoxBottom(capture) || !agyDialogFooter(plain) {
		return "", "", "", false
	}
	firstOpt, _, ok := agyOptions(plain)
	if !ok {
		return "", "", "", false
	}
	// Title: the paragraph directly above option 1
	i := firstOpt - 1
	for i >= 0 && plain[i] == "" {
		i--
	}
	var titleLines []string
	for ; i >= 0 && len(titleLines) < 4 && plain[i] != "" && !isRule(plain[i]); i-- {
		if len(titleLines) > 0 && strings.HasPrefix(plain[i], "Reason:") {
			if strings.HasSuffix(titleLines[len(titleLines)-1], "?") {
				drop := len(titleLines) - 1
				titleLines = titleLines[drop:]
				i += drop
			}
			break
		}
		titleLines = append([]string{plain[i]}, titleLines...)
	}
	titleStart := i + 1
	title = strings.Join(titleLines, " ")
	if title == "" || isAgyQuestionTitle(title) {
		return "", "", "", false
	}
	// Top rule above the dialog body (stopping before any previous turn or dialog)
	ruleIdx := -1
	for r := titleStart - 1; r >= 0 && r >= titleStart-agyDialogLines; r-- {
		if isAgyDialogStop(plain[r]) {
			break
		}
		if isRule(plain[r]) {
			ruleIdx = r
			break
		}
	}
	var header, bodyLabel string
	searchFrom := titleStart - 1
	if ruleIdx >= 0 {
		searchFrom = ruleIdx - 1
		for h := ruleIdx - 1; h >= 0 && h >= ruleIdx-2; h-- {
			if plain[h] == "" {
				continue
			}
			if !strings.HasPrefix(plain[h], "● ") && !strings.HasPrefix(plain[h], ">") {
				header = plain[h]
				searchFrom = h - 1
			}
			break
		}
		if header == "Question" {
			return "", "", "", false
		}
		var body []string
		for _, l := range plain[ruleIdx+1 : titleStart] {
			if l != "" {
				body = append(body, l)
			}
		}
		bodyLabel, what = parseAgyBody(header, body)
	} else if body, start, ok := clippedAgyBody(strings.Split(capture, "\n"), plain, titleStart, title); ok {
		bodyLabel, what = parseAgyBody("", body)
		searchFrom = start - 1
	}
	// Tool name from "● Tool(...)" above the dialog
	for k := searchFrom; k >= 0 && k >= searchFrom-agyDialogLines && !strings.HasPrefix(plain[k], ">"); k-- {
		if name, ok := strings.CutPrefix(plain[k], "● "); ok {
			tool, _, _ = strings.Cut(name, "(")
			break
		}
	}
	if tool == "" {
		switch {
		case bodyLabel != "":
			tool = bodyLabel
		case header != "" && header != "Command":
			tool = header
		}
	}
	return tool, what, title, true
}

// AgyOnce reports whether an option label is one that approves only once; every other option counts as
// one that keeps the approval. Case matters. Trims spaces at both ends before matching.
func AgyOnce(label string) bool {
	label = strings.TrimSpace(label)
	switch label {
	case "Yes, run command", "No, cancel", "Yes, allow access", "No, deny access", "Allow once", "Deny":
		return true
	}
	return false
}

// agyDialogFooter reports agy's dialog footer at the bottom of plain: "esc to cancel" on the last line,
// "↑/↓ navigate" (any case), or a confirm/esc hint in the last few lines.
func agyDialogFooter(plain []string) bool {
	if strings.HasPrefix(plain[len(plain)-1], "esc to cancel") {
		return true
	}
	low := strings.ToLower(strings.Join(plain[max(0, len(plain)-4):], " "))
	return strings.Contains(low, "↑/↓ navigate") ||
		(strings.Contains(low, "enter confirm") && hasAgyEscHint(low))
}

func hasAgyEscHint(low string) bool {
	return strings.Contains(low, "esc deny") || strings.Contains(low, "esc cancel") || strings.Contains(low, "esc dismiss")
}

// agyOptions finds a numbered option menu near the bottom of plain (starting at "1." with at least one
// option marked by the ">" cursor). Wrapped option continuations between numbered options are skipped.
func agyOptions(plain []string) (first, last int, ok bool) {
	last = -1
	for i := len(plain) - 1; i >= 0 && i >= len(plain)-8; i-- {
		if isRule(plain[i]) {
			break
		}
		if isAgyOption(plain[i]) {
			last = i
			break
		}
	}
	if last < 0 {
		return 0, 0, false
	}
	shellDeny := strings.HasSuffix(plain[last], ". No, cancel")
	hasCursor, crossedBlank := false, false
	for i := last; i >= 0 && i >= last-agyDialogLines; i-- {
		l := plain[i]
		if isRule(l) || (l == "" && !shellDeny) {
			break
		}
		if l == "" {
			crossedBlank = true
			continue
		}
		if isAgyOption(l) {
			if strings.HasPrefix(l, "> ") {
				hasCursor = true
			}
			trimmed := strings.TrimPrefix(l, "> ")
			if trimmed == "1. Yes, run command" || (!crossedBlank && strings.HasPrefix(trimmed, "1.")) {
				return i, last, hasCursor
			}
			continue
		}
	}
	return 0, 0, false
}

func parseAgyBody(header string, body []string) (bodyLabel, what string) {
	switch {
	case len(body) > 0 && body[0] == "Requesting permission for:":
		return "", strings.Join(body[1:], " ")
	case len(body) >= 2 && isAgyBodyLabel(body[0]):
		return strings.TrimSuffix(body[0], ":"), joinAgyBody(header, body[1:])
	case len(body) > 0:
		return "", joinAgyBody(header, body)
	}
	return "", ""
}

func isAgyOption(l string) bool {
	return startsNumbered(strings.TrimPrefix(l, "> "))
}

// isAgyQuestionTitle reports agy's ask_question header ("Question 1/1: ..."), which has its own hook.
func isAgyQuestionTitle(title string) bool {
	if !strings.HasPrefix(title, "Question ") {
		return false
	}
	prefix, _, ok := strings.Cut(title, ":")
	return ok && strings.Contains(prefix, "/")
}

// isAgyBodyLabel reports a single capitalized label ending in ":" inside an agy permission dialog ("Read:", "Write:").
func isAgyBodyLabel(l string) bool {
	if len(l) < 2 || !strings.HasSuffix(l, ":") {
		return false
	}
	for i, r := range l[:len(l)-1] {
		if i == 0 && !unicode.IsUpper(r) {
			return false
		}
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func leadingSGR(s string) string {
	s = strings.TrimLeft(s, " \t")
	i := 0
	for strings.HasPrefix(s[i:], "\x1b[") {
		end := strings.IndexByte(s[i+2:], 'm')
		if end < 0 {
			break
		}
		i += 2 + end + 1
	}
	return s[:i]
}

func isBoldSGR(sgr string) bool {
	for len(sgr) > 0 {
		if !strings.HasPrefix(sgr, "\x1b[") {
			return false
		}
		end := strings.IndexByte(sgr[2:], 'm')
		if end < 0 {
			return false
		}
		params := strings.Split(sgr[2:2+end], ";")
		for i := 0; i < len(params); i++ {
			switch params[i] {
			case "1":
				return true
			case "38", "48":
				if i+1 < len(params) {
					switch params[i+1] {
					case "5":
						i += 2
					case "2":
						i += 4
					}
				}
			}
		}
		sgr = sgr[2+end+1:]
	}
	return false
}

func isAgyFileOpLabel(l string) bool {
	switch l {
	case "Read:", "Write:", "Edit:", "Delete:", "Create:", "Update:",
		"Modify:", "Remove:", "List:", "Access:", "Move:", "Copy:",
		"Rename:", "Append:", "Search:", "File:", "Path:":
		return true
	}
	return false
}

// isStyledPathContinuation reports raw[m] sharing the non-bold leading ANSI style of raw[m-1],
// distinguishing a wrapped path segment ending in ":" from a new bold operation label.
func isStyledPathContinuation(raw []string, m int) bool {
	if m <= 0 || m >= len(raw) {
		return false
	}
	cur := leadingSGR(raw[m])
	return cur != "" && !isBoldSGR(cur) && cur == leadingSGR(raw[m-1])
}

func isAgyFooterLine(l string) bool {
	low := strings.ToLower(l)
	return l == "esc to cancel" ||
		strings.HasPrefix(l, "esc to cancel ") ||
		low == "↑/↓ navigate" ||
		strings.HasPrefix(low, "↑/↓ navigate ") ||
		((strings.HasPrefix(low, "enter confirm") || strings.HasPrefix(low, "y/enter confirm")) && hasAgyEscHint(low))
}

func isAgyTurnStop(l string) bool {
	return strings.HasPrefix(l, "> ") ||
		strings.HasPrefix(l, "● ") ||
		strings.HasPrefix(l, "⎿")
}

// isAgyDialogStop reports a line that stops an upward scan for the current dialog's rule or clipped body.
func isAgyDialogStop(l string) bool {
	return isAgyTurnStop(l) || isAgyFooterLine(l)
}

func isAgyCommandTitle(title string) bool {
	return strings.EqualFold(title, "Run this command?")
}

func isAgyFileTitle(title string) bool {
	low := strings.ToLower(title)
	return strings.HasPrefix(low, "allow access to ") && strings.HasSuffix(low, "?")
}

// clippedAgyBody extracts the body of a clipped agy permission dialog whose header and top rule scrolled
// offscreen, binding only to the nearest explicit permission marker matching the active dialog's title.
func clippedAgyBody(raw, plain []string, titleStart int, title string) (body []string, start int, ok bool) {
	end := titleStart - 1
	for end >= 0 && plain[end] == "" {
		end--
	}
	if end < 0 {
		return nil, 0, false
	}
	lo := max(0, titleStart-agyDialogLines)
	switch {
	case isAgyCommandTitle(title):
		for m := end; m >= lo; m-- {
			l := plain[m]
			if l == "Requesting permission for:" {
				for _, b := range plain[m : end+1] {
					if b != "" {
						body = append(body, b)
					}
				}
				if len(body) >= 2 {
					return body, m, true
				}
				return nil, 0, false
			}
			if isRule(l) || isAgyTurnStop(l) {
				break
			}
		}
	case isAgyFileTitle(title):
		for m := end; m >= lo; m-- {
			l := plain[m]
			if l == "" || isRule(l) || isAgyDialogStop(l) {
				break
			}
			if isAgyBodyLabel(l) {
				if m > lo && isStyledPathContinuation(raw, m) {
					continue
				}
				if m < end && (strings.HasPrefix(plain[m+1], "/") || strings.HasPrefix(plain[m+1], "~/")) {
					return plain[m : end+1], m, true
				}
				if isAgyFileOpLabel(l) || (m < len(raw) && isBoldSGR(leadingSGR(raw[m]))) {
					return nil, 0, false
				}
			}
		}
	}
	return nil, 0, false
}

// joinAgyBody joins wrapped body lines: without spaces for file paths (as in "File access"), with spaces otherwise.
func joinAgyBody(header string, lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	if header == "File access" || strings.HasPrefix(lines[0], "/") || strings.HasPrefix(lines[0], "~/") {
		return strings.Join(lines, "")
	}
	return strings.Join(lines, " ")
}
