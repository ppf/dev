package herd

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/charmbracelet/x/ansi"

	"github.com/ppf/dev/internal/agent"
	"github.com/ppf/dev/internal/screen"
)

// AgyPermission is an Antigravity shell command permission prompt verified whole on screen.
type AgyPermission struct {
	Title, Head, Body string
	Options           []PermissionOption
}

var (
	agyOpt1Re      = regexp.MustCompile(`^(> |  )1\. Yes, run command$`)
	agyOptAlwaysRe = regexp.MustCompile(`^(> |  )([23])\. (Yes, and always allow .*)$`)
	agyOptDenyRe   = regexp.MustCompile(`^(> |  )([234])\. No, cancel$`)
	agyHiddenLines = regexp.MustCompile(`^\s*⋯\s*\(\d+\s+lines?\s+hidden\)\s*$`)
)

// isAgyPromptMarker reports a fixed structural line of an agy shell command prompt.
func isAgyPromptMarker(l string) bool {
	t := strings.TrimSpace(l)
	return t == "Requesting permission for:" ||
		t == "Run this command?" ||
		agyOpt1Re.MatchString(l) ||
		agyOptAlwaysRe.MatchString(l) ||
		agyOptDenyRe.MatchString(l)
}

// maxAgyOptionLines bounds how many lines an agy shell prompt's options block may span (including wrapped options 2/3).
const maxAgyOptionLines = 60

// parseAgyShellDialog parses an Antigravity shell command prompt's fixed-text options (1. Yes, run command, optional
// 2/3. Yes, and always allow ..., and N. No, cancel) under "Run this command?", ignoring numbered lines wrapped inside
// options 2 and 3. lastOpt is the line index of the deny option in plain.
func parseAgyShellDialog(capture string, plain []string) (d dialog, lastOpt int, ok bool) {
	if len(plain) == 0 {
		return dialog{}, -1, false
	}
	lastOpt, denyNum := -1, 0
	for i := len(plain) - 1; i >= 0 && i >= len(plain)-maxDialogTail; i-- {
		if isRule(plain[i]) {
			break
		}
		if m := agyOptDenyRe.FindStringSubmatch(plain[i]); m != nil {
			lastOpt = i
			denyNum, _ = strconv.Atoi(m[2])
			break
		}
	}
	if lastOpt < 0 {
		return dialog{}, -1, false
	}
	firstOpt := -1
	lo := max(1, lastOpt-maxAgyOptionLines)
	for i := lastOpt - 1; i >= lo; i-- {
		if isTopRule(plain[i]) {
			break
		}
		if agyOpt1Re.MatchString(plain[i]) && strings.TrimSpace(plain[i-1]) == "Run this command?" {
			firstOpt = i
			break
		}
	}
	if firstOpt < 0 {
		return dialog{}, -1, false
	}
	// Reject a spoofed prompt block nested inside an outer prompt's options 2/3.
	for _, l := range plain[:firstOpt-1] {
		if strings.TrimSpace(l) == "Run this command?" || agyOpt1Re.MatchString(l) || agyOptAlwaysRe.MatchString(l) || agyOptDenyRe.MatchString(l) {
			return dialog{}, -1, false
		}
	}
	d = dialog{
		title:   "Run this command?",
		titleAt: firstOpt - 1,
		cursor:  -1,
	}
	addRest := func(o *option, lines []string) {
		for _, l := range lines {
			if t := strings.TrimSpace(l); t != "" {
				o.rest = append(o.rest, t)
			}
		}
		o.desc = strings.TrimSpace(strings.Join(o.rest, " "))
	}
	opt1 := option{num: 1, label: "Yes, run command"}
	if strings.HasPrefix(plain[firstOpt], "> ") {
		d.cursor = 0
	}
	d.opts = append(d.opts, opt1)

	switch denyNum {
	case 2:
		if lastOpt != firstOpt+1 {
			return dialog{}, -1, false
		}
	case 3:
		if firstOpt+1 >= lastOpt {
			return dialog{}, -1, false
		}
		m2 := agyOptAlwaysRe.FindStringSubmatch(plain[firstOpt+1])
		if m2 == nil || m2[2] != "2" {
			return dialog{}, -1, false
		}
		for _, l := range plain[firstOpt+2 : lastOpt] {
			if isAgyPromptMarker(l) || isTopRule(l) {
				return dialog{}, -1, false
			}
		}
		o2 := option{num: 2, label: strings.TrimSpace(m2[3])}
		addRest(&o2, plain[firstOpt+2:lastOpt])
		if m2[1] == "> " {
			d.cursor = len(d.opts)
		}
		d.opts = append(d.opts, o2)
	case 4:
		if firstOpt+2 >= lastOpt {
			return dialog{}, -1, false
		}
		m2 := agyOptAlwaysRe.FindStringSubmatch(plain[firstOpt+1])
		if m2 == nil || m2[2] != "2" {
			return dialog{}, -1, false
		}
		opt3Idx := -1
		var m3 []string
		for k := firstOpt + 2; k < lastOpt; k++ {
			if m := agyOptAlwaysRe.FindStringSubmatch(plain[k]); m != nil {
				if m[2] != "3" || opt3Idx >= 0 {
					return dialog{}, -1, false
				}
				opt3Idx, m3 = k, m
			} else if isAgyPromptMarker(plain[k]) || isTopRule(plain[k]) {
				return dialog{}, -1, false
			}
		}
		if opt3Idx < 0 {
			return dialog{}, -1, false
		}
		o2 := option{num: 2, label: strings.TrimSpace(m2[3])}
		addRest(&o2, plain[firstOpt+2:opt3Idx])
		if m2[1] == "> " {
			d.cursor = len(d.opts)
		}
		d.opts = append(d.opts, o2)
		o3 := option{num: 3, label: strings.TrimSpace(m3[3])}
		addRest(&o3, plain[opt3Idx+1:lastOpt])
		if m3[1] == "> " {
			d.cursor = len(d.opts)
		}
		d.opts = append(d.opts, o3)
	default:
		return dialog{}, -1, false
	}

	optDeny := option{num: denyNum, label: "No, cancel"}
	if strings.HasPrefix(plain[lastOpt], "> ") {
		d.cursor = len(d.opts)
	}
	d.opts = append(d.opts, optDeny)
	if d.cursor < 0 {
		return dialog{}, -1, false
	}

	i := d.titleAt - 1
	for i >= 0 && strings.TrimSpace(plain[i]) == "" {
		i--
	}
	if asks, ok := asked(capture, d); ok {
		plain = slices.Concat(plain[:d.titleAt-len(asks)], steady(asks, screenWidth(capture)), plain[d.titleAt:])
	}
	var what []string
	for ; i >= 0 && i > firstOpt-maxWhat && !isTopRule(plain[i]); i-- {
		if !isRule(plain[i]) {
			what = append([]string{squeeze(plain[i])}, what...)
		}
	}
	d.what, d.top = strings.Join(what, ""), i+1
	if i >= 0 && isTopRule(plain[i]) {
		d.top = i
	}
	return d, lastOpt, true
}

// ParseAgyPermission reads an Antigravity shell command permission prompt proven safe to answer with a single digit.
// whole=true only when the prompt is a Command prompt with its full-width top rule, "Requesting permission for:", a
// whole single-line command (wrapped if long, never multi-line or hidden lines), fixed-text options, and the proven
// navigate footer (not Amend, not enter-confirm). cut=true when a shell command prompt is cut or collapsed on screen.
func ParseAgyPermission(capture string) (p AgyPermission, whole, cut bool) {
	if screen.AgyBox(capture) || screen.AgyBoxBottom(capture) {
		return AgyPermission{}, false, false
	}
	lines := screenLines(capture)
	plain := make([]string, len(lines))
	for i, l := range lines {
		plain[i] = strings.TrimRight(ansi.Strip(l), " ")
	}
	d, lastOpt, ok := parseAgyShellDialog(capture, plain)
	if !ok {
		return AgyPermission{}, false, false
	}
	tailLines := plain[lastOpt+1:]
	if len(tailLines) == 0 {
		return AgyPermission{}, false, false
	}
	if slices.ContainsFunc(tailLines, moreLines.MatchString) {
		return AgyPermission{}, false, true
	}
	if !strings.HasPrefix(plain[len(plain)-1], "esc to cancel") {
		return AgyPermission{}, false, false
	}
	hasNav := false
	for _, l := range tailLines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		low := strings.ToLower(t)
		if strings.Contains(low, "enter confirm") || strings.Contains(low, "enter submit") {
			return AgyPermission{}, false, false
		}
		if strings.Contains(low, "↑/↓ navigate") {
			hasNav = true
			continue
		}
		if strings.HasPrefix(t, "esc to cancel") {
			continue
		}
		return AgyPermission{}, false, false
	}
	if !hasNav {
		return AgyPermission{}, false, false
	}
	width := screenWidth(capture)
	ruleIdx := -1
	for r := d.titleAt - 1; r >= 0; r-- {
		if strings.HasPrefix(plain[r], "─") && isTopRule(plain[r]) && ansi.StringWidth(plain[r]) >= width {
			ruleIdx = r
			break
		}
		trimmed := strings.TrimLeft(plain[r], " ")
		if strings.HasPrefix(trimmed, "● ") || strings.HasPrefix(trimmed, "> ") {
			break
		}
	}
	if ruleIdx <= 0 {
		return AgyPermission{}, false, true
	}
	if strings.TrimSpace(plain[ruleIdx-1]) != "Command" {
		return AgyPermission{}, false, false
	}
	// Reject a spoofed "Command" + rule embedded inside an outer command body or options 2/3.
	for k := ruleIdx - 2; k >= 0; k-- {
		if isAgyPromptMarker(plain[k]) {
			return AgyPermission{}, false, false
		}
	}
	if d.titleAt-ruleIdx < 5 || plain[ruleIdx+1] != "" || plain[ruleIdx+2] != "Requesting permission for:" || plain[d.titleAt-1] != "" {
		return AgyPermission{}, false, false
	}
	cmdLines := plain[ruleIdx+3 : d.titleAt-1]
	if len(cmdLines) == 0 {
		return AgyPermission{}, false, false
	}
	if slices.ContainsFunc(cmdLines, agyHiddenLines.MatchString) {
		return AgyPermission{}, false, true
	}
	if slices.ContainsFunc(cmdLines, func(l string) bool { return isAgyPromptMarker(l) || isTopRule(l) }) {
		return AgyPermission{}, false, false
	}
	if !strings.HasPrefix(cmdLines[0], "   ") || strings.TrimSpace(cmdLines[0]) == "" {
		return AgyPermission{}, false, false
	}
	for _, l := range cmdLines[1:] {
		// Wrapped single-line commands continue flush left; blank or 3-space-indented lines mark a multi-line command.
		if strings.TrimSpace(l) == "" || strings.HasPrefix(l, "   ") {
			return AgyPermission{}, false, false
		}
	}
	bodyLines := slices.Clone(cmdLines)
	bodyLines[0] = strings.TrimPrefix(bodyLines[0], "   ")
	p = AgyPermission{
		Title: d.title,
		Head:  "Command\nRequesting permission for:",
		Body:  strings.Join(bodyLines, "\n"),
	}
	for _, o := range d.opts {
		p.Options = append(p.Options, PermissionOption{
			DialogOption: DialogOption{Num: o.num, Label: o.label, Desc: strings.Join(o.rest, "\n")},
			Permanent:    !screen.AgyOnce(o.label),
		})
	}
	return p, true, false
}

// Asks reports whether p matches the recorded Question q and contains no unseen characters or non-breaking spaces.
func (p AgyPermission) Asks(q agent.Question) bool {
	if q.Command == "" || p.Body == "" {
		return false
	}
	texts := []string{q.Command, q.Description, p.Title, p.Head, p.Body}
	for _, o := range p.Options {
		texts = append(texts, o.Label, o.Desc)
	}
	if _, found := MarkUnseen(strings.Join(texts, "\n")); found || strings.Contains(p.Body+q.Command, "\u00a0") {
		return false
	}
	bodySq := squeeze(p.Body)
	if q.Truncated && strings.HasSuffix(q.Command, "…") {
		prefix := squeeze(strings.TrimSuffix(q.Command, "…"))
		return prefix != "" && strings.HasPrefix(bodySq, prefix)
	}
	return bodySq == squeeze(q.Command)
}
