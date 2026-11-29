package screen

import (
	"strings"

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
		return strings.Contains(after, "\x1b[2m") && strings.TrimSpace(ansi.Strip(after)) != ""
	}
	return false
}
