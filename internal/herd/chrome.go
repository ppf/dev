package herd

import (
	"strings"

	"github.com/charmbracelet/x/ansi"
	"github.com/ppf/dev/internal/screen"
)

// previewLines is t's captured screen as its card shows it: without the agent's own input box, unless it
// waits on a decision (refresh then cuts the dialog its card shows off the end).
func previewLines(capture string, t tile) []string {
	lines := screenLines(capture)
	if t.deciding {
		return lines
	}
	switch t.sess.Agent {
	case "Claude":
		return squeezeBlank(cropInput(lines))
	case "Codex":
		return squeezeBlank(cropCodexInput(lines))
	case "Agy":
		return squeezeBlank(cropAgyInput(lines))
	}
	return lines
}

// squeezeBlank drops leading blank lines and collapses each run of blank lines to one: agents leave long blank
// gaps on screen, as between a short conversation and the spinner at the bottom.
func squeezeBlank(lines []string) []string {
	var out []string
	blank := true
	for _, l := range lines {
		b := strings.TrimSpace(ansi.Strip(l)) == ""
		if !b || !blank {
			out = append(out, l)
		}
		blank = b
	}
	return out
}

// cropInput drops Claude Code's own input box (screen.ClaudeInput) from the bottom of its captured screen,
// with the status lines under it and the notices right-aligned just above it ("Advisor Tool (experimental)
// is on…", "◐ medium · /effort"). It looks like an input in a tile but takes nothing typed there. A screen
// without that box is returned unchanged.
func cropInput(lines []string) []string {
	plain := screen.Plain(lines)
	top, _, ok := screen.ClaudeInput(plain)
	if !ok {
		return lines
	}
	w := ansi.StringWidth(plain[top])
	for top > 0 && notice(strings.TrimRight(ansi.Strip(lines[top-1]), " "), w) {
		top--
	}
	return cutAt(lines, plain, top)
}

const (
	// minNoticeIndent is how far right a notice line starts at the least, unless cut to fit: a reply's prose
	// starts at the left.
	minNoticeIndent = 8
	// noticeMargin is the columns Claude leaves right of its notices.
	noticeMargin = 2
)

// notice reports a line, without its styles, drawn right-aligned to a box w wide, as Claude's notices over its
// input box are; one too long for the pane is cut to fit it with "…".
func notice(l string, w int) bool {
	return ansi.StringWidth(l) >= w-noticeMargin && (indent(l) >= minNoticeIndent || strings.HasSuffix(l, "…"))
}

// cropCodexInput drops Codex's input from the bottom of its captured screen: a › prompt row starting the
// line, with only indented draft and status lines under it. A sent prompt is echoed as a › row too, but its
// reply under it starts the line. A › menu (its trust dialog) is returned unchanged.
func cropCodexInput(lines []string) []string {
	plain := screen.Plain(lines)
	for i := len(lines) - 1; i >= 0 && i >= len(lines)-screen.MaxBoxLines-screen.MaxBelowBox; i-- {
		raw := ansi.Strip(lines[i])
		if strings.HasPrefix(raw, "›") {
			for _, l := range plain[i:] {
				if screen.AsksChoice(strings.TrimPrefix(l, "›")) {
					return lines
				}
			}
			return cutAt(lines, plain, i)
		}
		if plain[i] != "" && !strings.HasPrefix(raw, " ") {
			return lines
		}
	}
	return lines
}

// cropAgyInput drops agy's input box (screen.AgyBoxAt: a > prompt row between two ─ rules) and its footer from the
// bottom of its captured screen, idle or working. A screen without it (a dialog in its place) is returned unchanged.
func cropAgyInput(lines []string) []string {
	plain := screen.Plain(lines)
	top, _, ok := screen.AgyBoxAt(plain)
	if !ok {
		return lines
	}
	return cutAt(lines, plain, top)
}

// cutAt is lines above the input starting at top, without the blank lines just above it.
func cutAt(lines, plain []string, top int) []string {
	for top > 0 && plain[top-1] == "" {
		top--
	}
	return lines[:top]
}
